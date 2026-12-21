package adminstore

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Membership is what a subject holds on one organization: the membership
// row's role and every permission that role grants. It reports facts only;
// whether a caller may act on them is the caller's decision.
type Membership struct {
	OrgID  string  `json:"org_id"`
	UserID string  `json:"user_id"`
	Role   OrgRole `json:"role"`
	// Permissions is what Role grants, in AllPermissions order. A role the
	// matrix does not know grants nothing.
	Permissions []Permission `json:"permissions"`
}

// membershipQuerier is the read surface of the lookup; pgx.Tx, *pgxpool.Pool
// and auditTx all satisfy it.
type membershipQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// membershipTxBeginner opens the transaction WithMembership runs on. The
// pool-backed pgxdb satisfies it through its embedded *pgxpool.Pool.
type membershipTxBeginner interface {
	BeginTx(ctx context.Context, txOptions pgx.TxOptions) (pgx.Tx, error)
}

// MembershipInTx reads subject's membership of orgID on the caller's open
// transaction, so the facts come from the same snapshot as the caller's
// writes. Nothing is written or locked. An absent membership — including an
// unknown organization — is ErrNotFound; any other error must not be read as
// absence. Account state (admin_users.active) and root status belong to the
// session layer and are not reported.
func MembershipInTx(ctx context.Context, tx pgx.Tx, orgID, subject string) (Membership, error) {
	if tx == nil {
		return Membership{}, fmt.Errorf("membership lookup requires an open transaction")
	}
	return loadMembership(ctx, tx, orgID, subject)
}

func loadMembership(ctx context.Context, q membershipQuerier, orgID, subject string) (Membership, error) {
	var m Membership
	err := q.QueryRow(ctx, `
		SELECT user_id::text, org_id::text, role
		FROM admin_org_memberships
		WHERE user_id = $1 AND org_id = $2
	`, subject, orgID).Scan(&m.UserID, &m.OrgID, &m.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return Membership{}, ErrNotFound
	}
	if err != nil {
		return Membership{}, fmt.Errorf("read membership: %w", err)
	}
	m.Permissions = permissionsGrantedBy(m.Role)
	return m, nil
}

// permissionsGrantedBy lists what role grants, in AllPermissions order.
func permissionsGrantedBy(role OrgRole) []Permission {
	held := rolePermissions[string(role)]
	out := make([]Permission, 0, len(held))
	for _, p := range AllPermissions() {
		if _, ok := held[p]; ok {
			out = append(out, p)
		}
	}
	return out
}

// WithMembership runs fn in one read-committed transaction with subject's
// membership of orgID already resolved on that transaction. The transaction's
// app.current_org GUC is pinned to orgID, so row-level security scopes every
// org-isolated table fn touches to exactly the organization the membership
// was read for; nothing here disables it. fn runs only when the membership
// exists — ErrNotFound otherwise — and every error, including one fn returns,
// rolls the transaction back.
func (s *Store) WithMembership(ctx context.Context, orgID, subject string, fn func(ctx context.Context, tx pgx.Tx, m Membership) error) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("database not available")
	}
	if fn == nil {
		return fmt.Errorf("membership transaction requires a function")
	}
	begin, ok := s.db.(membershipTxBeginner)
	if !ok {
		return fmt.Errorf("membership transaction requires a database pool")
	}
	tx, err := begin.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("begin membership tx: %w", err)
	}
	// WithoutCancel so a canceled caller still releases the connection; a
	// no-op after Commit.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.current_org', $1, true)", orgID); err != nil {
		return fmt.Errorf("set membership isolation GUC: %w", err)
	}
	m, err := MembershipInTx(ctx, tx, orgID, subject)
	if err != nil {
		return err
	}
	if err := fn(ctx, tx, m); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
