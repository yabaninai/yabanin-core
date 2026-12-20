package adminstore

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ErrAttemptPage reports an invalid attempt page request.
var ErrAttemptPage = errors.New("invalid attempt page")

// DefaultAttemptPageSize is the page size used when a caller sends none.
const DefaultAttemptPageSize = 25

// MaxAttemptPageSize bounds how many attempts one page may return.
const MaxAttemptPageSize = 100

// AttemptPage is one bounded page of sealed attempt records.
type AttemptPage struct {
	SchemaVersion int             `json:"schema_version"`
	Coverage      string          `json:"coverage"`
	InvocationID  *string         `json:"invocation_id,omitempty"`
	Attempts      []AttemptRecord `json:"attempts,omitempty"`
	NextCursor    string          `json:"next_cursor,omitempty"`
}

// RequestAttempts reads one cursor-bound page for the organization and request.
func (s *Store) RequestAttempts(ctx context.Context, org, request string, key int64, limit int, cursor string) (*AttemptPage, error) {
	if limit < 1 || limit > MaxAttemptPageSize {
		return nil, ErrAttemptPage
	}
	page := AttemptPage{SchemaVersion: 1, Coverage: "unknown"}
	err := s.withOrgReadSnapshot(ctx, org, func(tx auditTx) error {
		inv, err := visibleAttemptParent(ctx, tx, org, request, key)
		if err != nil {
			return err
		}
		page.InvocationID = inv
		page.Coverage, err = attemptCoverage(ctx, tx, org, key, inv)
		if err != nil {
			return err
		}
		if page.Coverage == "unknown" {
			if cursor != "" {
				return ErrAttemptPage
			}
			return nil
		}
		after, err := attemptCursorOrdinal(ctx, tx, org, *inv, cursor)
		if err != nil {
			return err
		}
		page.Attempts, page.NextCursor, err = readAttemptRows(ctx, tx, org, *inv, after, limit)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &page, nil
}

func attemptCoverage(ctx context.Context, tx auditTx, org string, key int64, inv *string) (string, error) {
	if inv == nil {
		return "unknown", nil
	}
	var coverage string
	err := tx.QueryRow(ctx, `SELECT coverage FROM request_attempt_sets WHERE org_id=$1::uuid AND invocation_id=$2::uuid AND row_key=$3 AND schema_version=1`, org, *inv, key).Scan(&coverage)
	if errors.Is(err, pgx.ErrNoRows) {
		return "unknown", nil
	}
	return coverage, err
}

// Project only identity and ownership, never the detail payload or its tool children.
func visibleAttemptParent(ctx context.Context, tx auditTx, org, request string, key int64) (*string, error) {
	a, _ := RequestPayloadAccessFromContext(ctx)
	delegated, _ := resolveDelegatedRowAccess(a)
	a.Grant = false
	var owner, inv *string
	err := tx.QueryRow(ctx, `SELECT user_id::text, invocation_id::text FROM request_logs WHERE org_id=$1::uuid AND request_id=$2 AND id=$3 AND (NOT $4::boolean OR agent_id::text=$5)`, org, request, key, delegated, a.AgentID).Scan(&owner, &inv)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	humanOwner := a.UserID != "" && (a.SubjectType == "" || a.SubjectType == RequestPayloadHuman)
	owned := humanOwner && owner != nil && *owner == a.UserID
	if requestDetailHidden(a, a.DenyOwnHistory, humanOwner, owned, delegated, a.UserID, owner) {
		return nil, ErrNotFound
	}
	return inv, nil
}

func attemptCursorOrdinal(ctx context.Context, tx auditTx, org, inv, cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	id, err := uuid.Parse(cursor)
	if err != nil || cursor != id.String() {
		return 0, ErrAttemptPage
	}
	var after int
	err = tx.QueryRow(ctx, `SELECT ordinal FROM request_attempts WHERE org_id=$1::uuid AND invocation_id=$2::uuid AND continuation=$3::uuid`, org, inv, cursor).Scan(&after)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrAttemptPage
	}
	return after, err
}
