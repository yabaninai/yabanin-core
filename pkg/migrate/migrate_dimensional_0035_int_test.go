//go:build integration

package migrate

// dimensional_components final-shape audit on a disposable database
// (Docker/testcontainers, same gate as the other dimensional audits):
//   - the squashed baseline installs the table with its FORCE RLS posture
//     and the org_isolation policy,
//   - the closed-set CHECKs hold for ordinary writers (an outside boundary,
//     precision or lifecycle value is rejected with the named constraint),
//   - the monetary read contract: request_logs is never referenced by the
//     dimensional structure, so a further dimensional write leaves the
//     money row bit-for-bit identical, with the row_to_json snapshot
//     carrying the timestamps (created_at/updated_at included).
//
// The 2026-12-25 squash folded the 0035 expansion into the 0001_init
// baseline, so the old down-to-0034/re-upgrade cycle has no target left:
// the final shape below is what a fresh install gets.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	testpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// TestRun_DimensionalComponentsFinalShape pins the baseline's
// dimensional_components posture against a fresh container.
func TestRun_DimensionalComponentsFinalShape(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	container, err := testpostgres.Run(ctx, "pgvector/pgvector:pg16",
		testpostgres.WithDatabase("yabanin"),
		testpostgres.WithUsername("postgres"),
		testpostgres.WithPassword("postgres"),
	)
	require.NoError(t, err, "docker/testcontainers must be available for the dimensional final-shape audit")
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })

	host, err := container.Host(ctx)
	require.NoError(t, err)
	port, err := container.MappedPort(ctx, "5432")
	require.NoError(t, err)
	parts := strings.Split(port.Port(), "/")
	connStr := fmt.Sprintf("postgres://postgres:postgres@%s:%s/yabanin?sslmode=disable", host, parts[0])

	waitPool, err := pgxpool.New(ctx, connStr)
	require.NoError(t, err)
	t.Cleanup(func() { waitPool.Close() })
	waitForDBReady(t, ctx, waitPool)

	up1, err := Run(ctx, connStr, "sg")
	require.NoError(t, err, "initial upgrade should apply the full schema")
	require.EqualValues(t, int64(jointScenario.headVersion), up1.Version,
		"the fresh install must land at the current head")
	requireTableExists(t, connStr, "dimensional_components")

	p := mustPool(t, connStr)

	// FORCE RLS posture: org-scoped rows are isolated even for the table
	// owner, through the org_isolation policy.
	var rowLevel, forced bool
	require.NoError(t, p.QueryRow(ctx,
		`SELECT c.relrowsecurity, c.relforcerowsecurity FROM pg_class c
		 JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public' AND c.relname = 'dimensional_components'`).
		Scan(&rowLevel, &forced))
	require.True(t, rowLevel && forced, "dimensional rows are isolated by organization even for the table owner")
	var policies int
	require.NoError(t, p.QueryRow(ctx,
		`SELECT count(*) FROM pg_policies WHERE schemaname = 'public' AND tablename = 'dimensional_components'`).
		Scan(&policies))
	require.Equal(t, 1, policies, "the org_isolation policy must be installed")

	// Seed: one dimensional row and one monetary request_logs row (with an
	// explicit home_region: the raw insert bypasses the GUC default).
	seedDimensionalAndMoneyRow(t, ctx, p)

	// Closed-set CHECKs: each enum-ish column rejects an outside value with
	// its named constraint.
	for _, tc := range []struct{ column, value, constraint string }{
		{"boundary", "bogus", "dimensional_components_boundary_check"},
		{"precision_kind", "bogus", "dimensional_components_precision_check"},
		{"lifecycle", "bogus", "dimensional_components_lifecycle_check"},
	} {
		_, err = p.Exec(ctx, fmt.Sprintf(
			`UPDATE dimensional_components SET %s = $1 WHERE component_id = 'comp-cycle'`, tc.column), tc.value)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr, "%s must reject the outside value %q", tc.column, tc.value)
		require.Equal(t, "23514", pgErr.Code, "%s violation must be a check_violation", tc.column)
		require.Equal(t, tc.constraint, pgErr.ConstraintName)
	}

	// The monetary read contract: a further dimensional write leaves the
	// money row bit-for-bit identical, and row_to_json keeps the timestamps.
	var dimRow, moneyRow string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT row_to_json(dc)::text FROM dimensional_components dc
		 WHERE dc.component_id = 'comp-cycle'`).Scan(&dimRow))
	require.NoError(t, p.QueryRow(ctx,
		`SELECT row_to_json(rl)::text FROM request_logs rl
		 WHERE rl.request_id = 'req-cycle'`).Scan(&moneyRow))
	require.Contains(t, moneyRow, `"created_at":`,
		"the snapshot must carry the row's timestamps")
	_, err = p.Exec(ctx, `INSERT INTO dimensional_components
		(org_id, tenant_id, event_id, component_id, request_id, meter, unit, quantity_text,
		 source_kind, source_ref, method, factor_version, event_time_unix, event_time_nanos,
		 effective_time_unix, effective_time_nanos, boundary, precision_kind, lifecycle)
		SELECT org_id, 'tenant-cycle', 'evt-cycle-2', 'comp-cycle-2', 'req-cycle', 'usage.cost', 'USD', '0.03',
		 'gateway', 'resp-body', 'provider-report', 'tariff-2026-11', 1795515330, 123456789,
		 1795515330, 123456789, 'measurement', 'exact', 'provisional'
		FROM dimensional_components WHERE component_id = 'comp-cycle'`)
	require.NoError(t, err, "a second dimensional observation must be admitted")
	var dimRowAfter, moneyRowAfter string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT row_to_json(dc)::text FROM dimensional_components dc
		 WHERE dc.component_id = 'comp-cycle'`).Scan(&dimRowAfter))
	require.NoError(t, p.QueryRow(ctx,
		`SELECT row_to_json(rl)::text FROM request_logs rl
		 WHERE rl.request_id = 'req-cycle'`).Scan(&moneyRowAfter))
	require.Equal(t, dimRow, dimRowAfter, "the seeded dimensional row must be untouched by the second write")
	require.Equal(t, moneyRow, moneyRowAfter,
		"request_logs must be untouched by dimensional writes (the monetary read contract)")
}

