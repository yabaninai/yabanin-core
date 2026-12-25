package adminstore

import (
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSpendEfficiencyStoredPopulationPostgres(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := t.Context()
	f := newSpendIsolationFixture(t, pool)
	org, other := f.org(t, store, ctx), f.org(t, store, ctx)
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	f.insert(t, ctx, &f.logs, `INSERT INTO request_logs
		(org_id, home_region, model_requested, model_used, duration_ms, task_id, endpoint,
		 ab_group, cost_in_usd, usage_source, cost_status, status_code, error, tokens_in, tokens_out, retry_count, created_at)
		SELECT $1::uuid, 'sg', 'spend-fixture', 'spend-fixture', 1, 'tagged', 'completions', cases.*
		FROM (VALUES
			('', 0.25, 'provider', 'priced', 200, NULL, 300, 200, NULL, $2::timestamptz),
			('', 0.25, 'provider', 'priced', 502, 'upstream failed', 150, 100, 2, $2),
			('', 0.25, 'estimated', 'priced', 200, 'stream interrupted', 450, 300, 0, $2),
			('shadow', 99, 'provider', 'priced', 500, 'excluded', 4000, 4000, 4, $2),
			('', 3, 'provider', 'priced', 200, NULL, 400, 600, 0, $3::timestamptz)
		) AS cases`, org, start, end)
	f.insert(t, ctx, &f.logs, `INSERT INTO request_logs
		(org_id, home_region, model_requested, model_used, duration_ms, status_code, tokens_in, tokens_out, cost_in_usd, retry_count, created_at)
		VALUES ($1::uuid, 'sg', 'spend-fixture', 'spend-fixture', 1, 503, 5000, 5000, 99, 5, $2)`, other, start)

	r := storedSpendEfficiency(t, store, org, start, end)
	require.EqualValues(t, 3, r.Requests)
	require.Equal(t, FidelityExact, r.Lines[0].Fidelity)
	e := r.Efficiency
	require.EqualValues(t, 3, e.NumeratorCoveredRequestRows)
	require.EqualValues(t, 2, e.FailedRequestRows)
	require.EqualValues(t, 1, e.RetriedRequestRows)
	require.InDelta(t, 0.25, *e.PerRequest.Amount, 1e-9)
	require.Equal(t, FidelityEstimated, e.PerRequest.Fidelity)
	require.InDelta(t, 0.5, *e.PerThousandTokens.Amount, 1e-9)
	require.Equal(t, FidelityEstimated, e.PerThousandTokens.Fidelity)
	require.EqualValues(t, 1500, *e.PerThousandTokens.DenominatorCount)
	require.Nil(t, e.PerSuccessfulTask.DenominatorCount)
	require.Nil(t, e.PerSuccessfulTask.Amount)
}

func TestSpendEfficiencyIncompletePopulationPostgres(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	f := newSpendIsolationFixture(t, pool)
	org := f.org(t, store, t.Context())
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	f.insert(t, t.Context(), &f.logs, `INSERT INTO request_logs
		(org_id, home_region, model_requested, model_used, duration_ms, status_code,
		 cost_in_usd, usage_source, cost_status, tokens_in, tokens_out, created_at)
		SELECT $1::uuid, 'sg', 'spend-fixture', 'spend-fixture', 1, 200, cases.*
		FROM (VALUES
			(0.25, 'provider', 'priced', 500, 500, $2::timestamptz),
			(0.25, 'provider', 'priced', -100, 200, $2),
			(0.50, 'none', 'priced', 0, 0, $2 + interval '1 minute'),
			(0.00, 'provider', 'unknown_price', 400, 600, $2 + interval '2 minutes'),
			(0.00, 'estimated', 'cache_hit', 600, 400, $2 + interval '3 minutes'),
			(0.50, 'provider', 'priced', 2147483647, 2147483647, $2 + interval '4 minutes')
		) AS cases`, org, start)

	t.Run("negative input cannot hide behind positive output", func(t *testing.T) {
		r := storedSpendEfficiency(t, store, org, start, start.Add(time.Minute))
		require.EqualValues(t, 2, r.Requests)
		require.Zero(t, r.UnknownUsageRows)
		requireAmount(t, r.Lines[3].Measure, 1100)
		e := r.Efficiency
		require.EqualValues(t, 2, e.NumeratorCoveredRequestRows)
		require.InDelta(t, 0.25, *e.PerRequest.Amount, 1e-9)
		assertUncoveredTokenRate(t, e.PerThousandTokens, 1)
	})
	t.Run("missing usage despite known cost", func(t *testing.T) {
		e := storedSpendEfficiency(t, store, org, start.Add(time.Minute), start.Add(2*time.Minute)).Efficiency
		require.InDelta(t, 0.50, *e.PerRequest.Amount, 1e-9)
		assertUncoveredTokenRate(t, e.PerThousandTokens, 0)
	})
	t.Run("missing cost despite known usage", func(t *testing.T) {
		e := storedSpendEfficiency(t, store, org, start.Add(2*time.Minute), start.Add(3*time.Minute)).Efficiency
		require.Zero(t, e.NumeratorCoveredRequestRows)
		require.EqualValues(t, 1, *e.PerRequest.DenominatorCount)
		require.Nil(t, e.PerRequest.Amount)
		require.EqualValues(t, 1000, *e.PerThousandTokens.DenominatorCount)
		require.Nil(t, e.PerThousandTokens.Amount)
	})
	t.Run("known cache hit cost with estimated usage", func(t *testing.T) {
		e := storedSpendEfficiency(t, store, org, start.Add(3*time.Minute), start.Add(4*time.Minute)).Efficiency
		require.Zero(t, *e.PerRequest.Amount)
		require.Equal(t, FidelityExact, e.PerRequest.Fidelity)
		require.Zero(t, *e.PerThousandTokens.Amount)
		require.Equal(t, FidelityEstimated, e.PerThousandTokens.Fidelity)
	})
	t.Run("input plus output exceeds int32", func(t *testing.T) {
		e := storedSpendEfficiency(t, store, org, start.Add(4*time.Minute), start.Add(5*time.Minute)).Efficiency
		require.EqualValues(t, 4294967294, *e.PerThousandTokens.DenominatorCount)
		require.Equal(t, FidelityExact, e.PerThousandTokens.Fidelity)
	})
}

func storedSpendEfficiency(t *testing.T, store *Store, org string, from, to time.Time) *UnitSpendRollup {
	t.Helper()
	r, err := store.GetUnitSpendRollup(t.Context(), org, from, to)
	require.NoError(t, err)
	return r
}

func assertUncoveredTokenRate(t *testing.T, rate SpendRate, covered int64) {
	t.Helper()
	require.Equal(t, covered, rate.DenominatorCoveredRequestRows)
	require.Nil(t, rate.DenominatorCount)
	require.Nil(t, rate.Amount)
	require.Equal(t, FidelityUnknown, rate.Fidelity)
}
