package adminstore

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestUnitSpendStoredFidelityPostgres(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	f := newSpendIsolationFixture(t, pool)
	org, other := f.org(t, store, ctx), f.org(t, store, ctx)
	model := "spend-fidelity-" + org
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	var priceID int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO models_pricing (provider, model, input_per_m, output_per_m) VALUES ('openai-compat', $1, 1, 1) RETURNING id`, model).Scan(&priceID))
	f.cleanupCatalog(t, `DELETE FROM models_pricing WHERE id = $1`, priceID)
	factorID := uuid.NewString()
	_, err := pool.Exec(ctx, `INSERT INTO carbon_factors (id, model_name, provider, gco2e_per_1m, verified) VALUES ($1::uuid, $2, 'fixture', 'NaN', true)`, factorID, model)
	require.NoError(t, err)
	f.cleanupCatalog(t, `DELETE FROM carbon_factors WHERE id = $1::uuid`, factorID)
	for _, row := range []struct {
		org, group, usage, cost string
		at                      time.Time
	}{
		{org, "", "estimated", "unknown_price", start},
		{org, "shadow", "provider", "priced", start},
		{other, "", "provider", "priced", start},
		{org, "", "provider", "priced", end},
	} {
		f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, cost_status, ab_group, cost_in_usd, counterfactual_cost_usd, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, 0, 0, $3, $4, $5, 0, 0, $6)`, row.org, model, row.usage, row.cost, row.group, row.at)
	}
	r, err := store.GetUnitSpendRollup(ctx, org, start, end)
	require.NoError(t, err)
	require.EqualValues(t, 1, r.Requests)
	require.Equal(t, CoverageComplete, r.Pricing.CoverageStatus)
	require.Equal(t, FidelityUnknown, r.Lines[0].Fidelity)
	require.Nil(t, r.Lines[0].Amount)
	require.Equal(t, FidelityUnknown, r.Lines[1].Fidelity)
	require.Nil(t, r.Lines[1].Amount)
	require.Equal(t, FidelityEstimated, r.Lines[3].Fidelity)
	requireAmount(t, r.Lines[3].Measure, 0)
	require.Equal(t, FidelityUnknown, r.Lines[4].Fidelity)
	_, err = json.Marshal(r)
	require.NoError(t, err)
	cap, err := store.carbonBudgetCap(ctx, org, start, end, f64ptr(10))
	require.NoError(t, err)
	require.Equal(t, CapStatusUnknown, cap.Status)
	require.Nil(t, cap.Used.Amount)

	// A later catalog gap cannot erase a genuinely recorded price.
	_, err = pool.Exec(ctx, `UPDATE models_pricing SET model = $2 WHERE id = $1`, priceID, model+"-retired")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE request_logs SET cost_status = 'priced', cost_in_usd = 3 WHERE id = $1`, f.logs[0])
	require.NoError(t, err)
	r, err = store.GetUnitSpendRollup(ctx, org, start, end)
	require.NoError(t, err)
	require.Equal(t, CoverageUnknown, r.Pricing.CoverageStatus)
	require.Equal(t, FidelityExact, r.Lines[0].Fidelity)
	requireAmount(t, r.Lines[0].Measure, 3)

	f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, cost_status, cost_in_usd, counterfactual_cost_usd, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, 0, 0, 'none', 'no_usage', 99, 0, $3)`, org, model, start)
	r, err = store.GetUnitSpendRollup(ctx, org, start, end)
	require.NoError(t, err)
	require.Equal(t, FidelityEstimated, r.Lines[0].Fidelity)
	requireAmount(t, r.Lines[0].Measure, 3)
	require.Equal(t, FidelityEstimated, r.Lines[3].Fidelity)
	requireAmount(t, r.Lines[3].Measure, 0)
}

