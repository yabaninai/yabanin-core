package adminstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"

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
// The rates are bounds-checked here as well as at the handlers, so no Go
// caller stores a negative, overflowing or non-finite price, and the row
// carries server-owned provenance whatever the parameters claim (see
// StampPricingCreate).
func (s *Store) CreatePricingJournaled(ctx context.Context, p CreatePricingParams, ev PricingAudit) (*PricingEntry, error) {
	if err := ValidatePricingRates(p); err != nil {
		return nil, err
	}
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
// StampPricingEdit). An edit whose stored result could not be returned is
// refused with ErrPricingUnrepresentable before anything is committed or
// journalled; such a row can still be deleted.
func (s *Store) UpdatePricingJournaled(ctx context.Context, p UpdatePricingParams, ev PricingAudit) (before, after *PricingEntry, err error) {
	if !p.HasEditableFields() {
		return nil, nil, ErrNoPricingFields
	}
	if err := ValidatePricingUpdateRates(p); err != nil {
		return nil, nil, err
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
// that locked revision, applies the update and returns both revisions. The
// UPDATE is issued first so the check sees the revision the database would
// store; a result the API could not return ends the transaction here, so
// neither the edit nor a journal row for it is committed.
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
	if err := after.Unrepresentable(); err != nil {
		return pricingChange{}, err
	}
	return pricingChange{action: PricingActionUpdate, before: before, after: after}, nil
}

// appendPricingAudit writes the mutation's journal row inside the same
// transaction through the shared hash-chained append protocol. The writer
// scrubs only the snapshots and the reason, so details never repeat the
// row's text: provider and model reach the record through the snapshots.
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
		Details:   fmt.Sprintf("id=%d", row.ID),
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
// It reports what the row stored, not what the wire entry flattens it to.
// Every value survives the journal writer's redaction pass, which re-encodes
// a document it changed through generic JSON numbers: the id is a decimal
// string and each time is text.
func pricingSnapshot(e *PricingEntry) (string, error) {
	if e == nil {
		return "", nil
	}
	raw, err := json.Marshal(pricingSnapshotImage{
		ID:             strconv.FormatInt(e.ID, 10),
		Provider:       pricingSnapshotText(e.Provider),
		Model:          pricingSnapshotText(e.Model),
		InputPerM:      pricingSnapshotAxis(e.InputPerM),
		OutputPerM:     pricingSnapshotAxis(e.OutputPerM),
		CacheWritePerM: pricingSnapshotNullableAxis(e.cacheWriteStored, e.CacheWritePerM),
		CacheReadPerM:  pricingSnapshotNullableAxis(e.cacheReadStored, e.CacheReadPerM),
		Source:         pricingSnapshotText(e.Source),
		SourceRef:      pricingSnapshotText(e.SourceRef),
		UpdatedBy:      pricingSnapshotText(e.UpdatedBy),
		EffectiveFrom:  pricingSnapshotTime(e.effectiveFromInfinity, e.EffectiveFrom),
		EffectiveTo:    pricingSnapshotEndTime(e),
	})
	if err != nil {
		return "", fmt.Errorf("encode pricing snapshot: %w", err)
	}
	return string(raw), nil
}

// pricingSnapshotTextMax bounds each text column of a snapshot, so one row
// cannot balloon the journal. The id and the rate axes are never cut.
const pricingSnapshotTextMax = 512

// pricingSnapshotText keeps the start of a text column and marks the cut on
// a rune boundary, so the snapshot stays valid JSON and UTF-8.
func pricingSnapshotText(s string) string {
	if len(s) <= pricingSnapshotTextMax {
		return s
	}
	cut := pricingSnapshotTextMax
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…[truncated]"
}

// pricingSnapshotImage is the journal's image of one models_pricing row.
// A rate axis carries a number, null for an unset cache price, or the name
// of a stored non-finite value, which JSON has no numeral for. The id is a
// decimal string because a bigint beyond float64's exact range would not
// survive the writer's redaction pass as a JSON number. A time is text in
// the form pricingSnapshotTime describes.
type pricingSnapshotImage struct {
	ID             string `json:"id"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	InputPerM      any    `json:"input_per_m"`
	OutputPerM     any    `json:"output_per_m"`
	CacheWritePerM any    `json:"cache_write_per_m"`
	CacheReadPerM  any    `json:"cache_read_per_m"`
	Source         string `json:"source"`
	SourceRef      string `json:"source_ref,omitempty"`
	UpdatedBy      string `json:"updated_by,omitempty"`
	EffectiveFrom  string `json:"effective_from"`
	EffectiveTo    string `json:"effective_to,omitempty"`
}

// pricingSnapshotAxis is one stored rate. PostgreSQL's numeric has no
// finite check: NaN is admissible even in a numeric(10,6) column, and
// ±Infinity in an unconstrained one. JSON has no numeral for them, so such
// a value is named with the spellings PostgreSQL's own JSON output uses
// instead of failing the whole journal row.
func pricingSnapshotAxis(rate float64) any {
	switch {
	case math.IsNaN(rate):
		return "NaN"
	case math.IsInf(rate, 1):
		return "Infinity"
	case math.IsInf(rate, -1):
		return "-Infinity"
	}
	return rate
}

// pricingSnapshotNullableAxis is a nullable cache axis: null when the row
// stored no value on it.
func pricingSnapshotNullableAxis(stored bool, rate float64) any {
	if !stored {
		return nil
	}
	return pricingSnapshotAxis(rate)
}

// pricingSnapshotTime renders one stored instant for the journal, always in
// UTC so the text parses back to the exact instant. The database time
// domain is wider than a JSON time: timestamptz has years of any length
// and the open-ended values. An open end is written with PostgreSQL's own
// spelling and a year outside [0000, 9999] with its full year; inside that
// range the text is the RFC 3339 form of the wire entry.
func pricingSnapshotTime(infinity pgtype.InfinityModifier, t time.Time) string {
	switch infinity {
	case pgtype.Infinity:
		return "infinity"
	case pgtype.NegativeInfinity:
		return "-infinity"
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// pricingSnapshotEndTime is the journal form of effective_to: "" (omitted)
// when the row has no end.
func pricingSnapshotEndTime(e *PricingEntry) string {
	if e.EffectiveTo == nil {
		return ""
	}
	return pricingSnapshotTime(e.effectiveToInfinity, *e.EffectiveTo)
}

// ErrPricingUnrepresentable reports an edit whose stored result could not be
// returned as a pricing entry. Nothing of that edit is committed: a change
// applied without the response describing it would invite a retry that
// journals it twice. The message names the value and what the request must
// set to repair the row. A delete is never refused: it returns no entry.
var ErrPricingUnrepresentable = errors.New("stored result cannot be returned")

// Unrepresentable names the first stored value of the entry that a
// PricingEntry response cannot carry: a non-finite price on a rate axis, or
// an instant a JSON time cannot say, an open end included. It is nil for a
// row the API can return.
func (e *PricingEntry) Unrepresentable() error {
	for _, a := range []struct {
		field string
		rate  float64
	}{
		{"input_per_m", e.InputPerM},
		{"output_per_m", e.OutputPerM},
		{"cache_write_per_m", e.CacheWritePerM},
		{"cache_read_per_m", e.CacheReadPerM},
	} {
		if name, ok := pricingSnapshotAxis(a.rate).(string); ok {
			return fmt.Errorf("%w: %s of the stored row is %s; set %s in the same request to repair it",
				ErrPricingUnrepresentable, a.field, name, a.field)
		}
	}
	switch e.unreturnableTimeField() {
	case "effective_from":
		return fmt.Errorf("%w: effective_from of the stored row is %s, which the API cannot return; it is not editable, so the row can only be deleted",
			ErrPricingUnrepresentable, pricingSnapshotTime(e.effectiveFromInfinity, e.EffectiveFrom))
	case "effective_to":
		return fmt.Errorf("%w: effective_to of the stored row is %s, which the API cannot return; set effective_to in the same request to replace it",
			ErrPricingUnrepresentable, pricingSnapshotTime(e.effectiveToInfinity, *e.EffectiveTo))
	}
	return nil
}

// unreturnableTimeField names the first time column of the entry whose
// stored instant a JSON time cannot say, or "" when both can be returned.
// The journal names such an instant and an edit may replace it, but the
// read projection has no truthful spelling for it (see unreturnableTime).
func (e *PricingEntry) unreturnableTimeField() string {
	if !pricingTimeReturnable(e.effectiveFromInfinity, e.EffectiveFrom) {
		return "effective_from"
	}
	if e.EffectiveTo != nil && !pricingTimeReturnable(e.effectiveToInfinity, *e.EffectiveTo) {
		return "effective_to"
	}
	return ""
}

// unreturnableTime is the read projection's refusal of such an instant: the
// list, the by-id read and the export never answer with a stand-in date.
func (e *PricingEntry) unreturnableTime() error {
	field, infinity, stored := e.unreturnableTimeField(), e.effectiveFromInfinity, e.EffectiveFrom
	if field == "effective_to" {
		infinity, stored = e.effectiveToInfinity, *e.EffectiveTo
	}
	if field == "" {
		return nil
	}
	return fmt.Errorf("%w: %s of the stored row is %s, which the API cannot return",
		ErrPricingUnrepresentable, field, pricingSnapshotTime(infinity, stored))
}

// pricingTimeReturnable reports whether a JSON time can say a stored
// instant, judged in UTC as every entry is scanned: time.Time's own encoder
// decides, so the rule never drifts from what the response would do; an
// open end never can.
func pricingTimeReturnable(infinity pgtype.InfinityModifier, t time.Time) bool {
	_, err := t.UTC().MarshalJSON()
	return infinity == 0 && err == nil
}
