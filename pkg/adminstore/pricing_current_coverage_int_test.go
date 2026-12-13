package adminstore

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPricingCurrentCoveragePostgres(t *testing.T) {
	for _, tc := range []struct {
		name, provider, status string
		retired, registry      bool
	}{
		{"default active", "openai-compat", CoverageComplete, false, false},
		{"default retired", "openai-compat", CoverageUnknown, true, false},
		{"registry active", "anthropic", CoverageComplete, false, true},
		{"registry retired", "anthropic", CoverageUnknown, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := openAdminTestPool(t)
			ctx := context.Background()
			store := New(pool, slog.Default(), nil)
			f := newSpendIsolationFixture(t, pool)
			org := f.org(t, store, ctx)
			model := "coverage-current-" + uuid.NewString()
			if tc.registry {
				var id int64
				err := pool.QueryRow(ctx, `INSERT INTO models_registry (model_name, display_name, provider) VALUES ($1, $1, $2) RETURNING id`, model, tc.provider).Scan(&id)
				require.NoError(t, err)
				f.cleanupCatalog(t, `DELETE FROM models_registry WHERE id = $1`, id)
				var otherID int64
				err = pool.QueryRow(ctx, `INSERT INTO models_pricing (provider, model, input_per_m, output_per_m) VALUES ('openai', $1, 1, 2) RETURNING id`, model).Scan(&otherID)
				require.NoError(t, err)
				f.cleanupCatalog(t, `DELETE FROM models_pricing WHERE id = $1`, otherID)
			}
			var priceID int64
			var end *time.Time
			if tc.retired {
				past := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
				end = &past
			}
			err := pool.QueryRow(ctx, `INSERT INTO models_pricing (provider, model, input_per_m, output_per_m, effective_from, effective_to) VALUES ($1, $2, 1, 2, '2000-01-01T00:00:00Z', $3) RETURNING id`, tc.provider, model, end).Scan(&priceID)
			require.NoError(t, err)
			f.cleanupCatalog(t, `DELETE FROM models_pricing WHERE id = $1`, priceID)
			start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
			f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, 1, 1, $3)`, org, model, start)
			report, err := store.GetCostAnalytics(ctx, org, start, start.Add(time.Hour), "")
			require.NoError(t, err)
			require.Equal(t, 1, report.RequestCount)
			require.Equal(t, tc.status, report.Pricing.CoverageStatus)
			require.Empty(t, report.Pricing.CoverageError)
			require.NotNil(t, report.Pricing.UnpricedShare)
			if tc.retired {
				require.InDelta(t, 1, *report.Pricing.UnpricedShare, 0)
				require.Equal(t, []string{model}, report.Pricing.UnpricedModels)
			} else {
				require.InDelta(t, 0, *report.Pricing.UnpricedShare, 0)
				require.Empty(t, report.Pricing.UnpricedModels)
			}
		})
	}
}
