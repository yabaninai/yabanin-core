package adminstore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type spendIsolationFixture struct {
	pool         *pgxpool.Pool
	orgs         []string
	logs, ledger []int64
	catalog      []spendCatalogCleanup
}

type spendCatalogCleanup struct {
	query string
	args  []any
}

func newSpendIsolationFixture(t *testing.T, pool *pgxpool.Pool) *spendIsolationFixture {
	t.Helper()
	f := &spendIsolationFixture{pool: pool}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		f.deleteIDs(t, ctx, "request_logs", f.logs)
		f.deleteIDs(t, ctx, "credit_transactions", f.ledger)
		for _, item := range f.catalog {
			result, err := pool.Exec(ctx, item.query, item.args...)
			if err != nil {
				t.Errorf("catalog cleanup: %v", err)
			} else if result.RowsAffected() != 1 {
				t.Errorf("catalog cleanup: deleted %d, want 1", result.RowsAffected())
			}
		}
		f.deleteOrganizations(t, ctx)
	})
	return f
}

func (f *spendIsolationFixture) deleteOrganizations(t *testing.T, ctx context.Context) {
	t.Helper()
	for _, org := range f.orgs {
		for _, query := range []string{"DELETE FROM org_credits WHERE org_id = $1", "DELETE FROM organizations WHERE id = $1"} {
			result, err := f.pool.Exec(ctx, query, org)
			if err != nil {
				t.Errorf("cleanup %s for %s: %v", query, org, err)
			} else if result.RowsAffected() != 1 {
				t.Errorf("cleanup %s for %s: deleted %d, want 1", query, org, result.RowsAffected())
			}
		}
	}
}

func (f *spendIsolationFixture) deleteIDs(t *testing.T, ctx context.Context, table string, ids []int64) {
	t.Helper()
	if len(ids) == 0 {
		return
	}
	result, err := f.pool.Exec(ctx, "DELETE FROM "+table+" WHERE id = ANY($1)", ids)
	if err != nil {
		t.Errorf("cleanup %s: %v", table, err)
	} else if result.RowsAffected() != int64(len(ids)) {
		t.Errorf("cleanup %s: deleted %d, want %d", table, result.RowsAffected(), len(ids))
	}
	var remaining int
	if err := f.pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE id = ANY($1)", ids).Scan(&remaining); err != nil {
		t.Errorf("observe cleanup %s: %v", table, err)
	} else if remaining != 0 {
		t.Errorf("observe cleanup %s: %d rows remain", table, remaining)
	}
}

func (f *spendIsolationFixture) org(t *testing.T, store *Store, ctx context.Context) string {
	t.Helper()
	slug := fmt.Sprintf("spend-isolation-%d", time.Now().UnixNano())
	org, err := store.CreateOrganization(ctx, slug, slug)
	require.NoError(t, err)
	f.orgs = append(f.orgs, org.ID)
	return org.ID
}

func (f *spendIsolationFixture) insert(t *testing.T, ctx context.Context, ids *[]int64, query string, args ...any) {
	t.Helper()
	tx, err := f.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := tx.Rollback(rollbackCtx); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
			t.Errorf("rollback fixture insert: %v", err)
		}
	}()
	rows, err := tx.Query(ctx, query+" RETURNING id", args...)
	require.NoError(t, err)
	var inserted []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			require.NoError(t, err)
		}
		inserted = append(inserted, id)
	}
	require.NoError(t, rows.Err())
	*ids = append(*ids, inserted...)
	require.NoError(t, tx.Commit(ctx))
}

func (f *spendIsolationFixture) cleanupCatalog(t *testing.T, query string, args ...any) {
	t.Helper()
	f.catalog = append(f.catalog, spendCatalogCleanup{query: query, args: args})
}

