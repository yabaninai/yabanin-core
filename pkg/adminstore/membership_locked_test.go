package adminstore

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	pgconn "github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// lockedMembershipFakeTx records the single statement the locked reader may
// issue; Exec is recorded so a write or session-state change fails the test
// instead of passing silently.
type lockedMembershipFakeTx struct {
	pgx.Tx
	sql      string
	args     []any
	reads    int
	execSQLs []string
	row      pgx.Row
}

func (t *lockedMembershipFakeTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	t.reads++
	t.sql, t.args = sql, args
	return t.row
}

func (t *lockedMembershipFakeTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	t.execSQLs = append(t.execSQLs, sql)
	return pgconn.NewCommandTag("SELECT 1"), nil
}

// lockedMembershipReadSQL is the hand-written statement oracle: one
// parameterized row read scoped by subject and org, taking a shared row lock.
const lockedMembershipReadSQL = `SELECT user_id::text, org_id::text, role
	FROM admin_org_memberships
	WHERE user_id = $1 AND org_id = $2 FOR SHARE`

func TestLockedMembershipInTx_ReportsTheLockedRoleRow(t *testing.T) {
	for _, tc := range []struct {
		role string
		want []Permission
	}{
		{"org-admin", []Permission{PermAnalyticsRead, PermRequestsRead, PermLineageRead, PermLineageVerify,
			PermAuditRead, PermSecurityRead, PermSecurityManage, PermKeysManage, PermAgentKeysManage,
			PermBudgetsManage, PermMembersManage, PermRoutingManage, PermPoliciesManage, PermOrgUpdate}},
		{"reader", []Permission{PermAnalyticsRead, PermRequestsRead, PermLineageRead}},
	} {
		t.Run(tc.role, func(t *testing.T) {
			tx := &lockedMembershipFakeTx{row: membershipRow(tc.role)}
			m, err := LockedMembershipInTx(t.Context(), tx, "org-9", "user-7")
			require.NoError(t, err)
			require.Equal(t, Membership{OrgID: "org-9", UserID: "user-7", Role: OrgRole(tc.role), Permissions: tc.want}, m)
			require.Equal(t, lockedMembershipReadSQL, tx.sql, "one locked read, scoped by subject and org")
			require.Equal(t, []any{"user-7", "org-9"}, tx.args, "subject binds user_id and org binds org_id")
			require.Equal(t, 1, tx.reads)
			require.Empty(t, tx.execSQLs, "the reader writes nothing and changes no session state")
		})
	}
}

func TestLockedMembershipInTx_RefusalPaths(t *testing.T) {
	t.Run("absent membership is typed not-found", func(t *testing.T) {
		tx := &lockedMembershipFakeTx{row: &mockPGXRow{err: pgx.ErrNoRows}}
		m, err := LockedMembershipInTx(t.Context(), tx, "org-9", "user-7")
		require.ErrorIs(t, err, ErrNotFound)
		require.True(t, IsNotFound(err))
		require.Equal(t, Membership{}, m)
	})
	t.Run("a driver error is denial, never absence", func(t *testing.T) {
		boom := errors.New("connection reset")
		tx := &lockedMembershipFakeTx{row: &mockPGXRow{err: boom}}
		m, err := LockedMembershipInTx(t.Context(), tx, "org-9", "user-7")
		require.ErrorIs(t, err, boom)
		require.NotErrorIs(t, err, ErrNotFound)
		require.False(t, IsNotFound(err))
		require.Equal(t, Membership{}, m)
	})
	t.Run("an unknown role grants nothing", func(t *testing.T) {
		tx := &lockedMembershipFakeTx{row: membershipRow("superuser")}
		m, err := LockedMembershipInTx(t.Context(), tx, "org-9", "user-7")
		require.NoError(t, err)
		require.Empty(t, m.Permissions)
	})
	t.Run("a nil transaction is refused", func(t *testing.T) {
		_, err := LockedMembershipInTx(t.Context(), nil, "org-9", "user-7")
		require.ErrorContains(t, err, "requires an open transaction")
	})
}
