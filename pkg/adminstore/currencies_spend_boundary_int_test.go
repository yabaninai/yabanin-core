package adminstore

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestUnitSpendAdjacentRawWindowsPostgres(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	f := newSpendIsolationFixture(t, pool)
	org := f.org(t, store, ctx)
	other := f.org(t, store, ctx)
	model := "window-boundary-" + org
	pricing := registerSpendBoundaryPricingCleanup(t, pool, model)
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	mid, end := start.Add(time.Hour), start.Add(2*time.Hour)
	insertSpendBoundaryPricing(t, ctx, pool, f, model, pricing)
	unpriced := insertSpendBoundaryEvents(t, f, ctx, org, other, model, start, mid, end)
	assertSpendBoundaryRawWindows(t, store, ctx, org, start, mid, end)
	assertSpendBoundaryPublicCosts(t, store, ctx, org, start, end, unpriced)
	pricing.insertSibling(t, ctx, pool)
}

type spendBoundaryPricingRows struct {
	model     string
	pricingID int64
	siblingID int64
}

func registerSpendBoundaryPricingCleanup(t *testing.T, pool *pgxpool.Pool, model string) *spendBoundaryPricingRows {
	t.Helper()
	rows := &spendBoundaryPricingRows{model: model}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cleanupSpendBoundaryPricing(t, pool, cleanupCtx, rows)
	})
	return rows
}

func cleanupSpendBoundaryPricing(t *testing.T, pool *pgxpool.Pool, ctx context.Context, rows *spendBoundaryPricingRows) {
	t.Helper()
	if rows.pricingID != 0 {
		deleteSpendBoundaryPricingRow(t, pool, ctx, rows.pricingID, "pricing")
	}
	if rows.siblingID != 0 {
		assertSpendBoundarySiblingSurvived(t, pool, ctx, rows)
		deleteSpendBoundaryPricingRow(t, pool, ctx, rows.siblingID, "other pricing version")
	}
}

func deleteSpendBoundaryPricingRow(t *testing.T, pool *pgxpool.Pool, ctx context.Context, id int64, label string) {
	t.Helper()
	result, err := pool.Exec(ctx, "DELETE FROM models_pricing WHERE id = $1", id)
	if err != nil {
		t.Errorf("clean up %s row %d: %v", label, id, err)
	} else if result.RowsAffected() != 1 {
		t.Errorf("clean up %s row %d: deleted %d, want 1", label, id, result.RowsAffected())
	}
}

func assertSpendBoundarySiblingSurvived(t *testing.T, pool *pgxpool.Pool, ctx context.Context, rows *spendBoundaryPricingRows) {
	t.Helper()
	var survivors int
	err := pool.QueryRow(ctx, "SELECT count(*) FROM models_pricing WHERE id = $1 AND provider = 'openai-compat' AND model = $2", rows.siblingID, rows.model).Scan(&survivors)
	if err != nil {
		t.Errorf("check other pricing version %d survived: %v", rows.siblingID, err)
	} else if survivors != 1 {
		t.Errorf("other pricing version %d survived cleanup: found %d rows, want 1", rows.siblingID, survivors)
	}
}

func insertSpendBoundaryPricing(t *testing.T, ctx context.Context, pool *pgxpool.Pool, f *spendIsolationFixture, model string, rows *spendBoundaryPricingRows) {
	t.Helper()
	factorID := uuid.NewString()
	_, err := pool.Exec(ctx, `INSERT INTO carbon_factors (id, model_name, provider, gco2e_per_1m, verified) VALUES ($2::uuid, $1, 'fixture', 4, true)`, model, factorID)
	require.NoError(t, err)
	f.cleanupCatalog(t, `DELETE FROM carbon_factors WHERE id = $1::uuid`, factorID)
	err = pool.QueryRow(ctx, `INSERT INTO models_pricing (provider, model, input_per_m, output_per_m) VALUES ('openai-compat', $1, 1, 1) RETURNING id`, model).Scan(&rows.pricingID)
	require.NoError(t, err)
}

