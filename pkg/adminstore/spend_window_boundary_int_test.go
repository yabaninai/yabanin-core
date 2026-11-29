package adminstore

// CUI-06-07 boundary semantics against real Postgres (disposable stand,
// skipped in -short like every DB contract): a row landing exactly on `to`
// belongs to the second window only — half-open — so two adjacent windows
// sum to the unsplit result for tokens, credits and cost. The windows sit
// in early 2020, far outside every other fixture's rows, keeping the
// org-scoped and global reads deterministic on the shared stand.

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// boundaryFixture is three priced provider rows and three usage settlements
// at exact timestamps: mid inside [from,to), edge exactly on `to` (the
// boundary row), late inside [to,to2).
type boundaryFixture struct {
	orgID string
	from  time.Time
	to    time.Time
	to2   time.Time
}

func (fx boundaryFixture) marks() []time.Time {
	return []time.Time{fx.from.Add(24 * time.Hour), fx.to, fx.to.Add(24 * time.Hour)}
}

func seedBoundaryFixture(t *testing.T, store *Store) *boundaryFixture {
	t.Helper()
	ctx := context.Background()
	orgID := qaOrg(t, store, ctx)
	token := fmt.Sprintf("cui0607%x", time.Now().UnixNano())
	fx := &boundaryFixture{
		orgID: orgID,
		from:  time.Date(2020, 2, 1, 0, 0, 0, 0, time.UTC),
		to:    time.Date(2020, 3, 1, 0, 0, 0, 0, time.UTC),
		to2:   time.Date(2020, 4, 1, 0, 0, 0, 0, time.UTC),
	}

	// The wallet comes with the org (CreateOrganization); the usage ledger
	// trail is seeded at the exact window marks.
	for i, at := range fx.marks() {
		_, err := store.db.Exec(ctx, `
			INSERT INTO request_logs (
				org_id, model_requested, model_used, status_code, duration_ms,
				tokens_in, tokens_out, created_at, request_id,
				cost_in_usd, counterfactual_cost_usd, cost_status, usage_source,
				home_region
			) VALUES (
				$1::uuid, $2, $2, 200, 100, 100, 0, $3, $4,
				1.00, 2.00, 'priced', 'provider', 'GLOBAL')`,
			orgID, token+"-m", at, fmt.Sprintf("%s-r%d", token, i))
		require.NoError(t, err, "seed boundary request_log %d", i)
		_, err = store.db.Exec(ctx, `
			INSERT INTO credit_transactions (org_id, amount_cents, balance_after, type, created_at)
			VALUES ($1, -10, 90, 'usage', $2)`, orgID, at)
		require.NoError(t, err, "seed boundary credit transaction %d", i)
	}

	t.Cleanup(func() {
		_, _ = store.db.Exec(context.Background(),
			`DELETE FROM request_logs WHERE request_id LIKE $1`, token+"%")
		_, _ = store.db.Exec(context.Background(),
			`DELETE FROM credit_transactions WHERE org_id = $1`, orgID)
	})
	return fx
}

// rollupLine returns the measured amount of one unit line, failing the test
// when the line is unknown (the fixture guarantees measurement).
func rollupLine(t *testing.T, rollup *UnitSpendRollup, unit string) float64 {
	t.Helper()
	for _, line := range rollup.Lines {
		if line.Unit == unit {
			require.NotNil(t, line.Measure.Amount, "%s line must be measured by the fixture", unit)
			return *line.Measure.Amount
		}
	}
	t.Fatalf("rollup lines miss the %s unit", unit)
	return 0
}

func TestSpendWindow_BoundaryIsHalfOpen_Integration(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	fx := seedBoundaryFixture(t, store)

	// Window 1 [from,to): mid only — the boundary row must be excluded
	// (a closed BETWEEN counts it here AND in window 2).
	w1, err := store.GetUnitSpendRollup(ctx, fx.orgID, fx.from, fx.to)
	require.NoError(t, err)
	assert.Equal(t, int64(1), w1.Requests, "boundary row at `to` must be excluded")
	assert.InDelta(t, 100.0, rollupLine(t, w1, UnitTokens), 1e-9)
	assert.InDelta(t, 10.0, rollupLine(t, w1, UnitCredits), 1e-9)
	assert.InDelta(t, 1.0, rollupLine(t, w1, UnitUSD), 1e-9)

	// Window 2 [to,to2): edge + late.
	w2, err := store.GetUnitSpendRollup(ctx, fx.orgID, fx.to, fx.to2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), w2.Requests)
	assert.InDelta(t, 200.0, rollupLine(t, w2, UnitTokens), 1e-9)
	assert.InDelta(t, 20.0, rollupLine(t, w2, UnitCredits), 1e-9)
	assert.InDelta(t, 2.0, rollupLine(t, w2, UnitUSD), 1e-9)

	// Unsplit [from,to2): mid + edge + late. Adjacent windows must sum to
	// the unsplit result for tokens, credits and cost.
	w3, err := store.GetUnitSpendRollup(ctx, fx.orgID, fx.from, fx.to2)
	require.NoError(t, err)
	assert.Equal(t, int64(3), w3.Requests)
	assert.InDelta(t, 300.0, rollupLine(t, w3, UnitTokens), 1e-9)
	assert.InDelta(t, 30.0, rollupLine(t, w3, UnitCredits), 1e-9)
	assert.InDelta(t, 3.0, rollupLine(t, w3, UnitUSD), 1e-9)

	// Cost views follow the same convention (cache + per-org + global).
	cache1, err := store.GetCacheAnalytics(ctx, fx.orgID, fx.from, fx.to)
	require.NoError(t, err)
	assert.Equal(t, int64(1), cache1.TotalRequests, "cache view must exclude the boundary row")

	cost1, err := store.GetCostAnalytics(ctx, fx.orgID, fx.from, fx.to, "")
	require.NoError(t, err)
	assert.Equal(t, 1, cost1.RequestCount, "cost report must exclude the boundary row")
	assert.InDelta(t, 1.0, cost1.TotalCostUSD, 1e-6)

	global1, err := store.GetGlobalCostStats(ctx, fx.from, fx.to)
	require.NoError(t, err)
	assert.Equal(t, 1, global1.RequestCount, "global cost report must exclude the boundary row")

	global2, err := store.GetGlobalCostStats(ctx, fx.to, fx.to2)
	require.NoError(t, err)
	global3, err := store.GetGlobalCostStats(ctx, fx.from, fx.to2)
	require.NoError(t, err)
	assert.Equal(t, global3.RequestCount, global1.RequestCount+global2.RequestCount,
		"adjacent global windows must sum to the unsplit result")
}
