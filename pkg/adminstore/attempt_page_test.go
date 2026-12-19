package adminstore

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

type attemptQueryProbe struct {
	auditTx
	query string
	args  []any
	rows  *mockPGXRows
}

func (p *attemptQueryProbe) Query(_ context.Context, q string, args ...any) (pgx.Rows, error) {
	p.query = q
	p.args = args
	return p.rows, nil
}

func TestAttemptPageLookahead(t *testing.T) {
	p := attemptQueryProbe{rows: &mockPGXRows{data: [][]any{
		{3, 1, 1, "a", "provider", "model", "executed", false, nil, "completed", "", nil, nil, nil, "third"},
		{5, 2, 1, "b", "provider", "model", "executed", false, nil, "completed", "", nil, nil, nil, "fifth"},
		{6, 2, 2, "b", "provider", "model", "executed", false, nil, "completed", "", nil, nil, nil, "sixth"},
	}}}
	rows, next, err := readAttemptRows(t.Context(), &p, "org-a", "inv-a", 2, 2)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, 3, rows[0].Ordinal)
	require.Equal(t, 5, rows[1].Ordinal)
	require.Equal(t, "fifth", next)
	require.Contains(t, p.query, "WHERE org_id=$1::uuid AND invocation_id=$2::uuid AND ordinal>$3 ORDER BY ordinal LIMIT $4")
	require.Equal(t, []any{"org-a", "inv-a", 2, 3}, p.args)
	p.rows.idx = 0
	p.rows.err = errors.New("read failed after lookahead")
	_, _, err = readAttemptRows(t.Context(), &p, "org-a", "inv-a", 2, 2)
	require.ErrorIs(t, err, p.rows.err)
}

func TestAttemptPageEmptyCoverage(t *testing.T) {
	for _, coverage := range []string{"complete", "partial", "unknown"} {
		b, err := json.Marshal(AttemptPage{Coverage: coverage, SchemaVersion: 1})
		require.NoError(t, err)
		require.JSONEq(t, `{"schema_version":1,"coverage":"`+coverage+`"}`, string(b))
	}
}
