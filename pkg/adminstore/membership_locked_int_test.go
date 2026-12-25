package adminstore

// Live-PG acceptance for the locked membership re-check: the shared row lock
// serializes the reader against a concurrent revocation (DELETE or role
// UPDATE), a revocation committed before the read is an absence, and a
// revocation landing after a repeatable-read snapshot fails closed. Row
// counts and role facts are read back through the privileged pool.

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// Blocking waits are bounded: the blocked side must still be unfinished after
// membershipBlockedWindow, and the released side must finish within
// membershipReleaseWindow.
const (
	membershipBlockedWindow  = 500 * time.Millisecond
	membershipReleaseWindow  = 15 * time.Second
	membershipRevokerTimeout = 30 * time.Second
)

// membershipAwait waits for the goroutine holding done to report, bounded by
// the window, and returns the reported error with whether one arrived. The
// error is returned rather than dropped so the caller asserts it exactly once.
func membershipAwait(done <-chan error, within time.Duration) (error, bool) {
	timer := time.NewTimer(within)
	defer timer.Stop()
	select {
	case err := <-done:
		return err, true
	case <-timer.C:
		return nil, false
	}
}

// seedLockedMember grants role to a fresh admin user on org. The insert is
// local so the seed carries the test's context end to end.
func seedLockedMember(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org string, role OrgRole) string {
	t.Helper()
	var user string
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO admin_users (email, password_hash, active) VALUES ($1, 'x', true) RETURNING id::text`,
		fmt.Sprintf("locked-%d@example.test", time.Now().UnixNano())).Scan(&user))
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM admin_users WHERE id = $1`, user)
	})
	store := New(pool, slog.Default(), nil)
	_, err := store.SetOrgMembership(ctx, user, org, role)
	require.NoError(t, err)
	return user
}

func TestLockedMembershipInTx_Integration(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	org := seedByokOrg(t, pool, "mbr-lock")
	other := seedByokOrg(t, pool, "mbr-lock-other")
	user := seedLockedMember(t, ctx, pool, org, RoleOrgAdmin)
	tx := beginMembershipTx(t, ctx, pool)

	t.Run("a member holding security.manage is granted", func(t *testing.T) {
		m, err := LockedMembershipInTx(ctx, tx, org, user)
		require.NoError(t, err)
		require.Equal(t, Membership{OrgID: org, UserID: user, Role: RoleOrgAdmin, Permissions: []Permission{
			PermAnalyticsRead, PermRequestsRead, PermLineageRead, PermLineageVerify,
			PermAuditRead, PermSecurityRead, PermSecurityManage, PermKeysManage, PermAgentKeysManage,
			PermBudgetsManage, PermMembersManage, PermRoutingManage, PermPoliciesManage, PermOrgUpdate}}, m)
	})

	t.Run("a non-member is refused", func(t *testing.T) {
		m, err := LockedMembershipInTx(ctx, tx, org, "018c2f3e-9c1a-7c34-9f2e-0d5a1b6c3e4f")
		require.ErrorIs(t, err, ErrNotFound)
		require.Equal(t, Membership{}, m)
	})

	t.Run("another organization's member is refused like an unknown one", func(t *testing.T) {
		foreign, err := LockedMembershipInTx(ctx, tx, other, user)
		require.ErrorIs(t, err, ErrNotFound)
		require.Equal(t, Membership{}, foreign)
		unknown, err := LockedMembershipInTx(ctx, tx, org, "018c2f3e-9c1a-7c34-9f2e-0d5a1b6c3e4f")
		require.ErrorIs(t, err, ErrNotFound)
		require.Equal(t, Membership{}, unknown)
	})

	t.Run("a member whose role no longer grants the permission is refused", func(t *testing.T) {
		reader := seedLockedMember(t, ctx, pool, org, RoleReader)
		m, err := LockedMembershipInTx(ctx, beginMembershipTx(t, ctx, pool), org, reader)
		require.NoError(t, err)
		require.Equal(t, RoleReader, m.Role)
		require.Equal(t, []Permission{PermAnalyticsRead, PermRequestsRead, PermLineageRead}, m.Permissions)
		require.NotContains(t, m.Permissions, PermSecurityManage)
	})

	t.Run("a member whose membership was deleted is refused", func(t *testing.T) {
		gone := seedLockedMember(t, ctx, pool, org, RoleOperator)
		require.NoError(t, store.DeleteOrgMembership(ctx, gone, org))
		_, err := LockedMembershipInTx(ctx, beginMembershipTx(t, ctx, pool), org, gone)
		require.ErrorIs(t, err, ErrNotFound)
	})
}

