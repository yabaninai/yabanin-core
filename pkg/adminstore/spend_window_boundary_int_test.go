package adminstore

// Boundary semantics against real Postgres on the disposable stand: a row
// landing exactly on `to` belongs to the next window only, so adjacent
// windows sum to the unsplit result for tokens, credits and cost.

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
	model string
	from  time.Time
	to    time.Time
	to2   time.Time
}

func (fx boundaryFixture) marks() []time.Time {
	return []time.Time{fx.from.Add(24 * time.Hour), fx.to, fx.to.Add(24 * time.Hour)}
}

// seedCatalogPrice makes every fixture row priced: without a catalog entry
// the coverage read reports the whole window unpriced and the USD line is
// unknown rather than an amount.
func seedCatalogPrice(t *testing.T, store *Store, model string) {
	t.Helper()
	_, err := store.db.Exec(context.Background(),
		`INSERT INTO models_pricing (provider, model, input_per_m, output_per_m) VALUES ('openai-compat', $1, 1.0, 2.0)`, model)
	require.NoError(t, err, "seed catalog price for the fixture model")
}

// seedRequests inserts one $1 / 100-token provider row and one -10¢ usage
// settlement per mark, each row costing 100 tokens, 10 credits and 1 USD.
func seedRequests(t *testing.T, store *Store, orgID, model string, marks []time.Time, token string) {
	t.Helper()
	// Registered before the first insert so a failed seed still removes
	// the rows that made it in.
	t.Cleanup(func() {
		_, _ = store.db.Exec(context.Background(),
			`DELETE FROM request_logs WHERE request_id LIKE $1`, token+"%")
		_, _ = store.db.Exec(context.Background(),
			`DELETE FROM credit_transactions WHERE org_id = $1`, orgID)
		_, _ = store.db.Exec(context.Background(),
			`DELETE FROM models_pricing WHERE model = $1`, model)
	})
	for i, at := range marks {
		_, err := store.db.Exec(context.Background(), `
			INSERT INTO request_logs (
				org_id, model_requested, model_used, status_code, duration_ms,
				tokens_in, tokens_out, created_at, request_id,
				cost_in_usd, counterfactual_cost_usd, cost_status, usage_source,
				home_region
			) VALUES (
				$1::uuid, $2, $2, 200, 100, 100, 0, $3, $4,
				1.00, 2.00, 'priced', 'provider', 'GLOBAL')`,
			orgID, model, at, fmt.Sprintf("%s-r%d", token, i))
		require.NoError(t, err, "seed boundary request_log %d", i)
		_, err = store.db.Exec(context.Background(), `
			INSERT INTO credit_transactions (org_id, amount_cents, balance_after, type, created_at)
			VALUES ($1, -10, 90, 'usage', $2)`, orgID, at)
		require.NoError(t, err, "seed boundary credit transaction %d", i)
	}
}

