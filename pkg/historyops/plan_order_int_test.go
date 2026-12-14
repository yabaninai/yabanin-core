package historyops

// Integration coverage on a real PostgreSQL stand (skipped under -short):
// every id-list statement of the history job plans returns bigint ids in
// numeric order across a digit boundary, where text order would put
// "1000000000" before "999999999".

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/testdb"
)

// planOrderIDs cross a digit boundary: 999999999 has nine digits and the
// other two have ten, so text order differs from numeric order.
var planOrderIDs = []int64{999999999, 1000000000, 1000000001}

// planOrderIDTexts is the numeric order written out by hand — the expected
// answer of every test in this file.
var planOrderIDTexts = []string{"999999999", "1000000000", "1000000001"}

var planOrderTables = []string{"tool_calls", "tool_call_invocations"}

// planOrderFamilies are the two bigint families with the flag collectToolRows
// uses to tell tool_calls from invocations.
var planOrderFamilies = []struct {
	family    Family
	toolCalls bool
}{
	{FamilyToolCalls, true},
	{FamilyToolCallInvocations, false},
}

// seedPlanOrderOrg seeds one org with one tool_calls and one
// tool_call_invocations row per id of planOrderIDs and removes them when
// the test ends. The explicit ids (OVERRIDING SYSTEM VALUE) leave the
// identity sequences where earlier tests left them; the rows are inserted
// in reverse numeric order, so only a sort yields an expected order.
func seedPlanOrderOrg(t *testing.T) (testPGPool, string) {
	t.Helper()
	pool := testdb.Postgres(t)
	ctx := context.Background()
	orgID := seedPreviewOrg(t, ctx, pool)
	at := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	for _, table := range planOrderTables {
		// A row left by an aborted earlier iteration holds the primary key.
		_, err := pool.Exec(ctx, "DELETE FROM "+table+" WHERE id = ANY($1::bigint[])", planOrderIDs)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := pool.Exec(ctx, "DELETE FROM "+table+" WHERE id = ANY($1::bigint[])", planOrderIDs)
			require.NoError(t, err)
		})
	}
	for i := len(planOrderIDs) - 1; i >= 0; i-- {
		id := planOrderIDs[i]
		_, err := pool.Exec(ctx, `INSERT INTO tool_calls (id, request_id, org_id, model_used, tool_name, created_at)
		  OVERRIDING SYSTEM VALUE VALUES ($1, $2, $3::uuid, 'glm-5', 'search', $4)`,
			id, "req-plan-order-calls", orgID, at)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO tool_call_invocations (id, request_id, org_id, seq, tool_name, created_at)
		  OVERRIDING SYSTEM VALUE VALUES ($1, $2, $3::uuid, 0, 'search', $4)`,
			id, "req-plan-order-invocations", orgID, at)
		require.NoError(t, err)
	}
	return pool, orgID
}

func TestPlanFamilyIDs_NumericOrderAcrossDigitBoundary_Integration(t *testing.T) {
	pool, orgID := seedPlanOrderOrg(t)
	ctx := context.Background()
	for _, family := range []Family{FamilyToolCalls, FamilyToolCallInvocations} {
		ids, err := planFamilyIDs(ctx, pool, previewSelection(orgID, family), family)
		require.NoError(t, err)
		require.Equal(t, planOrderIDTexts, ids, family)
	}
}

func TestPlanStandaloneToolIDs_NumericOrderAcrossDigitBoundary_Integration(t *testing.T) {
	pool, orgID := seedPlanOrderOrg(t)
	ctx := context.Background()
	r := &ArchiveRemoveHotRunner{DB: pool}
	for _, family := range []Family{FamilyToolCalls, FamilyToolCallInvocations} {
		ids, err := r.planStandaloneToolIDs(ctx, previewSelection(orgID, family), family, nil)
		require.NoError(t, err)
		require.Equal(t, planOrderIDTexts, ids, family)
	}
}

func TestCollectToolRows_NumericOrderAcrossDigitBoundary_Integration(t *testing.T) {
	pool, orgID := seedPlanOrderOrg(t)
	ctx := context.Background()
	// No planned request: every seeded row is a standalone id.
	work := &purgeSelection{plannedReqIDs: map[string]bool{}}
	for _, c := range planOrderFamilies {
		w, args, err := familyScope(ctx, pool, previewSelection(orgID, c.family), c.family)
		require.NoError(t, err)
		require.NoError(t, collectToolRows(ctx, pool, w, args, work, c.toolCalls))
	}
	require.Equal(t, planOrderIDs, work.toolIDs)
	require.Equal(t, planOrderIDs, work.invocationIDs)
}

func TestRedactableIDs_NumericOrderAcrossDigitBoundary_Integration(t *testing.T) {
	pool, orgID := seedPlanOrderOrg(t)
	ctx := context.Background()
	ids, err := redactableIDs(ctx, pool, previewSelection(orgID, FamilyToolCallInvocations), FamilyToolCallInvocations)
	require.NoError(t, err)
	require.Equal(t, planOrderIDTexts, ids)
}
