package adminstore

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	pgconn "github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// membershipFakeTx records what the membership helpers do on one transaction.
// Methods it does not implement panic through the nil embed, so an unexpected
// statement cannot pass silently.
type membershipFakeTx struct {
	pgx.Tx
	opts       pgx.TxOptions
	calls      []string
	execArgs   [][]any
	queryArgs  [][]any
	row        pgx.Row
	execErr    error
	committed  bool
	rolledBack bool
}

func (t *membershipFakeTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if t.execErr != nil {
		return pgconn.CommandTag{}, t.execErr
	}
	t.calls = append(t.calls, "exec")
	t.execArgs = append(t.execArgs, args)
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func (t *membershipFakeTx) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	t.calls = append(t.calls, "query")
	t.queryArgs = append(t.queryArgs, args)
	return t.row
}

func (t *membershipFakeTx) Commit(context.Context) error {
	t.committed = true
	return nil
}

func (t *membershipFakeTx) Rollback(context.Context) error {
	if t.committed {
		return pgx.ErrTxClosed
	}
	t.rolledBack = true
	return nil
}

// membershipFakeDB is a mockDB whose transactions are the given fake.
type membershipFakeDB struct {
	*mockDB
	tx       *membershipFakeTx
	beginErr error
}

func (d *membershipFakeDB) BeginTx(_ context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	if d.beginErr != nil {
		return nil, d.beginErr
	}
	d.tx.opts = opts
	return d.tx, nil
}

func membershipRow(role string) pgx.Row {
	return &mockPGXRow{data: [][]interface{}{{"user-7", "org-9", role}}}
}

func newMembershipStore(tx *membershipFakeTx, beginErr error) *Store {
	return newForTest(&membershipFakeDB{mockDB: &mockDB{}, tx: tx, beginErr: beginErr}, nil, nil)
}

func TestMembershipInTx_GrantSetFollowsTheRoleMatrix(t *testing.T) {
	for _, tc := range []struct {
		role string
		want []Permission
	}{
		{"org-admin", []Permission{PermAnalyticsRead, PermRequestsRead, PermLineageRead, PermLineageVerify,
			PermAuditRead, PermSecurityRead, PermSecurityManage, PermKeysManage, PermAgentKeysManage,
			PermBudgetsManage, PermMembersManage, PermRoutingManage, PermPoliciesManage, PermOrgUpdate}},
		{"security_auditor", []Permission{PermAnalyticsRead, PermRequestsRead, PermLineageRead,
			PermLineageVerify, PermAuditRead, PermSecurityRead}},
		{"partner", []Permission{}},
		{"superuser", []Permission{}},
	} {
		t.Run(tc.role, func(t *testing.T) {
			tx := &membershipFakeTx{row: membershipRow(tc.role)}
			m, err := MembershipInTx(t.Context(), tx, "org-9", "user-7")
			require.NoError(t, err)
			require.Equal(t, Membership{OrgID: "org-9", UserID: "user-7", Role: OrgRole(tc.role), Permissions: tc.want}, m)
			require.Equal(t, [][]any{{"user-7", "org-9"}}, tx.queryArgs, "subject binds user_id and org binds org_id")
			require.Equal(t, []string{"query"}, tx.calls, "the lookup must not write, lock or change session state")
		})
	}
}

func TestMembershipInTx_AbsentMembershipIsTypedNotFound(t *testing.T) {
	tx := &membershipFakeTx{row: &mockPGXRow{err: pgx.ErrNoRows}}
	m, err := MembershipInTx(t.Context(), tx, "org-9", "user-7")
	require.ErrorIs(t, err, ErrNotFound)
	require.True(t, IsNotFound(err))
	require.Equal(t, Membership{}, m)
	require.Equal(t, []string{"query"}, tx.calls)
}

func TestMembershipInTx_DriverErrorIsNotAbsence(t *testing.T) {
	boom := errors.New("connection reset")
	tx := &membershipFakeTx{row: &mockPGXRow{err: boom}}
	m, err := MembershipInTx(t.Context(), tx, "org-9", "user-7")
	require.ErrorIs(t, err, boom)
	require.NotErrorIs(t, err, ErrNotFound)
	require.False(t, IsNotFound(err))
	require.Equal(t, Membership{}, m)
}