// seedDimensionalAndMoneyRow inserts one row per table with frozen literals.
func seedDimensionalAndMoneyRow(t *testing.T, ctx context.Context, p *pgxpool.Pool) {
	t.Helper()
	var orgID string
	require.NoError(t, p.QueryRow(ctx,
		`INSERT INTO organizations (name, slug) VALUES ('cycle-org', 'cycle-org')
		 RETURNING id::text`).Scan(&orgID))
	t.Cleanup(func() {
		_, _ = p.Exec(context.Background(),
			`DELETE FROM organizations WHERE id::text = $1`, orgID)
	})
	_, err := p.Exec(ctx, `
		INSERT INTO dimensional_components
			(org_id, tenant_id, event_id, component_id, request_id, meter, unit,
			 quantity_text, source_kind, source_ref, method, factor_version,
			 event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos,
			 boundary, precision_kind, lifecycle)
		VALUES ($1::uuid, 'tenant-cycle', 'evt-cycle', 'comp-cycle', 'req-cycle', 'usage.cost', 'USD',
			 '0.02', 'gateway', 'resp-body', 'provider-report', 'tariff-2026-11',
			 1795515330, 123456789, 1795515330, 123456789,
			 'measurement', 'exact', 'provisional')`, orgID)
	require.NoError(t, err)
	_, err = p.Exec(ctx, `
		INSERT INTO request_logs
			(org_id, request_id, model_requested, model_used, status_code, duration_ms,
			 tokens_in, tokens_out, cost_in_usd, cost_status, home_region)
		VALUES ($1::uuid, 'req-cycle', 'm-smart', 'm-smart', 200, 42,
			 10, 20, 0.015, 'priced', 'global')`, orgID)
	require.NoError(t, err)
}

// mustPool opens a pool for row-level assertions inside the cycle audit.
func mustPool(t *testing.T, connStr string) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(context.Background(), connStr)
	require.NoError(t, err)
	t.Cleanup(p.Close)
	return p
}
