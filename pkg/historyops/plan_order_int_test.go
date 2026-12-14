package historyops

// Integration coverage on a real PostgreSQL stand: the bigint id-list
// statements of the history job plans return ids in numeric order.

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

// planOrderIDTexts is that numeric order as the statements return it.
var planOrderIDTexts = []string{"999999999", "1000000000", "1000000001"}

// planOrderFixture names a tool table and the request marker its rows carry.
type planOrderFixture struct {
	table     string
	requestID string
}

var (
	planOrderCalls       = planOrderFixture{"tool_calls", "req-plan-order-calls"}
	planOrderInvocations = planOrderFixture{"tool_call_invocations", "req-plan-order-invocations"}
)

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
	for _, fx := range []planOrderFixture{planOrderCalls, planOrderInvocations} {
		// Only this fixture's markers identify rows an aborted iteration left.
		_, err := pool.Exec(ctx, "DELETE FROM "+fx.table+" WHERE id = ANY($1::bigint[]) AND request_id = $2",
			planOrderIDs, fx.requestID)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := pool.Exec(ctx, "DELETE FROM "+fx.table+" WHERE org_id = $1::uuid AND id = ANY($2::bigint[])",
				orgID, planOrderIDs)
			require.NoError(t, err)
		})
	}
	for i := len(planOrderIDs) - 1; i >= 0; i-- {
		id := planOrderIDs[i]
		_, err := pool.Exec(ctx, `INSERT INTO tool_calls (id, request_id, org_id, model_used, tool_name, created_at)
		  OVERRIDING SYSTEM VALUE VALUES ($1, $2, $3::uuid, 'glm-5', 'search', $4)`,
			id, planOrderCalls.requestID, orgID, at)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `INSERT INTO tool_call_invocations (id, request_id, org_id, seq, tool_name, created_at)
		  OVERRIDING SYSTEM VALUE VALUES ($1, $2, $3::uuid, 0, 'search', $4)`,
			id, planOrderInvocations.requestID, orgID, at)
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
	cases := []struct {
		family    Family
		toolCalls bool
		got       *[]int64
	}{
		{FamilyToolCalls, true, &work.toolIDs},
		{FamilyToolCallInvocations, false, &work.invocationIDs},
	}
	for _, c := range cases {
		w, args, err := familyScope(ctx, pool, previewSelection(orgID, c.family), c.family)
		require.NoError(t, err)
		require.NoError(t, collectToolRows(ctx, pool, w, args, work, c.toolCalls))
		require.Equal(t, planOrderIDs, *c.got, c.family)
	}
}

func TestRedactableIDs_NumericOrderAcrossDigitBoundary_Integration(t *testing.T) {
	pool, orgID := seedPlanOrderOrg(t)
	ctx := context.Background()
	ids, err := redactableIDs(ctx, pool, previewSelection(orgID, FamilyToolCallInvocations), FamilyToolCallInvocations)
	require.NoError(t, err)
	require.Equal(t, planOrderIDTexts, ids)
}