func TestUnitSpendCounterfactualUnknownActualPostgres(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	f := newSpendIsolationFixture(t, pool)
	org := f.org(t, store, ctx)
	model := "spend-counterfactual-" + org
	var priceID int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO models_pricing (provider, model, input_per_m, output_per_m) VALUES ('openai-compat', $1, 1, 1) RETURNING id`, model).Scan(&priceID))
	f.cleanupCatalog(t, `DELETE FROM models_pricing WHERE id = $1`, priceID)
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i, rows := range [][]struct{ status, actual, baseline string }{
		{{"unknown_price", "0", "0"}},
		{{"priced", "0", "0"}},
		{{"unknown_price", "0", "2"}},
		{{"unknown_price", "0", "0"}, {"no_usage", "0", "0"}, {"priced", "1", "4"}, {"unknown_price", "0", "2"}},
	} {
		at := start.Add(time.Duration(i) * time.Hour)
		for _, row := range rows {
			f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, cost_status, cost_in_usd, counterfactual_cost_usd, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, 1, 1, 'provider', $3, $4::numeric, $5::numeric, $6)`, org, model, row.status, row.actual, row.baseline, at)
		}
		r, err := store.GetUnitSpendRollup(ctx, org, at, at.Add(time.Hour))
		require.NoError(t, err)
		require.Equal(t, CoverageComplete, r.Pricing.CoverageStatus)
		if i == 0 {
			require.Equal(t, FidelityUnknown, r.Lines[1].Fidelity)
			require.Nil(t, r.Lines[1].Amount)
			continue
		}
		require.Equal(t, FidelitySimulated, r.Lines[1].Fidelity)
		requireAmount(t, r.Lines[1].Measure, []float64{0, 0, 2, 6}[i])
		if i == 3 {
			require.Contains(t, r.Lines[1].Note, "2 rows")
		}
	}
}

func TestUnitSpendCounterfactualMissingUsagePostgres(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	f := newSpendIsolationFixture(t, pool)
	org := f.org(t, store, ctx)
	model := "spend-missing-usage-" + org
	var priceID int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO models_pricing (provider, model, input_per_m, output_per_m) VALUES ('openai-compat', $1, 1, 1) RETURNING id`, model).Scan(&priceID))
	f.cleanupCatalog(t, `DELETE FROM models_pricing WHERE id = $1`, priceID)
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i, row := range []struct {
		status, usage, baseline string
		unknown                 bool
		want                    float64
	}{
		{"cache_hit", "none", "0", true, 0},
		{"priced", "none", "0", true, 0},
		{"cache_hit", "none", "2", false, 2},
		{"priced", "provider", "0", false, 0},
	} {
		at := start.Add(time.Duration(i) * time.Hour)
		f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, cost_status, cost_in_usd, counterfactual_cost_usd, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, 0, 0, $3, $4, 0, $5::numeric, $6)`, org, model, row.usage, row.status, row.baseline, at)
		r, err := store.GetUnitSpendRollup(ctx, org, at, at.Add(time.Hour))
		require.NoError(t, err)
		require.Equal(t, CoverageComplete, r.Pricing.CoverageStatus)
		require.Equal(t, FidelityExact, r.Lines[0].Fidelity)
		requireAmount(t, r.Lines[0].Measure, 0)
		if row.unknown {
			require.Equal(t, FidelityUnknown, r.Lines[1].Fidelity)
			require.Nil(t, r.Lines[1].Amount)
			continue
		}
		require.Equal(t, FidelitySimulated, r.Lines[1].Fidelity)
		requireAmount(t, r.Lines[1].Measure, row.want)
	}
}

func TestUnitSpendInvalidUSDPostgres(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	f := newSpendIsolationFixture(t, pool)
	org := f.org(t, store, ctx)
	model := "spend-invalid-usd-" + org
	var priceID int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO models_pricing (provider, model, input_per_m, output_per_m) VALUES ('openai-compat', $1, 1, 1) RETURNING id`, model).Scan(&priceID))
	f.cleanupCatalog(t, `DELETE FROM models_pricing WHERE id = $1`, priceID)
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for i, status := range []string{"priced", "legacy", "cache_hit"} {
		at := start.Add(time.Duration(i) * time.Hour)
		f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, cost_status, cost_in_usd, counterfactual_cost_usd, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, 0, 0, 'provider', $3, NULL, NULL, $4)`, org, model, status, at)
		r, err := store.GetUnitSpendRollup(ctx, org, at, at.Add(time.Hour))
		require.NoError(t, err)
		require.Nil(t, r.Lines[0].Amount, status)
		require.Nil(t, r.Lines[1].Amount, status)
	}
	at := start.Add(3 * time.Hour)
	f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, cost_status, cost_in_usd, counterfactual_cost_usd, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, 0, 0, 'provider', 'priced', 'NaN'::numeric, 4, $3), ($1::uuid, 'sg', $2, $2, 200, 1, 0, 0, 'provider', 'priced', 3, 'NaN'::numeric, $3)`, org, model, at)
	r, err := store.GetUnitSpendRollup(ctx, org, at, at.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, FidelityEstimated, r.Lines[0].Fidelity)
	require.Equal(t, "internal:request_logs", r.Lines[0].Provenance)
	requireAmount(t, r.Lines[0].Measure, 3)
	require.Equal(t, FidelitySimulated, r.Lines[1].Fidelity)
	require.Contains(t, r.Lines[1].Note, "1 rows")
	requireAmount(t, r.Lines[1].Measure, 4)
	_, err = json.Marshal(r)
	require.NoError(t, err)
}