func TestCarbonEstimatedUsagePostgres(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		sources  []string
		tokens   []int
		grams    float64
		fidelity string
	}{
		{"estimated", []string{"estimated"}, []int{1000000}, 4, FidelityEstimated},
		{"estimated zero", []string{"estimated"}, []int{0}, 0, FidelityEstimated},
		{"mixed", []string{"provider", "estimated"}, []int{1000000, 500000}, 6, FidelityEstimated},
		{"provider", []string{"provider"}, []int{1000000}, 4, FidelityExact},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newSpendIsolationFixture(t, pool)
			org := f.org(t, store, ctx)
			model := "carbon-fidelity-" + org
			factorID := uuid.NewString()
			_, err := pool.Exec(ctx, `INSERT INTO carbon_factors (id, model_name, provider, gco2e_per_1m, verified) VALUES ($2::uuid, $1, 'fixture', 4, true)`, model, factorID)
			require.NoError(t, err)
			f.cleanupCatalog(t, `DELETE FROM carbon_factors WHERE id = $1::uuid`, factorID)
			for i, source := range tc.sources {
				f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, $3, 0, $4, $5)`, org, model, tc.tokens[i], source, from.Add(time.Hour))
			}
			a, err := store.carbonWindowAggregates(ctx, org, from, from.Add(2*time.Hour))
			require.NoError(t, err)
			line := carbonSpendLine(a)
			requireAmount(t, line.Measure, tc.grams)
			require.Equal(t, tc.fidelity, line.Fidelity)
			if tc.name == "estimated" {
				cap, err := store.carbonBudgetCap(ctx, org, from, from.Add(2*time.Hour), f64ptr(5))
				require.NoError(t, err)
				requireAmount(t, cap.Used, tc.grams)
				require.Equal(t, CapStatusNear, cap.Status, "complete coverage remains comparable when usage is estimated")
			}
		})
	}
}

func TestCarbonEstimatedUsagePostgresScopesAggregates(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	f := newSpendIsolationFixture(t, pool)
	org := f.org(t, store, ctx)
	model := "carbon-scope-" + org
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	factorID := uuid.NewString()
	_, err := pool.Exec(ctx, `INSERT INTO carbon_factors (id, model_name, provider, gco2e_per_1m, verified) VALUES ($2::uuid, $1, 'fixture', 4, true)`, model, factorID)
	require.NoError(t, err)
	f.cleanupCatalog(t, `DELETE FROM carbon_factors WHERE id = $1::uuid`, factorID)

	for _, row := range []struct {
		tokens  int
		source  string
		group   string
		created time.Time
	}{
		{1_000_000, "estimated", "", from.Add(time.Hour)},
		{1_000_000, "none", "", from.Add(time.Hour)},
		{1_000_000, "estimated", "shadow", from.Add(time.Hour)},
		{1_000_000, "estimated", "", from.Add(3 * time.Hour)},
	} {
		f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, ab_group, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, $3, 0, $4, $5, $6)`, org, model, row.tokens, row.source, row.group, row.created)
	}

	a, err := store.carbonWindowAggregates(ctx, org, from, from.Add(2*time.Hour))
	require.NoError(t, err)
	line := carbonSpendLine(a)
	requireAmount(t, line.Measure, 4)
	require.Equal(t, FidelityEstimated, line.Fidelity)
	require.Equal(t, int64(1), a.estimatedInputRows, "only the eligible estimated row contributes to the estimate count")
	require.Equal(t, int64(1), a.usageRows, "unknown usage, shadow traffic, and out-of-window rows are excluded")
	require.Equal(t, int64(1), a.missingUsageRows)
}

func TestCarbonMissingUsagePostgres(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	f := newSpendIsolationFixture(t, pool)
	org := f.org(t, store, ctx)
	model := "carbon-missing-usage-" + org
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(2 * time.Hour)
	factorID := uuid.NewString()
	_, err := pool.Exec(ctx, `INSERT INTO carbon_factors (id, model_name, provider, gco2e_per_1m, verified) VALUES ($2::uuid, $1, 'fixture', 4, false)`, model, factorID)
	require.NoError(t, err)
	f.cleanupCatalog(t, `DELETE FROM carbon_factors WHERE id = $1::uuid`, factorID)
	assertCarbonMissingWindow(t, store, ctx, org, from, to, false)
	for _, row := range []struct {
		status int
		cost   string
	}{{200, "no_usage"}, {403, "no_usage"}, {200, "cache_hit"}} {
		f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, cost_status, created_at) VALUES ($1::uuid, 'sg', $2, $2, $3, 1, 1000000, 0, 'none', $4, $5)`, org, model, row.status, row.cost, from.Add(time.Hour))
	}
	assertCarbonMissingWindow(t, store, ctx, org, from, to, true)
	f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, 1000000, 0, 'estimated', $3), ($1::uuid, 'sg', $4, $4, 200, 1, 1000000, 0, 'provider', $3)`, org, model, from.Add(time.Hour), model+"-unmodeled")
	a, err := store.carbonWindowAggregates(ctx, org, from, to)
	require.NoError(t, err)
	require.Equal(t, int64(3), a.missingUsageRows)
	require.Equal(t, int64(2), a.usageRows)
	require.Equal(t, int64(1), a.unmodeledRows)
	require.Equal(t, int64(1), a.unverifiedRows)
	require.Equal(t, int64(1), a.estimatedInputRows)
	rollup, err := store.GetUnitSpendRollup(ctx, org, from, to)
	require.NoError(t, err)
	line := rollup.Lines[4]
	requireAmount(t, line.Measure, 4)
	require.Equal(t, FidelityEstimated, line.Fidelity)
	require.Contains(t, line.Note, "3 rows without usage")
	for _, limit := range []*float64{nil, f64ptr(10)} {
		cap, err := store.carbonBudgetCap(ctx, org, from, to, limit)
		require.NoError(t, err)
		requireAmount(t, cap.Used, 4)
		require.Equal(t, FidelityEstimated, cap.Used.Fidelity)
		require.Contains(t, cap.Note, "3 rows without usage")
		if limit == nil {
			require.Equal(t, CapStatusUnknown, cap.Status)
		} else {
			require.Equal(t, CapStatusUnknown, cap.Status, "the measured subtotal excludes requests with missing usage")
		}
	}
}

