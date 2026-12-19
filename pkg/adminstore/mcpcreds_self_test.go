package adminstore

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestListOwnMCPUserCredentialsMetadata(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	expires := created.Add(time.Hour)
	db := &mockDB{
		execFn: func(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
			require.Equal(t, "SELECT set_config('app.current_org', $1, true)", sql)
			require.Equal(t, []any{"org-1"}, args)
			return pgconn.NewCommandTag("SELECT 1"), nil
		},
		queryFn: func(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
			require.Contains(t, sql, "WHERE u.org_id = $1::uuid AND u.agent_key_id = $2::uuid AND g.enabled")
			require.Contains(t, sql, "g.org_id = u.org_id AND g.agent_id = u.agent_key_id AND g.server_name = s.name")
			require.NotContains(t, sql, "secret")
			require.Equal(t, []any{"org-1", "agent-1"}, args)
			return &mockPGXRows{data: [][]any{{"cred-one", "bridge", created, expires}, {"cred-two", "other", created, nil}}}, nil
		},
	}
	rows, err := newForTest(db, nil, nil).ListOwnMCPUserCredentials(t.Context(), "org-1", "agent-1")
	require.NoError(t, err)
	require.Equal(t, []MCPUserCredentialMetadata{
		{ID: "cred-one", Name: "bridge", CreatedAt: created, ExpiresAt: &expires},
		{ID: "cred-two", Name: "other", CreatedAt: created},
	}, rows)
}

func TestDeleteOwnMCPUserCredentialReturnsDeletedID(t *testing.T) {
	row := &mockPGXRow{data: [][]any{{"cred-one"}}}
	db := &mockDB{queryRowFn: func(_ context.Context, sql string, args ...any) pgx.Row {
		require.Contains(t, sql, "DELETE FROM mcp_user_credentials")
		require.Contains(t, sql, "WHERE u.org_id = $1::uuid AND s.name = $2 AND u.agent_key_id = $3::uuid")
		require.Contains(t, sql, "g.org_id = u.org_id AND g.agent_id = u.agent_key_id AND g.server_name = s.name AND g.enabled")
		require.Contains(t, sql, "RETURNING u.id::text")
		require.Equal(t, []any{"org-1", "bridge", "agent-1"}, args)
		return row
	}}
	s := newForTest(db, nil, nil)
	id, err := s.DeleteOwnMCPUserCredential(t.Context(), "org-1", "bridge", "agent-1")
	require.NoError(t, err)
	require.Equal(t, "cred-one", id)
	row.err = pgx.ErrNoRows
	id, err = s.DeleteOwnMCPUserCredential(t.Context(), "org-1", "bridge", "agent-1")
	require.ErrorIs(t, err, ErrNotFound)
	require.Empty(t, id)
}
