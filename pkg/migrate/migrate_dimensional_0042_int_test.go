//go:build integration

package migrate

// 0042_dimensional_methods lifecycle audit on a disposable database
// (Docker/testcontainers, same gate as TestRun_UpDownUpCycle):
//   - the up adds the method table with its FORCE RLS posture, its named
//     organization foreign key and the input-binding column on
//     dimensional_components,
//   - the down to 0041 removes both and keeps every component quantity,
//   - the re-upgrade restores empty structure, and a constrained login sees
//     method rows only inside its organization and binds method_inputs only
//     there.

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	testpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// methodCycleDocument is any 1..8192-byte document; SQL stores it verbatim.
const methodCycleDocument = `{"method_id":"usage.credits"}`

// methodBindCycle is the write-once bind the store issues, spelled here so
// the probe runs exactly that statement.
const methodBindCycle = `UPDATE dimensional_components SET method_inputs = $2::jsonb
	WHERE org_id = $1 AND tenant_id = $3 AND event_id = $4 AND component_id = $5 AND method_inputs IS NULL`

// TestRun_DimensionalMethodsUpDownReupgrade runs the 0042 cycle against a
// fresh container.
func TestRun_DimensionalMethodsUpDownReupgrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	container, err := testpostgres.Run(ctx, "pgvector/pgvector:pg16",
		testpostgres.WithDatabase("yabanin"),
		testpostgres.WithUsername("postgres"),
		testpostgres.WithPassword("postgres"),
	)
	require.NoError(t, err, "docker/testcontainers must be available for the 0042 cycle audit")
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	connStr := dimensional0038Connection(t, ctx, container)
	p := mustPool(t, connStr)
	waitForDBReady(t, ctx, p)

	up1, err := Run(ctx, connStr, "sg")
	require.NoError(t, err, "initial upgrade should apply the full schema")
	require.EqualValues(t, 43, up1.Version, "the fresh install must land at the current head")
	requireTableExists(t, connStr, "dimensional_methods")
	requireMethodColumn(t, ctx, p, true)
	requireMethodForeignKeyNamed(t, ctx, p)
	var rowLevel, forced bool
	require.NoError(t, p.QueryRow(ctx, `SELECT c.relrowsecurity, c.relforcerowsecurity FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public' AND c.relname = 'dimensional_methods'`).Scan(&rowLevel, &forced))
	require.True(t, rowLevel && forced, "method rows are isolated by organization even for the table owner")

	seedDimensionalAndMoneyRow(t, ctx, p)
	var orgID string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT org_id::text FROM dimensional_components WHERE component_id = 'comp-cycle'`).Scan(&orgID))
	// A second, unbound observation of the same organization for the bind probe.
	_, err = p.Exec(ctx, `INSERT INTO dimensional_components
		(org_id, tenant_id, event_id, component_id, request_id, meter, unit, quantity_text,
		 source_kind, source_ref, method, factor_version, event_time_unix, event_time_nanos,
		 effective_time_unix, effective_time_nanos, boundary, precision_kind, lifecycle)
		VALUES ($1::uuid, 'tenant-cycle', 'evt-cycle-2', 'comp-cycle-2', 'req-cycle', 'usage.cost', 'USD', '0.03',
		 'gateway', 'resp-body', 'provider-report', 'tariff-2026-11', 1795515330, 123456789,
		 1795515330, 123456789, 'measurement', 'exact', 'provisional')`, orgID)
	require.NoError(t, err)
	_, err = p.Exec(ctx, `INSERT INTO dimensional_methods (org_id, method_id, version, document) VALUES ($1::uuid, 'usage.credits', 1, $2)`,
		orgID, []byte(methodCycleDocument))
	require.NoError(t, err)
	_, err = p.Exec(ctx, `UPDATE dimensional_components SET method_inputs = '[{"input":"fee"}]'::jsonb WHERE component_id = 'comp-cycle'`)
	require.NoError(t, err)

	// The digest column derives the SHA-256 of the stored bytes.
	var document []byte
	var digest, quantity string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT m.document, m.digest, c.quantity_text FROM dimensional_methods m, dimensional_components c WHERE m.version = 1 AND c.component_id = 'comp-cycle'`).
		Scan(&document, &digest, &quantity))
	require.True(t, bytes.Equal([]byte(methodCycleDocument), document), "the admitted bytes are stored verbatim")
	require.Equal(t, "763b850fd572cf58339c2717ff35780215530b3a9e0c24774a49b6f746cd9049", digest)
	require.Equal(t, "0.02", quantity)

	probe := methodRLSProbe(t, ctx, p, connStr)
	requireMethodRowsScopedToOrganization(t, ctx, probe, orgID)
	requireMethodBindScopedToOrganization(t, ctx, probe, orgID)

	// Down to 0041: methods and input bindings are gone, quantities stay.
	down1, err := Down(ctx, connStr, "sg", 41)
	require.NoError(t, err, "downgrade to 0041 should succeed")
	require.EqualValues(t, 41, down1.Version)
	requireTableMissing(t, ctx, p, "dimensional_methods", "the 0042 down must drop the method table")
	requireMethodColumn(t, ctx, p, false)
	var afterDown string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT quantity_text FROM dimensional_components WHERE component_id = 'comp-cycle'`).Scan(&afterDown))
	require.Equal(t, quantity, afterDown, "a downgrade must keep component quantities")

	up2, err := Run(ctx, connStr, "sg")
	require.NoError(t, err, "re-upgrade should succeed")
	require.EqualValues(t, 43, up2.Version)
	requireTableExists(t, connStr, "dimensional_methods")
	requireMethodColumn(t, ctx, p, true)
	var methods int64
	require.NoError(t, p.QueryRow(ctx, `SELECT count(*) FROM dimensional_methods`).Scan(&methods))
	require.Zero(t, methods, "a down never restores data")
	var binding *string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT method_inputs::text FROM dimensional_components WHERE component_id = 'comp-cycle'`).Scan(&binding))
	require.Nil(t, binding, "the restored column starts unbound; documents already admitted are not re-bound")
}

