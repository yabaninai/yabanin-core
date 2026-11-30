package adminstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/reireirei/yabanin/pkg/auditlog"
)

// Journaled pricing mutations are the admin write path. The price change
// and its audit row commit in one transaction, and the before side is read
// under the row lock the mutation takes, so the journal always describes
// the revision that was actually replaced.

// PricingAudit identifies the operator behind one pricing mutation. The
// store derives the journal row (action, details, snapshots) from the rows
// the mutation touched.
type PricingAudit struct {
	ID        string
	AdminID   string
	AdminName string
	IPAddress string
	Reason    string
	CreatedAt time.Time
}

// ErrNoPricingFields reports an update that carries no editable client
// field. Provenance stamps do not count: re-stamping a row is not an edit
// and is never journalled as one.
var ErrNoPricingFields = errors.New("no fields to update")

// pricingChange is the outcome of one mutation: the row it replaced (nil
// for create) and the row it produced (nil for delete).
type pricingChange struct {
	action string
	before *PricingEntry
	after  *PricingEntry
}

// CreatePricingJournaled inserts a row and journals it in one transaction.
// The row carries server-owned provenance whatever the parameters claim
// (see StampPricingCreate).
func (s *Store) CreatePricingJournaled(ctx context.Context, p CreatePricingParams, ev PricingAudit) (*PricingEntry, error) {
	StampPricingCreate(&p, ev.AdminName)
	change, err := s.commitPricingChange(ctx, ev, func(tx auditTx) (pricingChange, error) {
		after, err := insertPricingRow(ctx, tx, p)
		return pricingChange{action: PricingActionCreate, after: after}, err
	})
	if err != nil {
		return nil, err
	}
	return change.after, nil
}

// UpdatePricingJournaled edits a row and journals it in one transaction,
// returning both revisions. The before side is read under the row lock, so
// it is the revision the edit replaced even when another writer committed
// in between; the edited row keeps operator-owned provenance only (see
// StampPricingEdit).
func (s *Store) UpdatePricingJournaled(ctx context.Context, p UpdatePricingParams, ev PricingAudit) (before, after *PricingEntry, err error) {
	if !p.HasEditableFields() {
		return nil, nil, ErrNoPricingFields
	}
	change, err := s.commitPricingChange(ctx, ev, func(tx auditTx) (pricingChange, error) {
		return editPricingRow(ctx, tx, p, ev.AdminName)
	})
	if err != nil {
		return nil, nil, err
	}
	return change.before, change.after, nil
}

// DeletePricingJournaled removes a row and journals it in one transaction,
// returning the removed revision. DELETE … RETURNING hands back the row
// that was deleted: a delete racing a correction journals the value it
// actually deleted.
func (s *Store) DeletePricingJournaled(ctx context.Context, id int64, ev PricingAudit) (*PricingEntry, error) {
	change, err := s.commitPricingChange(ctx, ev, func(tx auditTx) (pricingChange, error) {
		before, err := removePricingRow(ctx, tx, id)
		return pricingChange{action: PricingActionDelete, before: before}, err
	})
	if err != nil {
		return nil, err
	}
	return change.before, nil
}

// commitPricingChange runs fn and the journal append in one transaction:
// a price change is never committed without its audit row, and a journal
// that cannot take the row refuses the change.
func (s *Store) commitPricingChange(ctx context.Context, ev PricingAudit, fn func(tx auditTx) (pricingChange, error)) (pricingChange, error) {
	if s.db == nil {
		return pricingChange{}, fmt.Errorf("database not available")
	}
	tx, err := s.db.BeginAuditTx(ctx)
	if err != nil {
		return pricingChange{}, fmt.Errorf("begin pricing tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	change, err := fn(tx)
	if err != nil {
		return pricingChange{}, err
	}
	if err := appendPricingAudit(ctx, tx, change.action, ev, change.before, change.after); err != nil {
		return pricingChange{}, fmt.Errorf("journal %s: %w", change.action, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return pricingChange{}, fmt.Errorf("commit %s: %w", change.action, err)
	}
	return change, nil
}

// editPricingRow locks and reads the row, stamps the edit's provenance from
// that locked revision, applies the update and returns both revisions.
func editPricingRow(ctx context.Context, tx auditTx, p UpdatePricingParams, operator string) (pricingChange, error) {
	before, err := scanPricingRow(tx.QueryRow(ctx,
		`SELECT `+pricingReturningCols+` FROM models_pricing WHERE id = $1 FOR UPDATE`, p.ID))
	if err != nil {
		return pricingChange{}, fmt.Errorf("lock pricing %d: %w", p.ID, err)
	}
	StampPricingEdit(&p, before.Source, operator)
	after, err := updatePricingRow(ctx, tx, p)
	if err != nil {
		return pricingChange{}, err
	}
	return pricingChange{action: PricingActionUpdate, before: before, after: after}, nil
}

// appendPricingAudit writes the mutation's journal row inside the same
// transaction through the shared hash-chained append protocol.
func appendPricingAudit(ctx context.Context, tx auditTx, action string, ev PricingAudit, before, after *PricingEntry) error {
	row := after
	if row == nil {
		row = before
	}
	beforeJSON, err := pricingSnapshot(before)
	if err != nil {
		return err
	}
	afterJSON, err := pricingSnapshot(after)
	if err != nil {
		return err
	}
	return auditlog.AppendInTx(ctx, pgxAppendTx{tx}, auditlog.Entry{
		ID:        ev.ID,
		Action:    action,
		Resource:  PricingResource,
		Details:   fmt.Sprintf("id=%d provider=%s model=%s", row.ID, row.Provider, row.Model),
		AdminID:   ev.AdminID,
		AdminName: ev.AdminName,
		IP:        ev.IPAddress,
		Before:    beforeJSON,
		After:     afterJSON,
		Reason:    ev.Reason,
		CreatedAt: ev.CreatedAt,
	})
}

// pricingSnapshot encodes one row for the journal; an absent side is "".
func pricingSnapshot(e *PricingEntry) (string, error) {
	if e == nil {
		return "", nil
	}
	raw, err := json.Marshal(e)
	if err != nil {
		return "", fmt.Errorf("encode pricing snapshot: %w", err)
	}
	return string(raw), nil
}
