package adminstore

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/reireirei/yabanin/pkg/testdb"
)

type dimensionalPlanCase struct {
	name                   string
	slice                  DimensionalSlice
	seconds, scanned, rows int
	capExceeded            bool
}

func TestDimensionalReportIndexPlansPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore disposable database")
	}
	owner := openAdminTestPool(t)
	org, _ := dimensionalTestOrgs(t, context.WithoutCancel(t.Context()), owner)
	q := reportFixtureQuery(DimensionalByMeter)
	q.TenantID = org
	seedDimensionalPlanHistory(t, owner, org, q)
	pool := testdb.PostgresApp(t, "eu")
	var version int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT current_setting('server_version_num')::int`).Scan(&version))
	require.Equal(t, 16, version/10_000, "the plan contract is pinned to PostgreSQL 16")
	app := New(pool, slog.New(slog.DiscardHandler), nil)
	for _, tc := range []dimensionalPlanCase{
		{name: "sparse", slice: DimensionalByMeter, seconds: 2, scanned: 1, rows: 1},
		{name: "dense", slice: DimensionalByMeter, seconds: 1025, scanned: 1024, rows: 1004},
		{name: "model_history", slice: DimensionalByModel, seconds: 2, scanned: 1, rows: 1},
		{name: "over_cap", slice: DimensionalByProvider, seconds: 12_000, scanned: 10_001, rows: 1, capExceeded: true},
	} {
		t.Run(tc.name, func(t *testing.T) { checkDimensionalPlan(t, app, org, q, tc) })
	}
}

func checkDimensionalPlan(t *testing.T, store *Store, org string, q DimensionalReportQuery, tc dimensionalPlanCase) {
	t.Helper()
	q.Slice = tc.slice
	q.To = q.From.Add(time.Duration(tc.seconds)*time.Second - time.Nanosecond)
	args, err := dimensionalReportArgs(org, q)
	require.NoError(t, err)
	// Take the range baseline before the product plan so the stand's cold
	// first touch of the window pages lands on the baseline's discarded
	// warm-up run: every ceiling is the warm peak of three measured runs, and
	// the product plan then executes warm over the same index range, so a
	// bounded seek stays inside the peak plus the four-block plan-shape
	// variance.
	ceiling := dimensionalPlanCeiling(t, store, org, reportRangeBaselineSQL, reportRangeBaselineArgs(args), tc.scanned, "range baseline")
	plan := explainDimensionalReport(t, store, org, dimensionalReportSQL, args, "product")
	require.Equal(t, tc.rows, plan.Rows)
	assertDimensionalRangeWork(t, plan, ceiling, tc.scanned)
	if tc.capExceeded {
		assertDimensionalNoDownstreamWork(t, plan)
		q.Unit = "kWh"
		_, err := store.QueryDimensionalReport(t.Context(), org, q)
		require.ErrorContains(t, err, "more than 10000 observations in the meter window")
		return
	}
	if tc.slice == DimensionalByModel {
		assertDimensionalHistoryWork(t, store, org, q, plan)
	}
}

const reportPlanRequest = "report-plan-target"

func seedDimensionalPlanHistory(t *testing.T, pool *pgxpool.Pool, org string, q DimensionalReportQuery) {
	t.Helper()
	// Validate the generated row shapes before the bulk SQL inserts their stored carriers.
	for _, c := range reportPlanComponentShapes(t, q) {
		require.NoError(t, c.Validate())
	}
	_, err := pool.Exec(t.Context(), `INSERT INTO dimensional_components
(org_id, tenant_id, event_id, component_id, request_id, meter, unit, quantity_text, source_kind, source_ref, method,
 factor_version, event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos, boundary, precision_kind, lifecycle,
 corrects_event_id, corrects_component_id, coverage_meters)
SELECT $1::uuid, $2, g::text, g::text, $5, $3, 'Wh', '1', 'telemetry', 'node-pool', 'direct-observation',
 'fixture-v1', $4::bigint + g, 0, $4::bigint + g, 0, 'measurement', 'exact',
 CASE WHEN g % 50 = 0 THEN 'corrected' ELSE 'final' END,
 CASE WHEN g % 50 = 0 THEN (g - 1)::text ELSE NULL END,
 CASE WHEN g % 50 = 0 THEN (g - 1)::text ELSE '' END,
 CASE WHEN g % 50 = 0 THEN ARRAY[$3::text] ELSE ARRAY[]::text[] END
