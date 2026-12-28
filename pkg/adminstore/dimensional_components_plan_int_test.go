package adminstore

// The component count/page pair must seek the window index through the
// leakproof int64 carrier under row-level security — the same promotion the
// dimensional report path pins for its own window. The numeric row compare
// is not leakproof, so its bounds demote to filters and every bounded read
// scans the whole org prefix; the carrier compare promotes into the window
// index. The plan contract is pinned to PostgreSQL 16 like the report
// oracle.

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/testdb"
)

const (
	// windowPlanBase fixes the seeded second range; the probe window sits in
	// its middle so the index seek does real range work on both sides.
	windowPlanBase   int64 = 1797860000
	windowPlanTenant       = "tenant-window-plan"
	windowPlanMeter        = "plan.grid"
	windowPlanUnit         = "kWh"
)

// TestDimensionalComponentWindowIndexPlansPostgres proves the component
// count/page pair answers the exact windowed rows and seeks the window
// index under row-level security: the (event_time_unix_i, event_time_nanos)
// row compare must promote into Index Cond on idx_dimensional_report_window
// and never ride as a filter. The store itself is exercised through the
// app-role pool, so every assertion runs against the shipped RLS posture.
func TestDimensionalComponentWindowIndexPlansPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore disposable database")
	}
	owner := openAdminTestPool(t)
	org, orgB := dimensionalTestOrgs(t, context.WithoutCancel(t.Context()), owner)
	seedDimensionalComponentWindowPlan(t, owner, org, orgB)
	pool := testdb.PostgresApp(t, "sg")
	var version int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT current_setting('server_version_num')::int`).Scan(&version))
	require.Equal(t, 16, version/10_000, "the plan contract is pinned to PostgreSQL 16")
	app := New(pool, slog.New(slog.DiscardHandler), nil)
	checkDimensionalComponentWindowPlan(t, app, org, orgB)
}

func checkDimensionalComponentWindowPlan(t *testing.T, store *Store, org, orgB string) {
	t.Helper()
	ctx := t.Context()
	q := DimensionalComponentQuery{
		TenantID:   windowPlanTenant,
		Group:      DimensionalMeterUnitFilter{Meter: windowPlanMeter, Unit: windowPlanUnit},
		From:       time.Unix(windowPlanBase+9000, 0).UTC(),
		To:         time.Unix(windowPlanBase+9100, 0).UTC(),
		PageFilter: NewPageFilter(1, MaxPageSize),
	}

	// Behavior first: the lower bound is inclusive, the upper exclusive, the
	// meter/unit filter binds behind the window, and the newest event comes
	// first — the page contract must not move with the spelling.
	components, total, err := store.QueryDimensionalComponents(ctx, org, q)
	require.NoError(t, err)
	require.EqualValues(t, 101, total, "100 per-second rows plus the top-nanos boundary row")
	require.Len(t, components, 100, "the first page answers MaxPageSize rows")
	require.Equal(t, "evt-top-nanos", components[0].EventID,
		"the newest event orders by the (second, nanos) instant, not the page position")
	page2Query := q
	page2Query.PageFilter = NewPageFilter(2, MaxPageSize)
	page2, total, err := store.QueryDimensionalComponents(ctx, org, page2Query)
	require.NoError(t, err)
	require.EqualValues(t, 101, total)
	require.Len(t, page2, 1, "the 101st row is the inclusive lower boundary second")
	require.Equal(t, "evt-9000", page2[0].EventID, "the row exactly at `from` belongs to the half-open window")

	canary, _, err := store.QueryDimensionalComponents(ctx, org, DimensionalComponentQuery{
		TenantID: "tenant-window-canary", From: q.From, To: q.To, PageFilter: NewPageFilter(1, MaxPageSize)})
	require.NoError(t, err)
	require.Len(t, canary, 2, "the canary tenant reads only its own in-window rows")

	foreign, _, err := store.QueryDimensionalComponents(ctx, orgB, DimensionalComponentQuery{
		TenantID: windowPlanTenant, From: q.From, To: q.To, PageFilter: NewPageFilter(1, MaxPageSize)})
	require.NoError(t, err)
	require.Len(t, foreign, 2, "orgB reads only its own in-window rows under the same tenant name")

	// Plan shape: the emitted count and page SQL must promote the window
	// bounds into the window index. The bounds ride as filter quals instead
	// the moment the leakproof carrier compare is lost.
	where, args, err := dimensionalWindowWhere(org, q)
	require.NoError(t, err)
	countPlan := explainDimensionalReport(t, store, org, `SELECT count(*) FROM dimensional_components`+where, args, "count")
	assertDimensionalWindowBoundPromoted(t, countPlan, 101)
	listArgs := append(append([]any{}, args...), MaxPageSize, 0)
	pagePlan := explainDimensionalReport(t, store, org, dimensionalListSQL(where, len(args)), listArgs, "page")
	assertDimensionalWindowBoundPromoted(t, pagePlan, -1)
}

// assertDimensionalWindowBoundPromoted pins the promotion contract: a scan
// of dimensional_components must carry the (event_time_unix_i,
// event_time_nanos) row compare as an index condition on the window index,
// and no scan may carry either window carrier as a residual filter. A
// non-negative wantRows also pins the scan's actual row count, so a
// prefix-only seek that rechecks rejected rows cannot pass unnoticed.
func assertDimensionalWindowBoundPromoted(t *testing.T, plan dimensionalExplainNode, wantRows int) {
	t.Helper()
	scans := plan.matching(func(n dimensionalExplainNode) bool {
		return n.Relation == "dimensional_components"
	})
	require.NotEmpty(t, scans, "the query must read dimensional_components")
	promoted := false
	for _, n := range scans {
		require.NotContains(t, n.Filter, "ROW(event_time_unix_i",
			"a demoted window bound must never ride as a filter (node: %s)", n.describe())
		if n.Index == "idx_dimensional_report_window" && strings.Contains(n.IndexCond, "ROW(event_time_unix_i, event_time_nanos)") {
			promoted = true
			if wantRows >= 0 {
				require.Equal(t, wantRows, n.Rows,
					"the promoted seek must answer exactly the window rows, not a prefix recheck")
				require.Zero(t, n.Rechecked, "the index must not recheck window rows back off the heap")
			}
		}
	}
	require.True(t, promoted, "the window row compare must promote into Index Cond on idx_dimensional_report_window")
}

// seedDimensionalComponentWindowPlan inserts the plan fixture through the
// owner pool: 20000 per-second rows for the probed tenant, boundary rows at
// both window edges, NULL-quantity rows, other-meter and other-unit rows
// inside the window, and canary rows for a second tenant and a second org.
// The org delete in dimensionalTestOrgs' cleanup cascades every row away.
func seedDimensionalComponentWindowPlan(t *testing.T, pool *pgxpool.Pool, org, orgB string) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `INSERT INTO dimensional_components
(org_id, tenant_id, event_id, component_id, request_id, meter, unit, quantity_text, source_kind, source_ref, method,
 factor_version, event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos, boundary, precision_kind, lifecycle,
 coverage_meters)
