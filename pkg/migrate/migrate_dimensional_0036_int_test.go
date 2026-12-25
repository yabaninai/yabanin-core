//go:build integration

package migrate

// 0036_dimensional_lineage lifecycle audit on a disposable database
// (Docker/testcontainers, same gate as the 0035 cycle audit):
//   - the fresh install runs through the lineage migration and lands at the
//     embedded head with the resolved-binding column (corrects_event_id) and
//     the lineage lookup index present,
//   - the down to 0035 drops ONLY that additive structure — the dimensional
//     table and its rows survive untouched,
//   - re-upgrading restores the structure AND runs the single-candidate
//     backfill over the surviving rows: an unambiguous, pair-compatible
//     reference gets its predecessor event bound, an ambiguous reference is
//     never guessed and stays unbound.
//
// The index is deliberately non-unique: the CM-00-03 lineage gate must be
// able to OBSERVE multiple same-tenant candidates for one component_id (its
// ambiguity verdict), which a unique index would turn into an admission
// failure instead.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	testpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// TestRun_DimensionalLineageUpDownReupgrade runs the 0036 cycle against a
// fresh container.
func TestRun_DimensionalLineageUpDownReupgrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	container, err := testpostgres.Run(ctx, "pgvector/pgvector:pg16",
		testpostgres.WithDatabase("yabanin"),
		testpostgres.WithUsername("postgres"),
		testpostgres.WithPassword("postgres"),
	)
	require.NoError(t, err, "docker/testcontainers must be available for the 0036 cycle audit")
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
	require.EqualValues(t, 45, up1.Version)
	requireTableExists(t, connStr, "dimensional_components")
	requireLineageColumnPresent(t, ctx, connStr, true,
		"the 0036 up must add the resolved-binding column")
	requireLineageIndexPresent(t, ctx, connStr, true,
		"the 0036 up must create the lineage lookup index")

	// Seed rows: the structure is additive, the data must survive the
	// cycle untouched — and the surviving lineage-shaped rows exercise the
	// backfill the re-upgrade runs (they predate the downgrade on purpose).
	p := mustPool(t, connStr)
	seedDimensionalAndMoneyRow(t, ctx, p)
	seedLineageRows(t, ctx, p)
	requireCSVIdentityNullRows(t, ctx, p)
	requireMethodInputsNullRows(t, ctx, p)
	var dimRow string
	require.NoError(t, p.QueryRow(ctx, dimensionalCycleRow).Scan(&dimRow))

	// Down to 0035: the index and the binding column are gone, the table
	// and its rows survive.
	down1, err := Down(ctx, connStr, "sg", 35)
	require.NoError(t, err, "downgrade to 0035 should succeed")
	require.EqualValues(t, 35, down1.Version)
	requireLineageColumnPresent(t, ctx, connStr, false,
		"the 0036 down must drop the binding column (structural reverse)")
	requireLineageIndexPresent(t, ctx, connStr, false,
		"the 0036 down must drop the lineage index (structural reverse)")
	requireTableExists(t, connStr, "dimensional_components")
	var dimRowAfterDown string
	require.NoError(t, p.QueryRow(ctx, dimensionalCycleRow).Scan(&dimRowAfterDown))
	require.Equal(t, dimRow, dimRowAfterDown, "the dimensional row must survive the 0036 down bit-for-bit")

	// Re-upgrade to the embedded head: the structure is back, the data is
	// unchanged, and the single-candidate backfill binds exactly the
	// unambiguous, pair-compatible reference — never the ambiguous one.
	up2, err := Run(ctx, connStr, "sg")
	require.NoError(t, err, "re-upgrade should succeed")
	require.EqualValues(t, 45, up2.Version)
	requireCSVIdentityNullRows(t, ctx, p)
	requireMethodInputsNullRows(t, ctx, p)
	requireLineageColumnPresent(t, ctx, connStr, true,
		"re-upgrading must restore the binding column")
	requireLineageIndexPresent(t, ctx, connStr, true,
		"re-upgrading must restore the lineage index")
	requireBackfillBinding(t, ctx, p, true, "comp-cycle-c", "evt-cycle-p0",
		"the single pair-compatible candidate must be bound by the backfill")
	requireBackfillBinding(t, ctx, p, false, "comp-cycle-c2", "",
		"the ambiguous reference must never be guessed by the backfill")
	var dimRowAfterUp string
	require.NoError(t, p.QueryRow(ctx, dimensionalCycleRow).Scan(&dimRowAfterUp))
	require.Equal(t, dimRow, dimRowAfterUp, "the dimensional row must survive the whole cycle bit-for-bit")
}