// requireMethodColumn asserts whether dimensional_components carries the
// 0042 input-binding column.
func requireMethodColumn(t *testing.T, ctx context.Context, p *pgxpool.Pool, present bool) {
	t.Helper()
	var n int
	require.NoError(t, p.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'dimensional_components' AND column_name = 'method_inputs'`).Scan(&n))
	if present {
		require.Equal(t, 1, n, "method_inputs should exist")
		return
	}
	require.Zero(t, n, "the 0042 down must drop method_inputs")
}

// requireMethodForeignKeyNamed pins the organization foreign key to the
// name its sibling tables (0035, 0037) give theirs.
func requireMethodForeignKeyNamed(t *testing.T, ctx context.Context, p *pgxpool.Pool) {
	t.Helper()
	var n int
	require.NoError(t, p.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conname = 'dimensional_methods_org_id_fkey' AND conrelid = 'public.dimensional_methods'::regclass`).Scan(&n))
	require.Equal(t, 1, n, "the method table's organization foreign key is named")
}

// methodRLSProbe opens rls_probe, a non-superuser login without BYPASSRLS
// that may read method rows and bind component inputs, and retires it with
// the test.
func methodRLSProbe(t *testing.T, ctx context.Context, p *pgxpool.Pool, connStr string) *pgxpool.Pool {
	t.Helper()
	_, err := p.Exec(ctx, `DO $$ BEGIN
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'rls_probe') THEN
		CREATE ROLE rls_probe LOGIN PASSWORD 'probe';
	END IF; END $$`)
	require.NoError(t, err)
	_, err = p.Exec(ctx, `GRANT USAGE ON SCHEMA public TO rls_probe;
	GRANT SELECT ON public.dimensional_methods TO rls_probe;
	GRANT SELECT, UPDATE ON public.dimensional_components TO rls_probe`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = p.Exec(context.Background(),
			`REVOKE ALL ON public.dimensional_methods FROM rls_probe;
			 REVOKE ALL ON public.dimensional_components FROM rls_probe;
			 REVOKE USAGE ON SCHEMA public FROM rls_probe;
			 DROP ROLE IF EXISTS rls_probe`)
	})
	return mustPool(t, strings.Replace(connStr, "postgres:postgres", "rls_probe:probe", 1))
}

// requireMethodRowsScopedToOrganization reads the method rows as the
// probe: nothing outside the organization GUC, exactly the organization's
// row inside it.
func requireMethodRowsScopedToOrganization(t *testing.T, ctx context.Context, probe *pgxpool.Pool, orgID string) {
	t.Helper()

	var outside int
	require.NoError(t, probe.QueryRow(ctx, `SELECT count(*) FROM dimensional_methods`).Scan(&outside))
	require.Zero(t, outside, "without the organization GUC the policy discloses nothing")

	tx, err := probe.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, "SELECT set_config('app.current_org', $1, true)", orgID)
	require.NoError(t, err)
	var inside int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM dimensional_methods`).Scan(&inside))
	require.Equal(t, 1, inside, "inside the organization the row is readable")
}

// requireMethodBindScopedToOrganization runs the store's write-once bind as
// the probe: inside the organization it reaches exactly the one unbound row
// of that organization, and under another organization the policy filters
// every row before the write — a silent zero, never a foreign bind.
func requireMethodBindScopedToOrganization(t *testing.T, ctx context.Context, probe *pgxpool.Pool, orgID string) {
	t.Helper()
	bind := func(scope string) int64 {
		tx, err := probe.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, "SELECT set_config('app.current_org', $1, true)", scope)
		require.NoError(t, err)
		tag, err := tx.Exec(ctx, methodBindCycle, orgID, `[{"input":"fee"}]`, "tenant-cycle", "evt-cycle-2", "comp-cycle-2")
		require.NoError(t, err, "the bind itself is admitted under row security")
		return tag.RowsAffected()
	}
	require.EqualValues(t, 1, bind(orgID), "the organization binds its own observation set")
	require.Zero(t, bind("00000000-0000-4000-8000-000000000000"), "another organization binds nothing")
}