SELECT $1::uuid, $2, 'evt-' || g, 'comp-' || g, 'req-plan', $3, $4,
 CASE WHEN g % 7 = 0 THEN NULL ELSE (g % 1000)::text END,
 'telemetry', 'node-plan', 'direct-observation', 'fixture-v1',
 $5::bigint + g, 0, $5::bigint + g, 0, 'measurement',
 CASE WHEN g % 7 = 0 THEN 'unknown' ELSE 'exact' END, 'final', ARRAY[]::text[]
FROM generate_series(9000, 28999) g`, org, windowPlanTenant, windowPlanMeter, windowPlanUnit, windowPlanBase)
	require.NoError(t, err)
	_, err = pool.Exec(t.Context(), `INSERT INTO dimensional_components
(org_id, tenant_id, event_id, component_id, request_id, meter, unit, quantity_text, source_kind, source_ref, method,
 factor_version, event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos, boundary, precision_kind, lifecycle,
 coverage_meters)
VALUES
 ($1, $2, 'evt-below', 'comp-below', 'req-plan', $3, $4, '1', 'telemetry', 'node-plan', 'direct-observation', 'fixture-v1',
  $5::bigint + 8999, 999999999, $5::bigint + 8999, 999999999, 'measurement', 'exact', 'final', ARRAY[]::text[]),
 ($1, $2, 'evt-top-nanos', 'comp-top-nanos', 'req-plan', $3, $4, '1', 'telemetry', 'node-plan', 'direct-observation', 'fixture-v1',
  $5::bigint + 9099, 999999999, $5::bigint + 9099, 999999999, 'measurement', 'exact', 'final', ARRAY[]::text[]),
 ($1, $2, 'evt-at-to', 'comp-at-to', 'req-plan', $3, $4, '1', 'telemetry', 'node-plan', 'direct-observation', 'fixture-v1',
  $5::bigint + 9100, 0, $5::bigint + 9100, 0, 'measurement', 'exact', 'final', ARRAY[]::text[]),
 ($1, $2, 'evt-other-meter', 'comp-other-meter', 'req-plan', 'plan.other', $4, '1', 'telemetry', 'node-plan', 'direct-observation', 'fixture-v1',
  $5::bigint + 9050, 0, $5::bigint + 9050, 0, 'measurement', 'exact', 'final', ARRAY[]::text[]),
 ($1, $2, 'evt-other-unit', 'comp-other-unit', 'req-plan', $3, 'Wh', '1', 'telemetry', 'node-plan', 'direct-observation', 'fixture-v1',
  $5::bigint + 9051, 0, $5::bigint + 9051, 0, 'measurement', 'exact', 'final', ARRAY[]::text[])`,
		org, windowPlanTenant, windowPlanMeter, windowPlanUnit, windowPlanBase)
	require.NoError(t, err)
	for _, scope := range []struct{ org, tenant string }{{org, "tenant-window-canary"}, {orgB, windowPlanTenant}} {
		_, err = pool.Exec(t.Context(), `INSERT INTO dimensional_components
(org_id, tenant_id, event_id, component_id, request_id, meter, unit, quantity_text, source_kind, source_ref, method,
 factor_version, event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos, boundary, precision_kind, lifecycle,
 coverage_meters)
SELECT $1::uuid, $2, 'evt-canary-' || g, 'comp-canary-' || g, 'req-canary', $3, $4, '1', 'telemetry', 'node-plan',
 'direct-observation', 'fixture-v1', $5::bigint + 9040 + g, 0, $5::bigint + 9040 + g, 0, 'measurement', 'exact', 'final',
 ARRAY[]::text[]
FROM generate_series(1, 2) g`, scope.org, scope.tenant, windowPlanMeter, windowPlanUnit, windowPlanBase)
		require.NoError(t, err)
	}
	for _, stmt := range []string{
		`VACUUM (FULL, ANALYZE) dimensional_components`,
	} {
		_, err = pool.Exec(t.Context(), stmt)
		require.NoError(t, err)
	}
}