FROM generate_series(-40001, 12000) g`, org, q.TenantID, q.Meter, q.From.Unix(), reportPlanRequest)
	require.NoError(t, err)
	seedDimensionalPlanRequests(t, pool, org)
	// Recycled stands and -count reruns seed into the dead rows and bloated
	// B-tree pages of the previous iteration's cleanup. Plain ANALYZE only
	// blesses the recycled page counts while the planner reads the live
	// B-tree descent cost, so near-tied index candidates flip between
	// iterations. VACUUM FULL rewrites the heap and rebuilds every index at
	// virgin page counts, and the bundled ANALYZE pins estimates and MCVs,
	// making a recycled run planner-identical to a fresh database. One
	// statement per Exec: zero-arg pgx Exec uses the simple protocol, and
	// VACUUM needs autocommit.
	for _, stmt := range []string{
		`VACUUM (FULL, ANALYZE) dimensional_components`,
		`VACUUM (FULL, ANALYZE) request_logs`,
	} {
		_, err = pool.Exec(t.Context(), stmt)
		require.NoError(t, err)
	}
}

func reportPlanComponentShapes(t *testing.T, q DimensionalReportQuery) []dimensions.Component {
	t.Helper()
	q.From = time.Unix(q.From.Unix()+49, 0).UTC()
	regular := reportComponent(t, q, "49", reportPlanRequest, "1", dimensions.BoundaryMeasurement)
	q.From = q.From.Add(time.Second)
	corrected, err := dimensions.BindCorrection(regular, reportComponent(t, q, "50", reportPlanRequest, "1", dimensions.BoundaryMeasurement))
	require.NoError(t, err)
	return []dimensions.Component{regular, corrected}
}

func seedDimensionalPlanRequests(t *testing.T, pool *pgxpool.Pool, org string) {
	t.Helper()
	ctx := t.Context()
	// The history promotion contract is a near-tie between the three-key
	// (org_id, request_id, home_region) seek and the single-key request_id
	// seek: with sampled n_distinct both candidates estimate one row and sit
	// inside planner fuzz, so recycled-page noise can decide the winner.
	// Forcing n_distinct to 1 moves the join estimate out of the fuzz zone —
	// the multi-key index keeps the smaller estimate — so the seek choice
	// rests on estimate arithmetic instead of physical page layout. RESET
	// restores the shared stand's sampling posture for later suites.
	_, err := pool.Exec(ctx, `ALTER TABLE request_logs ALTER COLUMN request_id SET (n_distinct = 1)`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(ctx), `DELETE FROM request_logs WHERE org_id = $1::uuid`, org)
		require.NoError(t, err)
		_, err = pool.Exec(context.WithoutCancel(ctx), `ALTER TABLE request_logs ALTER COLUMN request_id RESET (n_distinct)`)
		require.NoError(t, err)
	})
	_, err = pool.Exec(ctx, `INSERT INTO request_logs
(org_id, request_id, model_requested, model_used, home_region, ab_group, status_code, duration_ms)
SELECT $1::uuid, CASE WHEN g < 4096 THEN $2::text ELSE $2::text || g::text END,
 'requested', 'plan-model', CASE WHEN g IN (0, 1) OR g >= 4096 THEN 'eu' ELSE 'sg' END,
 CASE WHEN g = 1 THEN 'shadow' ELSE '' END, 200, 10
FROM generate_series(0, 16383) g`, org, reportPlanRequest)
	require.NoError(t, err)
}

// The baseline projects the same heap payload so an index-only baseline cannot understate range work.
// Its bounds are the exact (int64 seconds, int4 nanos) carrier the window index seeks, spelled with
// the same leakproof operators the product query uses, so a passing baseline is a bounded index seek
// and the ceiling it establishes is honest.
const reportRangeBaselineSQL = `SELECT d.org_id, d.tenant_id, d.request_id, d.event_id, d.component_id, d.meter,
 d.unit, d.source_ref, d.boundary, d.precision_kind, d.quantity_text,
 d.event_time_unix, d.lifecycle, d.corrects_event_id, d.corrects_component_id
