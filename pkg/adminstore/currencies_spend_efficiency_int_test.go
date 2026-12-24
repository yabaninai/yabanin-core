package adminstore

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSpendEfficiencyStoredPopulationPostgres(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	f := newSpendIsolationFixture(t, pool)
	org, other := f.org(t, store, ctx), f.org(t, store, ctx)
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	for _, row := range []struct {
		org, group, cost, usage  string
		status, in, out, retries int
		at                       time.Time
	}{
		{org, "", "0.25", "provider", 200, 300, 200, 0, start},
		{org, "", "0.50", "estimated", 502, 900, 100, 2, start.Add(time.Minute)},
		{org, "shadow", "99", "provider", 500, 4000, 4000, 4, start},
		{other, "", "99", "provider", 503, 5000, 5000, 5, start},
		{org, "", "3", "provider", 200, 400, 600, 0, end},
	} {
		f.insert(t, ctx, &f.logs, `INSERT INTO request_logs
			(org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out,
			 usage_source, cost_status, ab_group, cost_in_usd, retry_count, created_at, task_id)
			VALUES ($1::uuid, 'sg', 'spend-fixture', 'spend-fixture', $2, 1, $3, $4, $5, 'priced', $6, $7::numeric, $8, $9, 'tagged')`,
			row.org, row.status, row.in, row.out, row.usage, row.group, row.cost, row.retries, row.at)
	}
	r, err := store.GetUnitSpendRollup(ctx, org, start, end)
	require.NoError(t, err)
	require.EqualValues(t, 2, r.Requests)
	e := r.Efficiency
	require.EqualValues(t, 2, e.NumeratorCoveredRequestRows)
	require.EqualValues(t, 1, e.FailedRequestRows)
	require.EqualValues(t, 1, e.RetriedRequestRows)
	require.Equal(t, 0.375, *e.PerRequest.Amount)
	require.Equal(t, 0.5, *e.PerThousandTokens.Amount)
	require.EqualValues(t, 1500, *e.PerThousandTokens.DenominatorCount)
	require.Nil(t, e.PerSuccessfulTask.DenominatorCount)
	require.Nil(t, e.PerSuccessfulTask.Amount)
}
