package adminstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestMC4StoreListMasksEveryOrgRow(t *testing.T) {
	day := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	db := &mockDB{queryFn: func(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
		require.Contains(t, sql, "JOIN mcp_servers s ON s.id = u.server_id AND s.org_id = u.org_id")
		require.Contains(t, sql, "WHERE u.org_id = $1::uuid")
		require.NotContains(t, sql, "grant")
		require.NotContains(t, sql, "AND s.name")
		require.Contains(t, sql, "u.secret_last4")
		require.Contains(t, sql, "(u.secret_ct <> '') AS has_secret")
		require.NotContains(t, sql, ", u.secret_ct")
		require.Equal(t, []any{"org-a"}, args)
		return &mockPGXRows{data: [][]any{
			{"id-1", "org-a", "server-a", "bridge", "agent-1", "headers", "8rX2", "active", int64(1), nil, day, day, true},
			{"id-2", "org-a", "server-a", "bridge", "agent-2", "oauth", "", "orphaned", int64(2), nil, day, day, false},
		}}, nil
	}}
	rows, err := newForTest(db, nil, nil).ListMCPUserCredentials(t.Context(), "org-a", nil)
	require.NoError(t, err)
	require.Equal(t, []MCPUserCredential{
		{ID: "id-1", OrgID: "org-a", ServerID: "server-a", ServerName: "bridge", AgentKeyID: "agent-1", Kind: "headers", SecretLast4: "8rX2", Status: "active", Version: 1, CreatedAt: day, UpdatedAt: day, HasSecret: true},
		{ID: "id-2", OrgID: "org-a", ServerID: "server-a", ServerName: "bridge", AgentKeyID: "agent-2", Kind: "oauth", Status: "orphaned", Version: 2, CreatedAt: day, UpdatedAt: day},
	}, rows)
}

var errMC4Journal = errors.New("audit insert failed")
var errMC4CommitReply = errors.New("commit reply lost")

type mc4Ledger struct {
	credentialExists bool
	audits           [][]any
	journalDown      bool
	loseCommitReply  bool
	rollbacks        int
}

type mc4Tx struct {
	*mc4Ledger
	t           *testing.T
	deleteRow   bool
	appendAudit []any
}

func (tx *mc4Tx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if sql == `SELECT row_hash FROM admin_audit_logs ORDER BY seq DESC LIMIT 1` {
		return &mockPGXRow{data: [][]any{{"previous-hash"}}}
	}
	require.Contains(tx.t, sql, "DELETE FROM mcp_user_credentials u USING mcp_servers s")
	require.Contains(tx.t, sql, "WHERE u.org_id = $1::uuid AND s.name = $2 AND u.agent_key_id = $3::uuid")
	require.Contains(tx.t, sql, "s.id = u.server_id AND s.org_id = u.org_id")
	require.Equal(tx.t, []any{"org-a", "bridge", "agent-1"}, args)
	if !tx.credentialExists {
		return &mockPGXRow{err: pgx.ErrNoRows}
	}
	tx.deleteRow = true
	return &mockPGXRow{data: [][]any{{"cred-1"}}}
}

func (*mc4Tx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected query")
}

func (tx *mc4Tx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	switch {
	case sql == "SELECT set_config('app.current_org', $1, true)":
		require.Equal(tx.t, []any{"org-a"}, args)
	case sql == "SELECT pg_advisory_xact_lock(hashtext(current_database() || ':admin_audit_logs:append'))":
		require.True(tx.t, tx.deleteRow)
	default:
		require.Contains(tx.t, sql, "INSERT INTO admin_audit_logs")
		require.True(tx.t, tx.deleteRow, "audit must use the transaction that did the delete")
		if tx.journalDown {
			return pgconn.CommandTag{}, errMC4Journal
		}
		tx.appendAudit = args
	}
	return pgconn.NewCommandTag("INSERT 1"), nil
}

func (tx *mc4Tx) Commit(context.Context) error {
	require.True(tx.t, tx.deleteRow)
	require.NotEmpty(tx.t, tx.appendAudit, "commit must have a journal row staged")
	tx.credentialExists = false
	tx.audits = append(tx.audits, tx.appendAudit)
	if tx.loseCommitReply {
		return errMC4CommitReply
	}
	return nil
}

func (tx *mc4Tx) Rollback(context.Context) error { tx.rollbacks++; return nil }

func mc4Store(t *testing.T, ledger *mc4Ledger) *Store {
	t.Helper()
	return newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return &mc4Tx{mc4Ledger: ledger, t: t}, nil
	}}, nil, nil)
}

func TestMC4StoreAuditFailureRollsBackDelete(t *testing.T) {
	ledger := &mc4Ledger{credentialExists: true, journalDown: true}
	err := mc4Store(t, ledger).DeleteMCPUserCredentialWithAudit(t.Context(), "org-a", "bridge", "agent-1", AuditLogEntryRecord{ID: "audit-1", AdminID: "root-1"})
	require.ErrorIs(t, err, errMC4Journal)
	require.True(t, ledger.credentialExists)
	require.Empty(t, ledger.audits)
	require.Equal(t, 1, ledger.rollbacks)
}

func TestMC4StoreCommitReplyLossReplay(t *testing.T) {
	ledger := &mc4Ledger{credentialExists: true, loseCommitReply: true}
	entry := AuditLogEntryRecord{ID: "audit-1", AdminID: "root-1", AdminName: "operator", Reason: "disconnect"}
	err := mc4Store(t, ledger).DeleteMCPUserCredentialWithAudit(t.Context(), "org-a", "bridge", "agent-1", entry)
	require.ErrorIs(t, err, errMC4CommitReply)
	entry.ID = "audit-2"
	err = mc4Store(t, ledger).DeleteMCPUserCredentialWithAudit(t.Context(), "org-a", "bridge", "agent-1", entry)
	require.ErrorIs(t, err, ErrNotFound)
	require.False(t, ledger.credentialExists)
	require.Len(t, ledger.audits, 1)
	row := ledger.audits[0]
	require.Equal(t, []any{"audit-1", "delete", "mcp_user_credential"}, row[:3])
	require.JSONEq(t, `{"org_id":"org-a","server":"bridge","agent_id":"agent-1","credential_id":"cred-1"}`, row[3].(string))
	require.Equal(t, []any{"root-1", "operator", "", "previous-hash"}, row[4:8])
	require.Len(t, row[8], 64)
	require.Equal(t, []any{2, "", "", "disconnect"}, row[9:13])
}
