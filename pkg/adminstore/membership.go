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

// membershipReadSQL reads one membership fact; $1 is the subject, $2 the org.
const membershipReadSQL = `SELECT user_id::text, org_id::text, role
	FROM admin_org_memberships
	WHERE user_id = $1 AND org_id = $2`

// FOR SHARE blocks the revocation writers (membership DELETE, role UPDATE)
// while sharing the row with other readers, so concurrent re-checks never
// block each other.
const membershipReadLockedSQL = membershipReadSQL + ` FOR SHARE`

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

// LockedMembershipInTx reads subject's membership of orgID on the caller's
// open transaction and holds FOR SHARE on the membership row until that
// transaction ends. A concurrent revocation — a membership DELETE or the
// role-changing UPDATE of SetOrgMembership — then blocks until the caller
// commits or rolls back. Whichever takes the row first wins: a revocation
// that gets the row first leaves nothing to report, and a re-check that
// gets it first lets the caller's outcome commit before the revocation
// applies. FOR SHARE (not FOR KEY SHARE) because a role downgrade changes a
// non-key column, which FOR KEY SHARE would not block.
//
// The caller must run at READ COMMITTED (the Postgres default): a revocation
// committed before the locked read is then seen as plain absence, and a
// revocation that commits while the read waits leaves no row to report. Under
// REPEATABLE READ or SERIALIZABLE the same revocation instead fails the read
// with a serialization error. Both are refusals — every error, including that
// one, must be treated as denial. ErrNotFound (unknown subject, unknown or
// foreign organization) is a refusal too, and one indistinguishable from the
// other. A nil error reports the row's current role, not that any particular
// permission is held: a downgrade that committed first yields the lower role
// with a nil error, so the caller must require its permission in
// Membership.Permissions. The lookup writes nothing, pins no session state
// and audits nothing;
// it answers a question and grants nothing. Root bypass and account state
// (admin_users.active) stay with the caller.
func LockedMembershipInTx(ctx context.Context, tx pgx.Tx, orgID, subject string) (Membership, error) {
	if tx == nil {
		return Membership{}, fmt.Errorf("membership lookup requires an open transaction")
	}
	return loadMembershipLocked(ctx, tx, orgID, subject)
}

// scanMembership turns one membership row into the reported facts; the
// unlocked and the locked reader share it so both answer by the same rules.
func scanMembership(row pgx.Row) (Membership, error) {
	var m Membership
	err := row.Scan(&m.UserID, &m.OrgID, &m.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return Membership{}, ErrNotFound
	}
	if err != nil {
		return Membership{}, fmt.Errorf("read membership: %w", err)
	}
	m.Permissions = permissionsGrantedBy(m.Role)
	return m, nil
}

func loadMembership(ctx context.Context, q membershipQuerier, orgID, subject string) (Membership, error) {
	return scanMembership(q.QueryRow(ctx, membershipReadSQL, subject, orgID))
}

func loadMembershipLocked(ctx context.Context, q membershipQuerier, orgID, subject string) (Membership, error) {
	return scanMembership(q.QueryRow(ctx, membershipReadLockedSQL, subject, orgID))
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