func TestMembershipInTx_RequiresAnOpenTransaction(t *testing.T) {
	_, err := MembershipInTx(t.Context(), nil, "org-9", "user-7")
	require.ErrorContains(t, err, "requires an open transaction")
}

func TestWithMembership_BindsTheLookupToTheCallbackTransaction(t *testing.T) {
	tx := &membershipFakeTx{row: membershipRow("operator")}
	store := newMembershipStore(tx, nil)
	type ctxKey struct{}
	ctx := context.WithValue(t.Context(), ctxKey{}, "caller")
	var got Membership
	var gotTx pgx.Tx
	err := store.WithMembership(ctx, "org-9", "user-7", func(callbackCtx context.Context, callbackTx pgx.Tx, m Membership) error {
		require.Equal(t, ctx, callbackCtx, "the callback inherits the caller's context")
		got, gotTx = m, callbackTx
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, Membership{OrgID: "org-9", UserID: "user-7", Role: RoleOperator, Permissions: []Permission{
		PermAnalyticsRead, PermRequestsRead, PermLineageRead, PermLineageVerify,
		PermKeysManage, PermAgentKeysManage, PermBudgetsManage, PermRoutingManage}}, got)
	require.Same(t, tx, gotTx, "the callback writes on the transaction the lookup used")
	require.Equal(t, pgx.ReadCommitted, tx.opts.IsoLevel)
	require.Equal(t, []string{"exec", "query"}, tx.calls, "the org scope is pinned before the lookup")
	require.Equal(t, [][]any{{"org-9"}}, tx.execArgs)
	require.True(t, tx.committed)
	require.False(t, tx.rolledBack)
}

func TestWithMembership_FailurePathsNeverCommit(t *testing.T) {
	stopped := errors.New("transition rejected")
	begin := errors.New("pool exhausted")
	guc := errors.New("guc rejected")
	for _, tc := range []struct {
		name         string
		tx           *membershipFakeTx
		beginErr     error
		wantErr      error
		runsCallback bool
	}{
		{name: "callback error", tx: &membershipFakeTx{row: membershipRow("operator")}, wantErr: stopped, runsCallback: true},
		{name: "absent membership", tx: &membershipFakeTx{row: &mockPGXRow{err: pgx.ErrNoRows}}, wantErr: ErrNotFound},
		{name: "scope pin fails", tx: &membershipFakeTx{row: membershipRow("operator"), execErr: guc}, wantErr: guc},
		{name: "begin fails", tx: &membershipFakeTx{}, beginErr: begin, wantErr: begin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			err := newMembershipStore(tc.tx, tc.beginErr).WithMembership(t.Context(), "org-9", "user-7",
				func(context.Context, pgx.Tx, Membership) error {
					called = true
					return stopped
				})
			require.ErrorIs(t, err, tc.wantErr)
			if tc.runsCallback {
				require.True(t, called, "the callback runs once the membership is resolved")
			} else {
				require.False(t, called, "the callback must not run")
			}
			require.False(t, tc.tx.committed)
			if tc.beginErr != nil {
				require.False(t, tc.tx.rolledBack, "a transaction that never opened cannot roll back")
			} else {
				require.True(t, tc.tx.rolledBack, "an opened transaction is always rolled back")
			}
		})
	}
}

func TestWithMembership_RejectsUnusableStoreOrCallback(t *testing.T) {
	boom := errors.New("pool exhausted")
	tx := &membershipFakeTx{row: membershipRow("operator")}
	reject := func(context.Context, pgx.Tx, Membership) error { return boom }
	for _, tc := range []struct {
		name   string
		store  *Store
		fn     func(context.Context, pgx.Tx, Membership) error
		wantEr string
	}{
		{name: "nil store", store: nil, fn: reject, wantEr: "database not available"},
		{name: "no database", store: newForTest(nil, nil, nil), fn: reject, wantEr: "database not available"},
		{name: "nil callback", store: newMembershipStore(tx, nil), fn: nil, wantEr: "requires a function"},
		{name: "database without a pool", store: newForTest(&mockDB{}, nil, nil), fn: reject, wantEr: "requires a database pool"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.store.WithMembership(t.Context(), "org-9", "user-7", tc.fn)
			require.ErrorContains(t, err, tc.wantEr)
			require.NotErrorIs(t, err, boom, "the callback must not run")
		})
	}
	require.Empty(t, tx.calls, "a rejected call opens no transaction")
}
