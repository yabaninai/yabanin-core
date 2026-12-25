//go:build integration

package migrate

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	testpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// dimensional_reports final-shape audit on a disposable database
// (Docker/testcontainers, same gate as the other dimensional audits): the
// squashed baseline installs the report-definition table with its owner and
// organization cascades, and the seeded dimensional observation is readable
// with its exact shape underneath a stored definition.
//
// The 2026-12-25 squash folded the 0044 expansion into the 0001_init
// baseline, so the old down-to-0043/re-upgrade cycle (definitions removed,
// observations kept) has no target left: the final shape below is what a
// fresh install gets.

func TestRun_DimensionalReportsFinalShape(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	container, err := testpostgres.Run(ctx, "pgvector/pgvector:pg16",
		testpostgres.WithDatabase("yabanin"), testpostgres.WithUsername("postgres"), testpostgres.WithPassword("postgres"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	dsn := dimensional0038Connection(t, ctx, container)
	pool := mustPool(t, dsn)
	waitForDBReady(t, ctx, pool)

	up, err := Run(ctx, dsn, "sg")
	require.NoError(t, err)
	require.EqualValues(t, jointScenario.headVersion, up.Version)
	assertReportCascades(t, ctx, pool)
	seedDimensionalAndMoneyRow(t, ctx, pool)
	var org string
	require.NoError(t, pool.QueryRow(ctx, `SELECT org_id::text FROM dimensional_components WHERE component_id = 'comp-cycle'`).Scan(&org))
	owner := createReportMigrationOwner(t, ctx, pool, "preset")
	insertReportMigrationPreset(t, ctx, pool, org, owner)
	requireReportMigrationRows(t, ctx, pool, 1)
	assertReportMigrationObservation(t, ctx, pool, org)
}

func assertReportCascades(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	var org string
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO organizations (name, slug)
		VALUES ('Report cascade', 'report-cascade') RETURNING id::text`).Scan(&org))
	owner := createReportMigrationOwner(t, ctx, pool, "cascade")
	insertReportMigrationPreset(t, ctx, pool, org, owner)
	requireReportMigrationRows(t, ctx, pool, 1)
	_, err := pool.Exec(ctx, `DELETE FROM admin_users WHERE id = $1::uuid`, owner)
	require.NoError(t, err)
	requireReportMigrationRows(t, ctx, pool, 0)

	other := createReportMigrationOwner(t, ctx, pool, "other")
	insertReportMigrationPreset(t, ctx, pool, org, other)
	requireReportMigrationRows(t, ctx, pool, 1)
	_, err = pool.Exec(ctx, `DELETE FROM organizations WHERE id = $1::uuid`, org)
	require.NoError(t, err)
	requireReportMigrationRows(t, ctx, pool, 0)
	var accounts int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM admin_users WHERE id = $1::uuid`, other).Scan(&accounts))
	require.Equal(t, 1, accounts)
}

func createReportMigrationOwner(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name string) string {
	t.Helper()
	var owner string
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO admin_users (email, password_hash) VALUES ($1, 'unused') RETURNING id::text`,
		name+"@report.example.test").Scan(&owner))
	return owner
}

func insertReportMigrationPreset(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org, owner string) {
	t.Helper()
	_, err := pool.Exec(ctx, `INSERT INTO dimensional_reports (org_id, owner_id, definition_version, request_id, window_from, window_to)
		VALUES ($1::uuid, $2::uuid, 1, 'req-cycle', '2026-11-24T00:00:00.000000001Z', '2026-11-25T00:00:00Z')`, org, owner)
	require.NoError(t, err)
}

func requireReportMigrationRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, expected int) {
	t.Helper()
	var rows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM dimensional_reports`).Scan(&rows))
	require.Equal(t, expected, rows)
}

// assertReportMigrationObservation reads the seeded dimensional observation
// through the live schema: quantity, unit and event nanos exactly as
// inserted.
func assertReportMigrationObservation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org string) {
	t.Helper()
	var quantity, unit string
	var nanos int
	require.NoError(t, pool.QueryRow(ctx, `SELECT quantity_text, unit, event_time_nanos FROM dimensional_components
		WHERE org_id = $1::uuid AND component_id = 'comp-cycle'`, org).Scan(&quantity, &unit, &nanos))
	require.Equal(t, []any{"0.02", "USD", 123456789}, []any{quantity, unit, nanos})
}