func TestLockedMembershipInTx_RevocationWaits_Integration(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	org := seedByokOrg(t, pool, "mbr-lock-wait")
	// Every concurrent participant — revoker or spawned reader — runs under
	// this deadline: a lock that never frees cancels the statement and
	// reports, instead of pinning the test binary.
	workerCtx, cancelWorkers := context.WithTimeout(ctx, membershipRevokerTimeout)
	defer cancelWorkers()

	t.Run("a revocation waits while the reader holds the row", func(t *testing.T) {
		user := seedLockedMember(t, ctx, pool, org, RoleOrgAdmin)
		reader := beginMembershipTx(t, ctx, pool)
		m, err := LockedMembershipInTx(ctx, reader, org, user)
		require.NoError(t, err)
		require.Equal(t, RoleOrgAdmin, m.Role)

		revoked := make(chan error, 1)
		go func() { revoked <- store.DeleteOrgMembership(workerCtx, user, org) }()
		_, blocked := membershipAwait(revoked, membershipBlockedWindow)
		require.False(t, blocked, "the revocation must block while the reader holds FOR SHARE")
		require.NoError(t, reader.Commit(ctx))
		revokedErr, released := membershipAwait(revoked, membershipReleaseWindow)
		require.True(t, released, "committing the reader must release the blocked revocation")
		require.NoError(t, revokedErr)
		roles, err := store.GetUserOrgRoles(ctx, user)
		require.NoError(t, err)
		require.Empty(t, roles, "the released revocation deletes the membership")
	})

	t.Run("a role change waits while the reader holds the row", func(t *testing.T) {
		user := seedLockedMember(t, ctx, pool, org, RoleOrgAdmin)
		reader := beginMembershipTx(t, ctx, pool)
		_, err := LockedMembershipInTx(ctx, reader, org, user)
		require.NoError(t, err)

		downgraded := make(chan error, 1)
		go func() {
			_, err := store.SetOrgMembership(workerCtx, user, org, RoleReader)
			downgraded <- err
		}()
		_, blocked := membershipAwait(downgraded, membershipBlockedWindow)
		require.False(t, blocked, "a role downgrade must block on FOR SHARE even though it changes no key column")
		require.NoError(t, reader.Rollback(ctx))
		downgradeErr, released := membershipAwait(downgraded, membershipReleaseWindow)
		require.True(t, released, "ending the reader must release the blocked role change")
		require.NoError(t, downgradeErr)
		m, err := LockedMembershipInTx(ctx, beginMembershipTx(t, ctx, pool), org, user)
		require.NoError(t, err)
		require.Equal(t, RoleReader, m.Role)
		require.NotContains(t, m.Permissions, PermSecurityManage,
			"the next re-check refuses the downgraded member")
	})

	t.Run("a rolled-back revocation leaves the member intact", func(t *testing.T) {
		user := seedLockedMember(t, ctx, pool, org, RoleOrgAdmin)
		revoker := beginMembershipTx(t, ctx, pool)
		_, err := revoker.Exec(ctx,
			`DELETE FROM admin_org_memberships WHERE user_id = $1 AND org_id = $2`, user, org)
		require.NoError(t, err)

		reader := beginMembershipTx(t, ctx, pool)
		found := make(chan error, 1)
		go func() { _, err := LockedMembershipInTx(workerCtx, reader, org, user); found <- err }()
		_, blocked := membershipAwait(found, membershipBlockedWindow)
		require.False(t, blocked, "the reader must wait for the in-flight revocation")
		require.NoError(t, revoker.Rollback(ctx))
		readErr, released := membershipAwait(found, membershipReleaseWindow)
		require.True(t, released, "rolling the revocation back must release the waiting reader")
		require.NoError(t, readErr, "a rolled-back revocation never refuses the member")
	})
}