// seedBoundaryFixture seeds a fresh org (its wallet comes with it) and a
// unique priced model for the window marks. The windows sit in early 2020,
// away from every other fixture's rows, so the global reads stay
// deterministic on the shared stand.
func seedBoundaryFixture(t *testing.T, store *Store) *boundaryFixture {
	t.Helper()
	orgID := qaOrg(t, store, context.Background())
	token := fmt.Sprintf("swb%x", time.Now().UnixNano())
	fx := &boundaryFixture{
		orgID: orgID,
		model: token + "-m",
		from:  time.Date(2020, 2, 1, 0, 0, 0, 0, time.UTC),
		to:    time.Date(2020, 3, 1, 0, 0, 0, 0, time.UTC),
		to2:   time.Date(2020, 4, 1, 0, 0, 0, 0, time.UTC),
	}
	seedCatalogPrice(t, store, fx.model)
	seedRequests(t, store, fx.orgID, fx.model, fx.marks(), token)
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

// requireRollup asserts the hand-counted rollup of n fixture rows.
func requireRollup(t *testing.T, rollup *UnitSpendRollup, rows int64) {
	t.Helper()
	assert.Equal(t, rows, rollup.Requests)
	assert.InDelta(t, float64(rows)*100, rollupLine(t, rollup, UnitTokens), 1e-9)
	assert.InDelta(t, float64(rows)*10, rollupLine(t, rollup, UnitCredits), 1e-9)
	assert.InDelta(t, float64(rows), rollupLine(t, rollup, UnitUSD), 1e-9)
}

// requireCostReport asserts the hand-counted cost report of n fixture rows.
func requireCostReport(t *testing.T, report *CostReport, rows int) {
	t.Helper()
	assert.Equal(t, rows, report.RequestCount)
	assert.InDelta(t, float64(rows), report.TotalCostUSD, 1e-6)
	assert.Equal(t, CoverageComplete, report.Pricing.CoverageStatus, "the fixture model is priced")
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
	requireRollup(t, w1, 1)

	// Window 2 [to,to2): edge + late.
	w2, err := store.GetUnitSpendRollup(ctx, fx.orgID, fx.to, fx.to2)
	require.NoError(t, err)
	requireRollup(t, w2, 2)

	// Unsplit [from,to2): mid + edge + late. Adjacent windows must sum to
	// the unsplit result for tokens, credits and cost.
	w3, err := store.GetUnitSpendRollup(ctx, fx.orgID, fx.from, fx.to2)
	require.NoError(t, err)
	requireRollup(t, w3, 3)

	// Cost views follow the same convention (cache + per-org + global).
	cache1, err := store.GetCacheAnalytics(ctx, fx.orgID, fx.from, fx.to)
	require.NoError(t, err)
	assert.Equal(t, int64(1), cache1.TotalRequests, "cache view must exclude the boundary row")
	cache2, err := store.GetCacheAnalytics(ctx, fx.orgID, fx.to, fx.to2)
	require.NoError(t, err)
	assert.Equal(t, int64(2), cache2.TotalRequests)
	cache3, err := store.GetCacheAnalytics(ctx, fx.orgID, fx.from, fx.to2)
	require.NoError(t, err)
	assert.Equal(t, int64(3), cache3.TotalRequests)

	cost1, err := store.GetCostAnalytics(ctx, fx.orgID, fx.from, fx.to, "")
	require.NoError(t, err)
	requireCostReport(t, cost1, 1)
	cost2, err := store.GetCostAnalytics(ctx, fx.orgID, fx.to, fx.to2, "")
	require.NoError(t, err)
	requireCostReport(t, cost2, 2)
	cost3, err := store.GetCostAnalytics(ctx, fx.orgID, fx.from, fx.to2, "")
	require.NoError(t, err)
	requireCostReport(t, cost3, 3)

	global1, err := store.GetGlobalCostStats(ctx, fx.from, fx.to)
	require.NoError(t, err)
	requireCostReport(t, global1, 1)
	global2, err := store.GetGlobalCostStats(ctx, fx.to, fx.to2)
	require.NoError(t, err)
	requireCostReport(t, global2, 2)
	global3, err := store.GetGlobalCostStats(ctx, fx.from, fx.to2)
	require.NoError(t, err)
	requireCostReport(t, global3, 3)
}

// TestBudgetMonth_HalfOpen_Integration: the advertised budget month is
// [monthStart, nextMonthStart) on its USD and carbon reads alike — a row at
// next month's start belongs to the next budget month, never to both.
func TestBudgetMonth_HalfOpen_Integration(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	orgID := qaOrg(t, store, ctx)
	token := fmt.Sprintf("swm%x", time.Now().UnixNano())
	model := token + "-m"
	now := time.Now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	nextMonth := monthStart.AddDate(0, 1, 0)
	seedCatalogPrice(t, store, model)
	// One row inside the month, one exactly at next month's start, one
	// later in next month.
	seedRequests(t, store, orgID, model, []time.Time{now, nextMonth, nextMonth.Add(24 * time.Hour)}, token)

	cents, err := store.OrgMonthSpendCents(ctx, orgID)
	require.NoError(t, err)
	assert.Equal(t, int64(100), cents, "USD month spend must exclude the next month's rows")

	grams, _, unmodeled, _, usageRows, err := store.carbonWindowAggregates(ctx, orgID, monthStart, nextMonth)
	require.NoError(t, err)
	assert.Equal(t, int64(1), usageRows, "carbon month must exclude the next month's rows")
	assert.Equal(t, int64(1), unmodeled, "the one in-month row has no factor")
	assert.Zero(t, grams)

	status, err := store.GetBudgetCapsStatus(ctx, orgID, nil)
	require.NoError(t, err)
	assert.Equal(t, monthStart.Format(time.RFC3339), status.Window.From)
	assert.Equal(t, nextMonth.Format(time.RFC3339), status.Window.To)
	usd := status.Caps[0].Used
	require.NotNil(t, usd.Amount)
	assert.InDelta(t, 1.0, *usd.Amount, 1e-9, "the USD cap must report only the in-month row")

	// The spend rollup over the advertised month sees the same single row in
	// its request and carbon accounting.
	rollup, err := store.GetUnitSpendRollup(ctx, orgID, monthStart, nextMonth)
	require.NoError(t, err)
	assert.Equal(t, int64(1), rollup.Requests)
	assert.Equal(t, int64(1), rollup.UnmodeledCarbonRows)
}

// TestSpendWindow_DatabaseTimeGrid_Integration: ends that are not storable
// on the microsecond grid keep their mathematical meaning — rows strictly
// before such an end still count, a row exactly on a storable end does not.
func TestSpendWindow_DatabaseTimeGrid_Integration(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	orgID := qaOrg(t, store, ctx)
	token := fmt.Sprintf("swg%x", time.Now().UnixNano())
	model := token + "-m"
	base := time.Date(2020, 5, 20, 0, 0, 0, 0, time.UTC)
	// Rows on the three grid steps base, base+1µs and base+2µs.
	seedCatalogPrice(t, store, model)
	seedRequests(t, store, orgID, model, []time.Time{base, base.Add(time.Microsecond), base.Add(2 * time.Microsecond)}, token)
	from := base.Add(-time.Hour)

	cases := []struct {
		name     string
		from, to time.Time
		rows     int
	}{
		{"storable end excludes the row on it", from, base, 0},
		{"storable end one step up includes one row", from, base.Add(time.Microsecond), 1},
		{"half a microsecond above the grid includes the row below it", from, base.Add(500 * time.Nanosecond), 1},
		{"one and a half microseconds includes two rows", from, base.Add(1500 * time.Nanosecond), 2},
		{"storable end two steps up includes two rows", from, base.Add(2 * time.Microsecond), 2},
		{"two and a half microseconds includes three rows", from, base.Add(2500 * time.Nanosecond), 3},
		{"storable start includes the row on it", base, base.Add(3 * time.Microsecond), 3},
		{"half a microsecond above the grid start excludes the row below it", base.Add(500 * time.Nanosecond), base.Add(3 * time.Microsecond), 2},
	}
	for _, c := range cases {
		rollup, err := store.GetUnitSpendRollup(ctx, orgID, c.from, c.to)
		require.NoError(t, err, c.name)
		assert.Equal(t, int64(c.rows), rollup.Requests, c.name)
		report, err := store.GetCostAnalytics(ctx, orgID, c.from, c.to, "")
		require.NoError(t, err, c.name)
		assert.Equal(t, c.rows, report.RequestCount, "%s: cost report", c.name)
	}
}