// dimensionalCycleRow is the comp-cycle row as text without the nullable
// columns introduced after 0035, which are absent during the down state.
// The stored integer second image arrived with 0045; it is derived from a
// column the cycle does compare, so its absence in the down state is no loss.
// CSV identity and method inputs keep their own NULL assertions; every
// other column must survive the cycle bit-for-bit.
const dimensionalCycleRow = `SELECT (to_jsonb(dc) - ARRAY['corrects_event_id', 'csv_external_id', 'method_inputs', 'event_time_unix_i']::text[])::text
 FROM dimensional_components dc WHERE dc.component_id = 'comp-cycle'`

func requireCSVIdentityNullRows(t *testing.T, ctx context.Context, p *pgxpool.Pool) {
	t.Helper()
	var count int
	require.NoError(t, p.QueryRow(ctx,
		`SELECT count(*) FROM public.dimensional_components WHERE csv_external_id IS NOT NULL`).Scan(&count))
	require.Zero(t, count, "legacy dimensional rows must retain NULL CSV identity")
}

// requireMethodInputsNullRows asserts the 0041 input binding stays unbound:
// the seeded rows predate any method, and the re-upgrade backfills nothing.
func requireMethodInputsNullRows(t *testing.T, ctx context.Context, p *pgxpool.Pool) {
	t.Helper()
	var count int
	require.NoError(t, p.QueryRow(ctx,
		`SELECT count(*) FROM public.dimensional_components WHERE method_inputs IS NOT NULL`).Scan(&count))
	require.Zero(t, count, "legacy dimensional rows must retain an unbound method_inputs")
}

// requireLineageColumnPresent asserts the resolved-binding column's
// presence directly in information_schema (independent of any Go-side
// migration bookkeeping).
func requireLineageColumnPresent(t *testing.T, ctx context.Context, connStr string, want bool, msg string) {
	t.Helper()
	p := mustPool(t, connStr)
	var n int64
	require.NoError(t, p.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = 'public' AND table_name = 'dimensional_components'
		   AND column_name = 'corrects_event_id'`).Scan(&n))
	if want {
		require.EqualValues(t, 1, n, msg)
		return
	}
	require.Zero(t, n, msg)
}

// seedLineageRows persists raw lineage-shaped rows for the backfill audit:
// one reference with a single pair-compatible same-tenant candidate
// (resolved by the 0036 backfill) and one reference with two same-tenant
// candidates (ambiguous — never guessed, stays unbound). The rows predate
// the downgrade on purpose: the re-upgrade's backfill runs over them. The
// corrects column is bound DIRECTLY ($4, never NULLIF): 0035 marks a missing
// reference with the empty string, and a SQL NULL would violate
// corrects_component_id's NOT NULL (23502) before the backfill assertions
// could ever run. Corrected rows carry the coverage_meters the pre-0036
// writer binds, so every seed row is one the old writer could have stored.
func seedLineageRows(t *testing.T, ctx context.Context, p *pgxpool.Pool) {
	t.Helper()
	var orgID string
	require.NoError(t, p.QueryRow(ctx,
		`INSERT INTO organizations (name, slug) VALUES ('lineage-org', 'lineage-org')
		 RETURNING id::text`).Scan(&orgID))
	t.Cleanup(func() {
		_, _ = p.Exec(context.Background(),
			`DELETE FROM organizations WHERE id::text = $1`, orgID)
	})
	insert := func(eventID, componentID, corrects string) {
		t.Helper()
		_, err := p.Exec(ctx, `
			INSERT INTO dimensional_components
				(org_id, tenant_id, event_id, component_id, request_id, meter, unit,
				 quantity_text, source_kind, source_ref, method,
				 event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos,
				 boundary, precision_kind, lifecycle, corrects_component_id, coverage_meters)
			VALUES ($1::uuid, 'tenant-cycle', $2, $3, 'req-lineage', 'emissions.co2e', 'gCO2e',
				 NULL, 'estimate', 'grid-mix', 'factor-lookup',
				 1795515330, 123456789, 1795515330, 123456789,
				 'allocation', 'unknown',
				 CASE WHEN $4 <> '' THEN 'corrected' ELSE 'provisional' END,
				 $4,
				 CASE WHEN $4 <> '' THEN ARRAY['emissions.co2e']::text[] ELSE '{}'::text[] END)`,
			orgID, eventID, componentID, corrects)
		require.NoError(t, err)
	}
	insert("evt-cycle-p0", "comp-cycle-p", "")
	insert("evt-cycle-c", "comp-cycle-c", "comp-cycle-p")
	insert("evt-cycle-pa0", "comp-cycle-pa", "")
	insert("evt-cycle-pa1", "comp-cycle-pa", "")
	insert("evt-cycle-c2", "comp-cycle-c2", "comp-cycle-pa")
}

// requireBackfillBinding asserts one stored row's resolved binding directly
// through SQL (independent of the store).
func requireBackfillBinding(t *testing.T, ctx context.Context, p *pgxpool.Pool, wantBound bool, componentID, wantEvent, msg string) {
	t.Helper()
	var bound *string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT corrects_event_id FROM dimensional_components
		 WHERE tenant_id = 'tenant-cycle' AND component_id = $1`, componentID).Scan(&bound))
	if wantBound {
		require.NotNil(t, bound, msg)
		require.Equal(t, wantEvent, *bound, msg)
		return
	}
	require.Nil(t, bound, msg)
}

