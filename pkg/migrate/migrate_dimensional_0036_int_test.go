//go:build integration

package migrate

// 0036_dimensional_lineage lifecycle audit on a disposable database
// (Docker/testcontainers, same gate as the 0035 cycle audit):
//   - the fresh install runs through the lineage migration and lands at the
//     0036 head with the resolved-binding column (corrects_event_id) and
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

	// Fresh install: the full set including 0036 applies.
	up1, err := Run(ctx, connStr, "sg")
	require.NoError(t, err, "initial upgrade should apply the full schema")
	require.EqualValues(t, 36, up1.Version, "the fresh install must land at the 0036 head")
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
	var dimRow string
	require.NoError(t, p.QueryRow(ctx,
		// The binding column is the only key that legitimately moves in this
		// cycle (dropped on down, restored by up+backfill), so the snapshot
		// excludes it; everything else must survive bit-for-bit.
		`SELECT (to_jsonb(dc) - 'corrects_event_id')::text FROM dimensional_components dc
		 WHERE dc.component_id = 'comp-cycle'`).Scan(&dimRow))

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
	require.NoError(t, p.QueryRow(ctx,
		`SELECT (to_jsonb(dc) - 'corrects_event_id')::text FROM dimensional_components dc
		 WHERE dc.component_id = 'comp-cycle'`).Scan(&dimRowAfterDown))
	require.Equal(t, dimRow, dimRowAfterDown, "the dimensional row must survive the 0036 down bit-for-bit")

	// Re-upgrade to the 0036 head: the structure is back, the data is
	// unchanged, and the single-candidate backfill binds exactly the
	// unambiguous, pair-compatible reference — never the ambiguous one.
	up2, err := Run(ctx, connStr, "sg")
	require.NoError(t, err, "re-upgrade should succeed")
	require.EqualValues(t, 36, up2.Version)
	requireLineageColumnPresent(t, ctx, connStr, true,
		"re-upgrading must restore the binding column")
	requireLineageIndexPresent(t, ctx, connStr, true,
		"re-upgrading must restore the lineage index")
	requireBackfillBinding(t, ctx, p, true, "comp-cycle-c", "evt-cycle-p0",
		"the single pair-compatible candidate must be bound by the backfill")
	requireBackfillBinding(t, ctx, p, false, "comp-cycle-c2", "",
		"the ambiguous reference must never be guessed by the backfill")
	var dimRowAfterUp string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT (to_jsonb(dc) - 'corrects_event_id')::text FROM dimensional_components dc
		 WHERE dc.component_id = 'comp-cycle'`).Scan(&dimRowAfterUp))
	require.Equal(t, dimRow, dimRowAfterUp, "the dimensional row must survive the whole cycle bit-for-bit")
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
// the downgrade on purpose: the re-upgrade's backfill runs over them.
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
				 boundary, precision_kind, lifecycle, corrects_component_id)
			VALUES ($1::uuid, 'tenant-cycle', $2, $3, 'req-lineage', 'emissions.co2e', 'gCO2e',
				 NULL, 'estimate', 'grid-mix', 'factor-lookup',
				 1795515330, 123456789, 1795515330, 123456789,
				 'allocation', 'unknown',
				 CASE WHEN $4 <> '' THEN 'corrected' ELSE 'provisional' END,
				 NULLIF($4, ''))`, orgID, eventID, componentID, corrects)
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
