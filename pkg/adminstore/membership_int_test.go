package adminstore

// Live-PG acceptance for the transaction-bound membership lookup: the facts,
// the read on the caller's own transaction, rollback, and org isolation under
// the PRODUCTION pool posture (PostgresApp: SET ROLE yabanin_app + region
// GUC, NOBYPASSRLS). Row counts are read back through the privileged pool so
// they are real persistence checks, not RLS-filtered views.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/testdb"
)

// inboxWriter is satisfied by the pool and an open transaction.
type inboxWriter interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// insertInboxRow is the investigation-shaped write a caller persists beside
// its membership facts.
func insertInboxRow(ctx context.Context, w inboxWriter, orgID, groupKey string) error {
	_, err := w.Exec(ctx, `
		INSERT INTO security_inbox (org_id, group_key, severity, confidence,
			first_seen, last_seen, first_event_id, last_event_id)
		VALUES ($1, $2, 'high', 0.9, now(), now(), 'ev-1', 'ev-1')`, orgID, groupKey)
	return err
}

func countInboxRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM security_inbox WHERE org_id = $1`, orgID).Scan(&n))
	return n
}

func currentOrgScope(t *testing.T, ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}) string {
	t.Helper()
	var scope string
	require.NoError(t, q.QueryRow(ctx, `SELECT current_setting('app.current_org', true)`).Scan(&scope))
	return scope
}

// beginMembershipTx opens a transaction that is rolled back at cleanup. A
// probe expected to fail gets its own: one failed statement aborts a
// PostgreSQL transaction, so a shared one would poison the reads after it.
func beginMembershipTx(t *testing.T, ctx context.Context, pool *pgxpool.Pool) pgx.Tx {
	t.Helper()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
	return tx
}

func TestMembershipInTx_Integration(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	org := seedByokOrg(t, pool, "mbr-facts")
	user := seedInviteAdminUser(t, pool, fmt.Sprintf("member-%d@example.test", time.Now().UnixNano()))
	_, err := store.SetOrgMembership(ctx, user, org, RoleSecurityAuditor)
	require.NoError(t, err)
	tx := beginMembershipTx(t, ctx, pool)

	m, err := MembershipInTx(ctx, tx, org, user)
	require.NoError(t, err)
	require.Equal(t, Membership{OrgID: org, UserID: user, Role: RoleSecurityAuditor, Permissions: []Permission{
		PermAnalyticsRead, PermRequestsRead, PermLineageRead, PermLineageVerify, PermAuditRead, PermSecurityRead}}, m)

	for _, tc := range []struct {
		name           string
		orgID, subject string
	}{
		{"unknown subject", org, uuid.NewString()},
		{"unknown organization", uuid.NewString(), user},
	} {
		t.Run(tc.name+" is typed not-found", func(t *testing.T) {
			absent, err := MembershipInTx(ctx, tx, tc.orgID, tc.subject)
			require.ErrorIs(t, err, ErrNotFound)
			require.Equal(t, Membership{}, absent)
		})
	}

	t.Run("malformed identifier is an error, never absence", func(t *testing.T) {
		_, err := MembershipInTx(ctx, beginMembershipTx(t, ctx, pool), "not-a-uuid", user)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrNotFound)
	})

	t.Run("reads the caller's uncommitted change on that transaction only", func(t *testing.T) {
		writer := beginMembershipTx(t, ctx, pool)
		_, err := writer.Exec(ctx, `UPDATE admin_org_memberships SET role = $1 WHERE user_id = $2 AND org_id = $3`,
			RoleOperator, user, org)
		require.NoError(t, err)
		changed, err := MembershipInTx(ctx, writer, org, user)
		require.NoError(t, err)
		require.Equal(t, RoleOperator, changed.Role, "the lookup runs on the caller's transaction")
		require.Equal(t, []Permission{PermAnalyticsRead, PermRequestsRead, PermLineageRead, PermLineageVerify,
			PermKeysManage, PermAgentKeysManage, PermBudgetsManage, PermRoutingManage}, changed.Permissions)
		committed, err := store.GetUserOrgRoles(ctx, user)
		require.NoError(t, err)
		require.Equal(t, RoleSecurityAuditor, committed[org], "outside that transaction the committed role stands")
		require.NoError(t, writer.Rollback(ctx))
		after, err := MembershipInTx(ctx, beginMembershipTx(t, ctx, pool), org, user)
		require.NoError(t, err)
		require.Equal(t, RoleSecurityAuditor, after.Role, "the rolled-back change left no trace")
	})

	t.Run("a closed transaction is an error, never absence", func(t *testing.T) {
		closed := beginMembershipTx(t, ctx, pool)
		require.NoError(t, closed.Rollback(ctx))
		_, err := MembershipInTx(ctx, closed, org, user)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrNotFound)
	})
}

func TestWithMembership_Integration(t *testing.T) {
	pool := testdb.PostgresPool(t, func(pc *pgxpool.Config) { pc.MaxConns = 1 })
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	org := seedByokOrg(t, pool, "mbr-tx")
	other := seedByokOrg(t, pool, "mbr-tx-other")
	user := seedInviteAdminUser(t, pool, fmt.Sprintf("actor-%d@example.test", time.Now().UnixNano()))
	_, err := store.SetOrgMembership(ctx, user, org, RoleOperator)
	require.NoError(t, err)
	// A pre-existing session scope proves the transaction-local pin neither
	// leaks past the transaction nor clobbers the caller's scope.
	_, err = pool.Exec(ctx, `SELECT set_config('app.current_org', $1, false)`, other)
	require.NoError(t, err)

	var got Membership
	var gotTx pgx.Tx
	var scope string
	err = store.WithMembership(ctx, org, user, func(callbackCtx context.Context, tx pgx.Tx, m Membership) error {
		got, gotTx = m, tx
		scope = currentOrgScope(t, callbackCtx, tx)
		return insertInboxRow(callbackCtx, tx, org, "investigation-1")
	})
	require.NoError(t, err)
	require.Equal(t, Membership{OrgID: org, UserID: user, Role: RoleOperator, Permissions: []Permission{
		PermAnalyticsRead, PermRequestsRead, PermLineageRead, PermLineageVerify,
		PermKeysManage, PermAgentKeysManage, PermBudgetsManage, PermRoutingManage}}, got)
	require.NotNil(t, gotTx)
	require.Equal(t, org, scope, "the org scope is pinned on the callback's transaction")
	require.Equal(t, int64(1), countInboxRows(t, ctx, pool, org), "a nil callback error commits the write")
	require.Equal(t, other, currentOrgScope(t, ctx, pool), "the pin is transaction-local")

	stopped := errors.New("transition rejected")
	err = store.WithMembership(ctx, org, user, func(callbackCtx context.Context, tx pgx.Tx, _ Membership) error {
		if err := insertInboxRow(callbackCtx, tx, org, "investigation-2"); err != nil {
			return err
		}
		return stopped
	})
	require.ErrorIs(t, err, stopped)
	require.Equal(t, int64(1), countInboxRows(t, ctx, pool, org), "a callback error rolls the write back")
	require.Equal(t, other, currentOrgScope(t, ctx, pool))

	called := false
	err = store.WithMembership(ctx, org, uuid.NewString(), func(context.Context, pgx.Tx, Membership) error {
		called = true
		return nil
	})
	require.ErrorIs(t, err, ErrNotFound)
	require.False(t, called, "an absent membership never reaches the callback")
	require.Equal(t, other, currentOrgScope(t, ctx, pool))
}

func TestWithMembership_RLSOrgIsolation_Integration(t *testing.T) {
	privileged := openAdminTestPool(t)
	pool := testdbPostgresApp(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	var role string
	var superuser, bypass bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT current_user, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&role, &superuser, &bypass))
	require.Equal(t, "yabanin_app", role, "RLS assertions are void unless the session is downgraded")
	require.False(t, superuser)
	require.False(t, bypass)

	orgA := seedByokOrg(t, pool, "mbr-rls-a")
	orgB := seedByokOrg(t, pool, "mbr-rls-b")
	member := seedInviteAdminUser(t, pool, fmt.Sprintf("rls-member-%d@example.test", time.Now().UnixNano()))
	_, err := store.SetOrgMembership(ctx, member, orgA, RoleOrgAdmin)
	require.NoError(t, err)
	require.NoError(t, insertInboxRow(ctx, privileged, orgB, "seeded-foreign"))
	require.Equal(t, int64(1), countInboxRows(t, ctx, privileged, orgB), "the foreign row exists before the scoped read")

	// A membership in A never scopes the transaction to B: B's row is
	// invisible, B's write violates the org_isolation policy, and the whole
	// transaction rolls back.
	err = store.WithMembership(ctx, orgA, member, func(callbackCtx context.Context, tx pgx.Tx, _ Membership) error {
		require.Equal(t, orgA, currentOrgScope(t, callbackCtx, tx))
		var visible int64
		require.NoError(t, tx.QueryRow(callbackCtx,
			`SELECT count(*) FROM security_inbox WHERE org_id = $1`, orgB).Scan(&visible))
		require.Zero(t, visible, "another organization's existing row is invisible")
		return insertInboxRow(callbackCtx, tx, orgB, "foreign")
	})
	var denied *pgconn.PgError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, "42501", denied.Code, "row-level security must reject the cross-org write")
	require.Equal(t, int64(1), countInboxRows(t, ctx, privileged, orgB), "the rejected write left no row behind")

	err = store.WithMembership(ctx, orgA, member, func(callbackCtx context.Context, tx pgx.Tx, _ Membership) error {
		return insertInboxRow(callbackCtx, tx, orgA, "own")
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), countInboxRows(t, ctx, privileged, orgA), "the membership's own org stays writable")
}