func insertSpendBoundaryEvents(t *testing.T, f *spendIsolationFixture, ctx context.Context, org, other, model string, start, mid, end time.Time) string {
	t.Helper()
	for _, row := range []struct {
		org, group string
		at         time.Time
		tokens     int
		cost       float64
	}{
		{org, "", start.Add(-time.Microsecond), 9000000, 90},
		{org, "", start, 1000000, 1},
		{org, "", mid, 2000000, 2},
		{org, "", end, 4000000, 4},
		{org, "shadow", mid, 9000000, 90},
		{other, "", mid, 9000000, 90},
	} {
		f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, ab_group, cost_in_usd, counterfactual_cost_usd, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, $3, 0, 'provider', $4, $5::double precision, $6::double precision, $7::timestamptz)`, row.org, model, row.tokens, row.group, row.cost, row.cost*2, row.at)
	}
	f.insert(t, ctx, &f.ledger, `INSERT INTO credit_transactions (org_id, amount_cents, balance_after, type, created_at) VALUES ($1, -99, 1000, 'usage', $2), ($1, -10, 1000, 'usage', $3), ($1, -20, 1000, 'usage', $4), ($1, -40, 1000, 'usage', $5), ($6, -99, 1000, 'usage', $4)`, org, start.Add(-time.Microsecond), start, mid, end, other)
	unpriced := "unpriced-window-" + org
	f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, cost_in_usd, counterfactual_cost_usd, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, 0, 0, 'provider', 0, 0, $3)`, org, unpriced, end)
	return unpriced
}

func assertSpendBoundaryRawWindows(t *testing.T, store *Store, ctx context.Context, org string, start, mid, end time.Time) {
	t.Helper()
	// Hand-counted raw rows: left=(1, $1, $2, 10 credits, 1M tokens, 4g), right=(1, $2, $4, 20, 2M, 8g).
	assertSpendBoundaryWindow(t, store, ctx, org, start, mid, 1, []float64{1, 2, 10, 1000000, 4})
	assertSpendBoundaryWindow(t, store, ctx, org, mid, end, 1, []float64{2, 4, 20, 2000000, 8})
	assertSpendBoundaryWindow(t, store, ctx, org, start, end, 2, []float64{3, 6, 30, 3000000, 12})
	assertSpendBoundaryWindow(t, store, ctx, org, mid, mid, 0, []float64{0, 0, 0, 0, 0})
	rollup, err := store.GetUnitSpendRollup(ctx, org, start.Add(100*time.Nanosecond), mid.Add(100*time.Nanosecond))
	require.NoError(t, err)
	require.Equal(t, SpendWindow{From: "2026-06-01T00:00:00.000001Z", To: "2026-06-01T01:00:00.000001Z"}, rollup.Window)
	require.EqualValues(t, 1, rollup.Requests)
	for i, amount := range []float64{2, 4, 20, 2000000, 8} {
		requireAmount(t, rollup.Lines[i].Measure, amount)
	}
	require.Equal(t, CoverageComplete, rollup.Pricing.CoverageStatus)
}

func assertSpendBoundaryPublicCosts(t *testing.T, store *Store, ctx context.Context, org string, start, end time.Time, unpriced string) {
	t.Helper()
	// Extend the exclusive end by one stored tick to admit the boundary rows.
	public, err := store.GetCostAnalytics(ctx, org, start, end.Add(time.Microsecond), "")
	require.NoError(t, err)
	require.Equal(t, 4, public.RequestCount)
	require.InDelta(t, 7, public.TotalCostUSD, 0.000001)
	require.InDelta(t, 14, public.CounterfactualCost, 0.000001)
	require.Equal(t, CoveragePartial, public.Pricing.CoverageStatus)
	require.NotNil(t, public.Pricing.UnpricedShare)
	require.InDelta(t, 0.25, *public.Pricing.UnpricedShare, 0.000001)
	require.Contains(t, public.Pricing.UnpricedModels, unpriced)
}

func (rows *spendBoundaryPricingRows) insertSibling(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	// Add a dated sibling only after price-selection assertions; teardown must preserve it.
	err := pool.QueryRow(ctx, `INSERT INTO models_pricing (provider, model, input_per_m, output_per_m, effective_from, effective_to) VALUES ('openai-compat', $1, 999, 999, '2000-01-01T00:00:00Z', '2001-01-01T00:00:00Z') RETURNING id`, rows.model).Scan(&rows.siblingID)
	require.NoError(t, err)
}

func assertSpendBoundaryWindow(t *testing.T, store *Store, ctx context.Context, org string, from, to time.Time, requests int64, amounts []float64) {
	t.Helper()
	rollup, err := store.GetUnitSpendRollup(ctx, org, from, to)
	require.NoError(t, err)
	require.Equal(t, requests, rollup.Requests)
	if requests > 0 {
		require.Equal(t, CoverageComplete, rollup.Pricing.CoverageStatus)
	}
	require.Len(t, rollup.Lines, 5)
	for i, amount := range amounts {
		requireAmount(t, rollup.Lines[i].Measure, amount)
	}
	cap, err := store.carbonBudgetCap(ctx, org, from, to, f64ptr(100))
	require.NoError(t, err)
	requireAmount(t, cap.Used, amounts[4])
}