func assertCarbonMissingWindow(t *testing.T, store *Store, ctx context.Context, org string, from, to time.Time, missing bool) {
	t.Helper()
	rollup, err := store.GetUnitSpendRollup(ctx, org, from, to)
	require.NoError(t, err)
	line := rollup.Lines[4]
	for _, limit := range []*float64{nil, f64ptr(10)} {
		cap, err := store.carbonBudgetCap(ctx, org, from, to, limit)
		require.NoError(t, err)
		if missing {
			require.Nil(t, line.Amount)
			require.Equal(t, FidelityUnknown, line.Fidelity)
			require.Nil(t, cap.Used.Amount)
			require.Equal(t, CapStatusUnknown, cap.Status)
			require.Contains(t, cap.Note, "3 rows without usage")
		} else {
			requireAmount(t, line.Measure, 0)
			require.Equal(t, FidelityExact, line.Fidelity)
			requireAmount(t, cap.Used, 0)
			if limit == nil {
				require.Equal(t, CapStatusUnknown, cap.Status)
			} else {
				require.Equal(t, CapStatusOK, cap.Status)
			}
		}
	}
}

func TestCarbonMixedFidelityPostgresSpend(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	f := newSpendIsolationFixture(t, pool)
	org := f.org(t, store, ctx)
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	verified, unverified, missing := "carbon-verified-"+org, "carbon-unverified-"+org, "carbon-missing-"+org
	verifiedID, unverifiedID := uuid.NewString(), uuid.NewString()
	_, err := pool.Exec(ctx, `INSERT INTO carbon_factors (id, model_name, provider, gco2e_per_1m, verified) VALUES ($3::uuid, $1, 'fixture', 4, true), ($4::uuid, $2, 'fixture', 0, false)`, verified, unverified, verifiedID, unverifiedID)
	require.NoError(t, err)
	f.cleanupCatalog(t, `DELETE FROM carbon_factors WHERE id = $1::uuid`, verifiedID)
	f.cleanupCatalog(t, `DELETE FROM carbon_factors WHERE id = $1::uuid`, unverifiedID)
	for _, row := range []struct {
		model, source string
		tokens        int
	}{
		{verified, "estimated", 1000000}, {unverified, "provider", 1000000}, {missing, "provider", 1000000},
	} {
		f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, $3, 0, $4, $5)`, org, row.model, row.tokens, row.source, from.Add(time.Hour))
	}
	a, err := store.carbonWindowAggregates(ctx, org, from, from.Add(2*time.Hour))
	require.NoError(t, err)
	require.Equal(t, int64(1), a.unmodeledRows)
	require.Equal(t, int64(1), a.unverifiedRows)
	require.Equal(t, int64(1), a.estimatedInputRows)
	rollup, err := store.GetUnitSpendRollup(ctx, org, from, from.Add(2*time.Hour))
	require.NoError(t, err)
	require.Len(t, rollup.Lines, 5)
	line := rollup.Lines[4]
	requireAmount(t, line.Measure, 4)
	require.Equal(t, FidelityEstimated, line.Fidelity)
	require.Contains(t, line.Note, "1 rows without a carbon factor excluded")
	require.Contains(t, line.Note, "1 modeled rows use unverified factors")
	require.Contains(t, line.Note, "1 modeled rows use estimated usage")
	cap, err := store.carbonBudgetCap(ctx, org, from, from.Add(2*time.Hour), f64ptr(10))
	require.NoError(t, err)
	requireAmount(t, cap.Used, 4, "retain the covered subtotal")
	require.Equal(t, FidelityEstimated, cap.Used.Fidelity)
	require.Equal(t, CapStatusUnknown, cap.Status, "an excluded factor row makes the comparison incomplete")
	require.Contains(t, cap.Note, "1 rows without a carbon factor excluded")
}

func TestCarbonUnverifiedZeroPostgresSpend(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	ctx := context.Background()
	f := newSpendIsolationFixture(t, pool)
	org := f.org(t, store, ctx)
	model := "carbon-zero-" + org
	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	factorID := uuid.NewString()
	_, err := pool.Exec(ctx, `INSERT INTO carbon_factors (id, model_name, provider, gco2e_per_1m, verified) VALUES ($2::uuid, $1, 'fixture', 0, false)`, model, factorID)
	require.NoError(t, err)
	f.cleanupCatalog(t, `DELETE FROM carbon_factors WHERE id = $1::uuid`, factorID)
	f.insert(t, ctx, &f.logs, `INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms, tokens_in, tokens_out, usage_source, created_at) VALUES ($1::uuid, 'sg', $2, $2, 200, 1, 1000000, 0, 'provider', $3)`, org, model, from.Add(time.Hour))
	rollup, err := store.GetUnitSpendRollup(ctx, org, from, from.Add(2*time.Hour))
	require.NoError(t, err)
	require.Len(t, rollup.Lines, 5)
	line := rollup.Lines[4]
	requireAmount(t, line.Measure, 0)
	require.Equal(t, FidelityEstimated, line.Fidelity)
	require.Contains(t, line.Note, "1 modeled rows use unverified factors")
}