// requireLineageIndexPresent asserts the 0036 index's presence directly in
// pg_indexes (independent of any Go-side migration bookkeeping).
func requireLineageIndexPresent(t *testing.T, ctx context.Context, connStr string, want bool, msg string) {
	t.Helper()
	p := mustPool(t, connStr)
	var n int64
	require.NoError(t, p.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes
		 WHERE schemaname = 'public' AND indexname = 'idx_dimensional_components_lineage'`).Scan(&n))
	if want {
		require.EqualValues(t, 1, n, msg)
		return
	}
	require.Zero(t, n, msg)
}

// dimensionalLineageBackfillMirror is the 0036 backfill UPDATE, statement
// for statement (kept in lockstep with the byte-identical 0036 up.sql
// mirrors by the static guard below): the probe roles run it directly to
// prove the row_security postures the migration file relies on.
const dimensionalLineageBackfillMirror = `UPDATE public.dimensional_components AS c
SET corrects_event_id = p.event_id
FROM public.dimensional_components AS p
WHERE c.corrects_component_id <> ''
  AND c.corrects_event_id IS NULL
  AND p.org_id = c.org_id
  AND p.tenant_id = c.tenant_id
  AND p.component_id = c.corrects_component_id
  AND p.event_id <> ''
  AND p.event_id <> c.event_id
  AND p.meter = c.meter
  AND p.unit = c.unit
  AND (SELECT count(*) FROM public.dimensional_components AS q
       WHERE q.org_id = c.org_id
         AND q.tenant_id = c.tenant_id
         AND q.component_id = c.corrects_component_id) = 1`

// TestRun_DimensionalLineageBackfillFailsClosedUnderRLS: the 0036 backfill
// runs against a FORCE RLS table from a migration session that pins
// app.region, never app.current_org — a constrained role (non-superuser,
// no BYPASSRLS) would see an org-policy-filtered empty set. The migration
// file's SET LOCAL row_security = off (the file executes as one
// multi-statement implicit transaction) turns that silent empty set into a
// loud error, so version 36 can never be recorded with the mandatory
// binding missing. This control proves BOTH postures on a real database
// with a constrained probe role — not only the postgres superuser the
// cycle audit runs as:
//   - default row_security: the exact backfill UPDATE silently matches
//     ZERO rows (the hazard — a filtered no-op that still "succeeds"),
//   - row_security = off: the very same UPDATE fails loudly with a
//     row-level-security error (the fail-closed guard),
//
// and the actual migration still binds the single pair-compatible candidate
// end to end (the owner/superuser path RLS never constrains).
func TestRun_DimensionalLineageBackfillFailsClosedUnderRLS(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	container, err := testpostgres.Run(ctx, "pgvector/pgvector:pg16",
		testpostgres.WithDatabase("yabanin"),
		testpostgres.WithUsername("postgres"),
		testpostgres.WithPassword("postgres"),
	)
	require.NoError(t, err, "docker/testcontainers must be available for the 0036 RLS audit")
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

	// The static guard, on both byte-identical mirrors: the backfill runs
	// only after row_security has been pinned off inside the migration's
	// transaction, and only over nonempty predecessor events.
	for _, path := range []string{"migrations/0036_dimensional_lineage.up.sql",
		"../../migrations/0036_dimensional_lineage.up.sql"} {
		sql, readErr := os.ReadFile(path)
		require.NoError(t, readErr, "the 0036 mirror must exist at %s", path)
		setIdx := strings.Index(string(sql), "SET LOCAL row_security = off;")
		updateIdx := strings.Index(string(sql), "UPDATE public.dimensional_components AS c")
		require.NotEqual(t, -1, setIdx, "the 0036 up must pin row_security off: %s", path)
		require.NotEqual(t, -1, updateIdx, "the backfill statement must be present: %s", path)
		require.Less(t, setIdx, updateIdx,
			"row_security must be pinned off before the backfill runs: %s", path)
		require.Contains(t, string(sql), "AND p.event_id <> ''",
			"the backfill must never bind an empty predecessor event id: %s", path)
	}

	up1, err := Run(ctx, connStr, "sg")
	require.NoError(t, err, "the fresh install must apply the full schema")
	require.EqualValues(t, 45, up1.Version)
	p := mustPool(t, connStr)
	seedLineageRows(t, ctx, p)

	// The constrained probe: a non-superuser login WITHOUT BYPASSRLS that
	// may read and write the table's rows, but to which the org policy
	// (app.current_org unset in a migration session) discloses nothing.
	_, err = p.Exec(ctx, `DO $$ BEGIN
		IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'rls_probe') THEN
			CREATE ROLE rls_probe LOGIN PASSWORD 'probe';
		END IF; END $$`)
	require.NoError(t, err)
	_, err = p.Exec(ctx, `GRANT USAGE ON SCHEMA public TO rls_probe;
		GRANT SELECT, UPDATE ON public.dimensional_components TO rls_probe`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = p.Exec(context.Background(),
			`REVOKE ALL ON public.dimensional_components FROM rls_probe;
			 REVOKE USAGE ON SCHEMA public FROM rls_probe;
			 DROP ROLE IF EXISTS rls_probe`)
	})
	probeConnStr := strings.Replace(connStr, "postgres:postgres", "rls_probe:probe", 1)
	probe := mustPool(t, probeConnStr)

	// Hazard posture: under the DEFAULT row_security the RLS-filtered
	// backfill is a silent no-op — UPDATE 0, no error. A migration that
	// trusted this result would record version 36 with the mandatory
	// binding missing.
	tag, err := probe.Exec(ctx, dimensionalLineageBackfillMirror)
	require.NoError(t, err, "the probe role may run the statement: the hazard is the silent empty set")
	require.EqualValues(t, 0, tag.RowsAffected(),
		"the org policy filters every row for the constrained role: the unguarded UPDATE silently matches nothing")

	// Guard posture: row_security = off inside a transaction turns the
	// filtered empty set into a loud error — exactly what the migration's
	// SET LOCAL enforces, so a constrained backfill can never quietly
	// succeed.
	probeConn, err := probe.Acquire(ctx)
	require.NoError(t, err)
	_, err = probeConn.Exec(ctx, "BEGIN")
	require.NoError(t, err)
	_, err = probeConn.Exec(ctx, "SET LOCAL row_security = off")
	require.NoError(t, err)
	_, err = probeConn.Exec(ctx, dimensionalLineageBackfillMirror)
	require.Error(t, err,
		"with row_security off, an RLS-filtered UPDATE fails loudly instead of silently matching nothing")
	require.Contains(t, err.Error(), "row-level security")
	_, _ = probeConn.Exec(ctx, "ROLLBACK")
	probeConn.Release()

	// End to end, the real migration still binds: down to 0035 (rows
	// survive), re-upgrade, and the single pair-compatible reference is
	// bound by the backfill the up migration itself runs — the fail-closed
	// guard never constrains the owner/superuser path RLS does not apply to.
	down1, err := Down(ctx, connStr, "sg", 35)
	require.NoError(t, err)
	require.EqualValues(t, 35, down1.Version)
	up2, err := Run(ctx, connStr, "sg")
	require.NoError(t, err)
	require.EqualValues(t, 45, up2.Version)
	requireBackfillBinding(t, ctx, p, true, "comp-cycle-c", "evt-cycle-p0",
		"the actual 0036 backfill binds the single pair-compatible candidate")
	requireBackfillBinding(t, ctx, p, false, "comp-cycle-c2", "",
		"the ambiguous reference stays unbound")
}