func TestLockedMembershipInTx_RevokedDuringRead_Integration(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	org := seedByokOrg(t, pool, "mbr-lock-race")
	// Spawned reads and the revocation run under this deadline: a lock that
	// never frees cancels the statement and reports, instead of pinning the
	// test binary.
	workerCtx, cancelWorkers := context.WithTimeout(ctx, membershipRevokerTimeout)
	defer cancelWorkers()

	t.Run("a revocation committed before the read is an absence", func(t *testing.T) {
		user := seedLockedMember(t, ctx, pool, org, RoleOrgAdmin)
		require.NoError(t, store.DeleteOrgMembership(ctx, user, org))
		_, err := LockedMembershipInTx(ctx, beginMembershipTx(t, ctx, pool), org, user)
		require.ErrorIs(t, err, ErrNotFound)
	})

	t.Run("an in-flight revocation blocks the reader and then reads as absent", func(t *testing.T) {
		user := seedLockedMember(t, ctx, pool, org, RoleOrgAdmin)
		revoker := beginMembershipTx(t, ctx, pool)
		_, err := revoker.Exec(ctx,
			`DELETE FROM admin_org_memberships WHERE user_id = $1 AND org_id = $2`, user, org)
		require.NoError(t, err)

		reader := beginMembershipTx(t, ctx, pool)
		found := make(chan error, 1)
		go func() { _, err := LockedMembershipInTx(workerCtx, reader, org, user); found <- err }()
		_, blocked := membershipAwait(found, membershipBlockedWindow)
		require.False(t, blocked, "the reader must wait for the uncommitted revocation")
		require.NoError(t, revoker.Commit(ctx))
		readErr, released := membershipAwait(found, membershipReleaseWindow)
		require.True(t, released, "committing the revocation must release the waiting reader")
		require.ErrorIs(t, readErr, ErrNotFound,
			"at read committed the committed revocation is a refusal, never the stale member")
	})

	t.Run("under repeatable read a revocation after the snapshot fails closed", func(t *testing.T) {
		user := seedLockedMember(t, ctx, pool, org, RoleOrgAdmin)
		reader, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
		require.NoError(t, err)
		t.Cleanup(func() { _ = reader.Rollback(context.WithoutCancel(ctx)) })

		// A plain read fixes the repeatable-read snapshot while taking no row
		// lock, so the revocation below can commit before any locked read:
		// the first locked read is the one that observes the conflict.
		var seen OrgRole
		require.NoError(t, reader.QueryRow(ctx,
			`SELECT role FROM admin_org_memberships WHERE user_id = $1 AND org_id = $2`,
			user, org).Scan(&seen))
		require.Equal(t, RoleOrgAdmin, seen, "the snapshot starts at the granted role")

		require.NoError(t, store.DeleteOrgMembership(workerCtx, user, org),
			"the plain snapshot read holds no row lock, so the revocation commits at once")

		_, err = LockedMembershipInTx(ctx, reader, org, user)
		require.Error(t, err, "the locked re-read must fail closed, not report the stale member")
		require.NotErrorIs(t, err, ErrNotFound)
		var denied *pgconn.PgError
		require.ErrorAs(t, err, &denied)
		require.Equal(t, "40001", denied.Code,
			"repeatable read reports the concurrent revocation as a serialization failure")
	})
}