FROM dimensional_components d
WHERE d.org_id = $1::uuid AND d.tenant_id = $2 AND d.meter = $3
 AND (d.event_time_unix_i, d.event_time_nanos) >= ($4::bigint, $5::int)
 AND (d.event_time_unix_i, d.event_time_nanos) < ($6::bigint, $7::int)
ORDER BY d.event_time_unix_i, d.event_time_nanos LIMIT $8::int`

func reportRangeBaselineArgs(args []any) []any {
	return []any{args[0], args[1], args[2], args[4], args[5], args[6], args[7], args[10]}
}

// The history baseline seeks the same (org_id, request_id, home_region) probe
// the product's correlation performs, so its plan carries all three keys as
// index quals. Driving the keys through a materialized one-row CTE keeps the
// row estimate join-based: with the analyzed request_logs seed, a literal
// request_id spells an MCV frequency (4096 of 16384 rows share the fixture
// request) and a param-free scan flips to a cost-based Seq Scan, while the
// correlated spelling the product itself uses estimates a handful of rows and
// seeks regardless of custom or generic plan mode.
const reportHistoryBaselineSQL = `WITH probe AS MATERIALIZED (SELECT $1::uuid AS org_id, $2::text AS request_id)
SELECT r.id, r.model_used FROM probe p
JOIN request_logs r
  ON r.org_id = p.org_id AND r.request_id = p.request_id
   AND r.home_region = current_setting('app.region'::text, true)
