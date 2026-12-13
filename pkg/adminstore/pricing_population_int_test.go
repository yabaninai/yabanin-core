package adminstore

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestPricingPopulationChangedPostgres(t *testing.T) {
	pool := openAdminTestPool(t)
	ctx := context.Background()
	store := New(pool, slog.Default(), nil)
	orgIDs := make([]string, 0, 2)
	var logIDs []int64
	t.Cleanup(func() {
		cleanupPricingPopulation(t, pool, orgIDs, logIDs)
	})
	createOrg := func(label string) string {
		t.Helper()
		slug := fmt.Sprintf("pricing-population-%s-%d", label, time.Now().UnixNano())
		org, err := store.CreateOrganization(ctx, "Pricing population "+label, slug)
		require.NoError(t, err)
		orgIDs = append(orgIDs, org.ID)
		return org.ID
	}
	org := createOrg("primary")
	other := createOrg("other")
	models := []string{"pricing-population-a-" + org, "pricing-population-b-" + org}
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	where := "org_id = $1 AND created_at >= $2 AND created_at < $3 AND COALESCE(ab_group, '') <> 'shadow'"
	args := []interface{}{org, start, start.Add(time.Hour)}
	seed := func(orgID, model, group string, at time.Time) {
		t.Helper()
		var id int64
		err := pool.QueryRow(ctx, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, ab_group, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, 1, 1, $3, $4) RETURNING id`, orgID, model, group, at).Scan(&id)
		require.NoError(t, err)
		logIDs = append(logIDs, id)
	}
	seed(org, models[0], "", start)
	var prior int
	require.NoError(t, pool.QueryRow(ctx, "SELECT COUNT(*) FROM request_logs WHERE "+where, args...).Scan(&prior))
	require.Equal(t, 1, prior)
	seed(org, models[1], "", start.Add(time.Minute))
	seed(org, models[0], "shadow", start)
	seed(other, models[0], "", start)
	seed(org, models[0], "", start.Add(time.Hour))

	changed := buildPricingMetadata(store.db, ctx, where, prior, args...)
	require.Equal(t, CoverageUnknown, changed.CoverageStatus)
	require.Equal(t, "coverage population changed", changed.CoverageError)
	require.Nil(t, changed.UnpricedShare)

	matched := buildPricingMetadata(store.db, ctx, where, 2, args...)
	require.Equal(t, CoverageUnknown, matched.CoverageStatus)
	require.Empty(t, matched.CoverageError)
	require.NotNil(t, matched.UnpricedShare)
	require.InDelta(t, 1, *matched.UnpricedShare, 0)
	require.ElementsMatch(t, models, matched.UnpricedModels)
}

func cleanupPricingPopulation(t *testing.T, pool *pgxpool.Pool, orgIDs []string, logIDs []int64) {
	t.Helper()
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if len(logIDs) > 0 {
		result, err := pool.Exec(cleanupCtx, "DELETE FROM request_logs WHERE id = ANY($1)", logIDs)
		if err != nil {
			t.Errorf("clean up pricing population request logs %v: %v", logIDs, err)
		} else if result.RowsAffected() != int64(len(logIDs)) {
			t.Errorf("clean up pricing population request logs %v: deleted %d rows, want %d", logIDs, result.RowsAffected(), len(logIDs))
		}
	}
	for _, orgID := range orgIDs {
		result, err := pool.Exec(cleanupCtx, "DELETE FROM org_credits WHERE org_id = $1", orgID)
		if err != nil {
			t.Errorf("clean up pricing population wallet for org %s: %v", orgID, err)
		} else if result.RowsAffected() != 1 {
			t.Errorf("clean up pricing population wallet for org %s: deleted %d rows, want 1", orgID, result.RowsAffected())
		}
	}
	for _, orgID := range orgIDs {
		result, err := pool.Exec(cleanupCtx, "DELETE FROM organizations WHERE id = $1", orgID)
		if err != nil {
			t.Errorf("clean up pricing population org %s: %v", orgID, err)
		} else if result.RowsAffected() != 1 {
			t.Errorf("clean up pricing population org %s: deleted %d rows, want 1", orgID, result.RowsAffected())
		}
	}
}