WHERE COALESCE(r.ab_group, '') <> 'shadow'
LIMIT 2`

type dimensionalExplainNode struct {
	Type      string                   `json:"Node Type"`
	Relation  string                   `json:"Relation Name"`
	Alias     string                   `json:"Alias"`
	CTE       string                   `json:"CTE Name"`
	Subplan   string                   `json:"Subplan Name"`
	OneTime   string                   `json:"One-Time Filter"`
	Index     string                   `json:"Index Name"`
	IndexCond string                   `json:"Index Cond"`
	Filter    string                   `json:"Filter"`
	PlanRows  int                      `json:"Plan Rows"`
	Hit       int                      `json:"Shared Hit Blocks"`
	Read      int                      `json:"Shared Read Blocks"`
	Rows      int                      `json:"Actual Rows"`
	Loops     int                      `json:"Actual Loops"`
	Removed   int                      `json:"Rows Removed by Filter"`
	Rechecked int                      `json:"Rows Removed by Index Recheck"`
	Plans     []dimensionalExplainNode `json:"Plans"`
}

func (n dimensionalExplainNode) matching(match func(dimensionalExplainNode) bool) []dimensionalExplainNode {
	var out []dimensionalExplainNode
	if match(n) {
		out = append(out, n)
	}
	for _, child := range n.Plans {
		out = append(out, child.matching(match)...)
	}
	return out
}

func (n dimensionalExplainNode) blocks() int { return n.Hit + n.Read }

func (n dimensionalExplainNode) rejected() int { return (n.Removed + n.Rechecked) * n.Loops }

// describe renders the node's plan shape: node type, relation or CTE binding,
// the owning subplan, and the index used.
func (n dimensionalExplainNode) describe() string {
	desc := n.Type
	if n.Relation != "" {
		desc += " on " + n.Relation
		if n.Alias != "" && n.Alias != n.Relation {
			desc += " as " + n.Alias
		}
	}
	if n.CTE != "" {
		desc += " [cte " + n.CTE + "]"
	}
	if n.Subplan != "" {
		desc += " [subplan " + n.Subplan + "]"
	}
	if n.OneTime != "" {
		desc += " one-time={" + n.OneTime + "}"
	}
	if n.Index != "" {
		desc += " via " + n.Index
	}
	return desc
}

// details renders the node's work evidence: the index condition and the
// residual filter a failing plan must be diagnosed from.
func (n dimensionalExplainNode) details() string {
	extra := ""
	if n.IndexCond != "" {
		extra += " index-cond={" + n.IndexCond + "}"
	}
	if n.Filter != "" {
		extra += " filter={" + n.Filter + "}"
	}
	return extra
}

// logPlanTree prints one compact line per plan node so a plan-contract
// failure can be diagnosed from the test log without re-running EXPLAIN.
func logPlanTree(t *testing.T, label string, depth int, n dimensionalExplainNode) {
	t.Helper()
	t.Logf("%s%s plan-rows=%d rows=%d loops=%d blocks=%d removed=%d rechecked=%d%s",
		label+strings.Repeat("  ", depth), n.describe(), n.PlanRows, n.Rows, n.Loops, n.blocks(), n.Removed, n.Rechecked, n.details())
	for _, child := range n.Plans {
		logPlanTree(t, "", depth+1, child)
	}
}

// Every ceiling warms the measured shape before bounding it: on a fresh stand
// the first execution touches pages the warm repeats never touch again, so
// one measured run is discarded and the ceiling is the max of the three warm
// runs plus four blocks — one index descent plus a heap-page touch; no extra
// residual rows are allowed. The same rule applies to every ceiling, so the
// baseline's position relative to the product plan does not change what the
// ceiling bounds.
func dimensionalPlanCeiling(t *testing.T, store *Store, org, query string, args []any, rows int, label string) int {
	t.Helper()
	var peak int
	for i := range 4 {
		seen := label
		if i > 0 {
			seen = ""
		}
		p := explainDimensionalReport(t, store, org, query, args, seen)
		require.Equal(t, rows, p.Rows)
		assertDimensionalBaselineSeek(t, p)
		if i > 0 {
			peak = max(peak, p.blocks())
		}
	}
	require.Positive(t, peak)
	t.Logf("baseline warm max=%d shared blocks, ceiling=%d", peak, peak+4)
	return peak + 4
}

func assertDimensionalBaselineSeek(t *testing.T, plan dimensionalExplainNode) {
	t.Helper()
	scans := plan.matching(func(n dimensionalExplainNode) bool { return n.Relation != "" && n.Loops > 0 })
	require.Len(t, scans, 1)
	require.Zero(t, scans[0].rejected())
	seeks := plan.matching(func(n dimensionalExplainNode) bool { return n.IndexCond != "" && n.Loops > 0 })
	require.NotEmpty(t, seeks, "a full scan must not establish the baseline budget")
}

func assertDimensionalRangeWork(t *testing.T, plan dimensionalExplainNode, ceiling, rows int) {
	t.Helper()
	ranges := plan.matching(func(n dimensionalExplainNode) bool { return n.Subplan == "CTE bounded" })
	require.Len(t, ranges, 1)
	require.Equal(t, rows, ranges[0].Rows)
	require.LessOrEqual(t, ranges[0].blocks(), ceiling)
	scans := ranges[0].matching(func(n dimensionalExplainNode) bool { return n.Relation == "dimensional_components" && n.Loops > 0 })
	require.Len(t, scans, 1)
	require.Zero(t, scans[0].rejected())
	require.LessOrEqual(t, scans[0].Rows*scans[0].Loops, rows, "the relation scan must stop at the window cap")
	require.LessOrEqual(t, scans[0].blocks(), ceiling)
	keys := ranges[0].matching(func(n dimensionalExplainNode) bool { return n.IndexCond != "" && n.Loops > 0 })
	require.NotEmpty(t, keys)
	for _, key := range []string{"org_id", "tenant_id", "meter", "event_time_unix_i", "event_time_nanos"} {
		require.True(t, dimensionalPlanUsesKey(keys, key), "window key %s must constrain the scan", key)
	}
	var rowTerms int
	for _, key := range keys {
		rowTerms += strings.Count(key.IndexCond, "ROW(event_time_unix_i, event_time_nanos)")
	}
	require.Equal(t, 2, rowTerms, "both window bounds must be leakproof row comparisons on the int64 carrier")
}

func dimensionalPlanUsesKey(scans []dimensionalExplainNode, key string) bool {
	for _, scan := range scans {
		if strings.Contains(scan.IndexCond, key) {
			return true
		}
	}
	return false
}

func assertDimensionalHistoryWork(t *testing.T, store *Store, org string, q DimensionalReportQuery, plan dimensionalExplainNode) {
	t.Helper()
	ceiling := dimensionalPlanCeiling(t, store, org, reportHistoryBaselineSQL, []any{org, reportPlanRequest}, 1, "history baseline")
	scans := plan.matching(func(n dimensionalExplainNode) bool { return n.Relation == "request_logs" && n.Loops > 0 })
	require.Len(t, scans, 1)
	scan := scans[0]
	// The correlation probe must seek on all three keys rather than filter thousands of reused IDs.
	require.Equal(t, "idx_dimensional_report_request", scan.Index)
	for _, key := range []string{"org_id", "request_id", "home_region"} {
		require.Contains(t, scan.IndexCond, key)
	}
	require.Zero(t, scan.rejected())
	require.LessOrEqual(t, scan.blocks(), ceiling)
	got, err := store.QueryDimensionalReport(t.Context(), org, q)
	require.NoError(t, err)
	require.Len(t, got.Groups, 1)
	require.NotNil(t, got.Groups[0].Key)
	require.Equal(t, "plan-model", *got.Groups[0].Key)
}

func assertDimensionalNoDownstreamWork(t *testing.T, plan dimensionalExplainNode) {
	t.Helper()
	branches := plan.matching(func(n dimensionalExplainNode) bool { return n.Subplan == "CTE eligible" })
	require.Len(t, branches, 1)
	require.Zero(t, branches[0].Rows)
	require.Zero(t, branches[0].rejected())
	readers := plan.matching(func(n dimensionalExplainNode) bool { return n.CTE == "eligible" || n.Alias == "raw" })
	require.NotEmpty(t, readers)
	for _, node := range readers {
		require.Zero(t, node.Rows, "no rows reach the unit/pool filter")
		require.Zero(t, node.rejected(), "no rows reach the unit/pool filter")
		if node.Alias == "raw" {
			require.Zero(t, node.Loops, "the admission limit must not read the raw CTE again")
		}
		require.Zero(t, node.blocks())
	}
	relations := plan.matching(func(n dimensionalExplainNode) bool {
		return n.Loops > 0 && (n.Relation != "" || n.Type == "WorkTable Scan")
	})
	require.Len(t, relations, 1, "only the raw meter window may access a relation on refusal")
	require.Equal(t, "dimensional_components", relations[0].Relation)
	require.Equal(t, 10_001, relations[0].Rows)
}

func explainDimensionalReport(t *testing.T, store *Store, org, query string, args []any, label string) dimensionalExplainNode {
	t.Helper()
	ctx := t.Context()
	var raw []byte
	err := store.withPolicyTx(ctx, org, func(tx auditTx) error {
		// The contract verifies that the window bounds promote into the window
		// index under row-level security, not which access path wins a cost
		// crossover. Both planner degrees of freedom that hide a promoted bound
		// are pinned inside the EXPLAIN transaction: seq-versus-index flips with
		// stand reuse (dead-tuple bloat, ANALYZE sampling), and on a stand that
		// still holds rows of deleted fixture orgs a bitmap path may rationally
		// carry only the org prefix and filter the rest — a subset choice, not a
		// promotion loss (literal-bound probes over the same rows still promote
		// fully). The plain-index shape places every indexable qual in Index
		// Cond, so the assertions keep measuring promotion; a demoted bound
		// still fails below as a prefix-only seek carrying rejected rows and no
		// ROW term in Index Cond.
		if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SET LOCAL enable_bitmapscan = off"); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON) `+query, args...).Scan(&raw)
	})
	require.NoError(t, err)
	var plans []struct{ Plan dimensionalExplainNode }
	require.NoError(t, json.Unmarshal(raw, &plans))
	require.Len(t, plans, 1)
	if label != "" {
		logPlanTree(t, label+": ", 0, plans[0].Plan)
	}
	return plans[0].Plan
}
