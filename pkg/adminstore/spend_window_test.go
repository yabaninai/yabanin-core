package adminstore

// Every windowed read ships created_at >= from AND created_at < to with its
// bounds moved onto the database time grid; the row-level boundary semantics
// run against real Postgres in spend_window_boundary_int_test.go.

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// capturedQuery is one query the store shipped to the driver.
type capturedQuery struct {
	sql  string
	args []interface{}
}

// windowCapture records every shipped query while routing like newSpendStore.
type windowCapture struct {
	rowCalls   []capturedQuery
	queryCalls []capturedQuery
}

// db routes QueryRow/Query by the same stable markers the spend mocks key
// on, recording everything it sees.
func (w *windowCapture) db(rowFor func(string) pgx.Row, queryMarkers ...string) *mockDB {
	return &mockDB{
		queryRowFn: func(_ context.Context, sql string, args ...interface{}) pgx.Row {
			w.rowCalls = append(w.rowCalls, capturedQuery{sql: sql, args: append([]interface{}(nil), args...)})
			return rowFor(sql)
		},
		queryFn: func(_ context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
			w.queryCalls = append(w.queryCalls, capturedQuery{sql: sql, args: append([]interface{}(nil), args...)})
			for _, m := range queryMarkers {
				if strings.Contains(sql, m) {
					return &mockPGXRows{}, nil
				}
			}
			return nil, errors.New("window capture: unexpected Query: " + sql)
		},
	}
}

// requestLogReads returns every shipped query that reads request_logs.
func (w *windowCapture) requestLogReads() []capturedQuery {
	var reads []capturedQuery
	for _, q := range append(append([]capturedQuery{}, w.rowCalls...), w.queryCalls...) {
		if strings.Contains(q.sql, "FROM request_logs") {
			reads = append(reads, q)
		}
	}
	return reads
}

// captureRows records every QueryRow an existing mock-backed store answers,
// keeping its routing.
func captureRows(store *Store) *[]capturedQuery {
	db := store.db.(*mockDB)
	routed := db.queryRowFn
	var calls []capturedQuery
	db.queryRowFn = func(ctx context.Context, sql string, args ...interface{}) pgx.Row {
		calls = append(calls, capturedQuery{sql: sql, args: append([]interface{}(nil), args...)})
		return routed(ctx, sql, args...)
	}
	return &calls
}

// findRow returns the first captured QueryRow carrying the marker.
func findRow(calls []capturedQuery, marker string) (capturedQuery, bool) {
	for _, q := range calls {
		if strings.Contains(q.sql, marker) {
			return q, true
		}
	}
	return capturedQuery{}, false
}

// windowOperators matches every comparison applied to created_at.
var windowOperators = regexp.MustCompile(`created_at\s*(>=|<=|<>|!=|=|<|>)`)

// operatorsOn returns the comparisons a query applies to created_at.
func operatorsOn(sql string) []string {
	var ops []string
	for _, m := range windowOperators.FindAllStringSubmatch(sql, -1) {
		ops = append(ops, m[1])
	}
	return ops
}

// requireHalfOpen asserts one shipped query applies the reference window
// convention and binds the window args in (org,) from, to order. The two
// comparisons must be the only ones on created_at and must be conjoined: a
// disjunction would widen the window without changing the bound args.
func requireHalfOpen(t *testing.T, name string, q capturedQuery, predicate string, wantArgs []interface{}) {
	t.Helper()
	norm := strings.ReplaceAll(q.sql, "l.created_at", "created_at")
	require.NotContains(t, norm, "BETWEEN", "%s: closed BETWEEN double-counts the boundary row", name)
	require.Contains(t, norm, predicate, "%s: the window must follow the half-open reference convention", name)
	require.Equal(t, []string{">=", "<"}, operatorsOn(norm), "%s: created_at must carry exactly one >= and one < comparison", name)
	require.NotContains(t, norm[strings.Index(norm, predicate):], " OR ", "%s: a disjunction would widen the window", name)
	require.Equal(t, wantArgs, q.args, "%s: window args must bind in (org,) from, to order", name)
}

// spendRowFor routes QueryRow like newSpendStore with a fully-measured org.
func spendRowFor() func(string) pgx.Row {
	return func(sql string) pgx.Row {
		switch {
		case strings.Contains(sql, "credit_transactions"):
			return &mockPGXRow{data: [][]interface{}{{int64(1000), int64(5)}}}
		case strings.Contains(sql, "org_credits"):
			return &mockPGXRow{data: [][]interface{}{{int64(4988), time.Now().UTC()}}}
		case strings.Contains(sql, "carbon_factors"):
			return &mockPGXRow{data: [][]interface{}{{4.2, 0.0, int64(0), int64(0), int64(0), int64(10), int64(0)}}}
		case strings.Contains(sql, "usage_source"):
			return (spendFixtures{exactTok: 5000, requests: 10, totalUSD: 12.5, totalCF: 18}).usageRow()
		case strings.Contains(sql, "counterfactual_cost_usd"):
			return &mockPGXRow{data: [][]interface{}{{12.5, 18.0, 10}}}
		case strings.Contains(sql, "models_pricing"):
			return &mockPGXRow{data: [][]interface{}{{10, 0}}}
		case strings.Contains(sql, "SELECT COUNT(*) FROM request_logs"):
			return &mockPGXRow{data: [][]interface{}{{10}}}
		default:
			return &mockPGXRow{err: errors.New("window capture: unexpected QueryRow: " + sql)}
		}
	}
}

// rollupQueryMarkers are the by-model/by-day/coverage list seams of the
// cost report the rollup builds on.
func rollupQueryMarkers() []string {
	return []string{"GROUP BY model_used", "GROUP BY DATE(created_at)", "LIMIT 5"}
}

// costReportReads names each request_logs read of a cost report and the
// marker that identifies its SQL.
var costReportReads = []struct{ name, marker string }{
	{"totals", "COALESCE(SUM(counterfactual_cost_usd), 0), COUNT(*)"},
	{"by-model", "COALESCE(SUM(tokens_out), 0)"},
	{"by-day", "GROUP BY DATE(created_at)"},
	{"pricing coverage", "SELECT COUNT(*), COUNT(*) FILTER"},
	{"top unpriced models", "LIMIT 5"},
}

// requireOneReadEach asserts every named cost-report read shipped exactly
// once under the half-open window.
func requireOneReadEach(t *testing.T, reads []capturedQuery, predicate string, wantArgs []interface{}) {
	t.Helper()
	requireNamedReads(t, reads, costReportReads, predicate, wantArgs)
}

func requireNamedReads(t *testing.T, reads []capturedQuery, names []struct{ name, marker string }, predicate string, wantArgs []interface{}) {
	t.Helper()
	for _, named := range names {
		found := 0
		for _, q := range reads {
			if strings.Contains(q.sql, named.marker) {
				requireHalfOpen(t, named.name, q, predicate, wantArgs)
				found++
			}
		}
		require.Equal(t, 1, found, "%s read must ship exactly once", named.name)
	}
}

// TestUnitSpendRollup_HalfOpenWindow pins the token, credit and carbon
// windows: one boundary row must land in exactly one of two adjacent
// windows, never both.
func TestUnitSpendRollup_HalfOpenWindow(t *testing.T) {
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	w := &windowCapture{}
	store := newForTest(w.db(spendRowFor(), rollupQueryMarkers()...), newTestLogger(), nil)

	rollup, err := store.GetUnitSpendRollup(context.Background(), "org-1", from, to)
	require.NoError(t, err)
	require.NotNil(t, rollup)

	wantArgs := []interface{}{"org-1", from, to}
	for _, boundary := range []struct{ name, marker string }{
		{"tokens rollup", "SUM(l.tokens_in::bigint + l.tokens_out)"},
		{"credits spend", "credit_transactions"},
		{"carbon rollup", "carbon_factors"},
	} {
		q, ok := findRow(w.rowCalls, boundary.marker)
		require.True(t, ok, "the %s window query must ship", boundary.name)
		requireHalfOpen(t, boundary.name, q, "created_at >= $2 AND created_at < $3", wantArgs)
	}
	reads := w.requestLogReads()
	requireNamedReads(t, reads, costReportReads[3:], "created_at >= $2 AND created_at < $3", wantArgs)
	q, ok := findRow(reads, "SELECT COUNT(*) FROM request_logs")
	require.True(t, ok, "the pricing population read must ship")
	requireHalfOpen(t, "pricing population", q, "created_at >= $2 AND created_at < $3", wantArgs)
	for _, q := range reads {
		require.NotContains(t, q.sql, "GROUP BY DATE(created_at)")
		require.NotContains(t, q.sql, "COALESCE(SUM(tokens_out), 0)")
	}
}

// TestGetCostAnalytics_HalfOpenWindow pins the per-org cost report: the
// shared whereClause feeds totals, by-model, by-day and both pricing
// coverage reads.
func TestGetCostAnalytics_HalfOpenWindow(t *testing.T) {
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	w := &windowCapture{}
	store := newForTest(w.db(spendRowFor(), rollupQueryMarkers()...), newTestLogger(), nil)

	report, err := store.GetCostAnalytics(context.Background(), "org-1", from, to, "")
	require.NoError(t, err)
	require.NotNil(t, report)

	requireOneReadEach(t, w.requestLogReads(), "created_at >= $2 AND created_at < $3",
		[]interface{}{"org-1", from, to})
}

// TestGetGlobalCostStats_HalfOpenWindow pins the cross-org cost report's
// window with args in from, to order (no org placeholder).
func TestGetGlobalCostStats_HalfOpenWindow(t *testing.T) {
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	w := &windowCapture{}
	store := newForTest(w.db(spendRowFor(), rollupQueryMarkers()...), newTestLogger(), nil)

	report, err := store.GetGlobalCostStats(context.Background(), from, to)
	require.NoError(t, err)
	require.NotNil(t, report)

	requireOneReadEach(t, w.requestLogReads(), "created_at >= $1 AND created_at < $2",
		[]interface{}{from, to})
}

// cacheRowFor answers the cache view's six aggregates for ten requests.
func cacheRowFor(string) pgx.Row {
	return &mockPGXRow{data: [][]interface{}{{int64(10), int64(4), int64(1), int64(5), 1.5, 0.9}}}
}

// TestGetCacheAnalytics_HalfOpenWindow pins the cache view's window.
func TestGetCacheAnalytics_HalfOpenWindow(t *testing.T) {
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	w := &windowCapture{}
	store := newForTest(w.db(cacheRowFor), newTestLogger(), nil)

	got, err := store.GetCacheAnalytics(context.Background(), "org-1", from, to)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, int64(10), got.TotalRequests)

	reads := w.requestLogReads()
	require.Len(t, reads, 1, "the cache view reads request_logs once")
	requireHalfOpen(t, "cache analytics", reads[0], "created_at >= $2 AND created_at < $3",
		[]interface{}{"org-1", from, to})
}

// TestBudgetMonth_HalfOpenWindow pins the advertised budget month
// [monthStart, nextMonthStart) on both of its reads: the USD enforcement
// accounting and the carbon measurement.
func TestBudgetMonth_HalfOpenWindow(t *testing.T) {
	now := time.Now().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	monthEnd := monthStart.AddDate(0, 1, 0)
	wantArgs := []interface{}{capsOrgID, monthStart, monthEnd}

	spendStore := newCapsStore(t, capsFixtures{monthSpend: 12.5})
	spendCalls := captureRows(spendStore)
	_, err := spendStore.OrgMonthSpendCents(context.Background(), capsOrgID)
	require.NoError(t, err)
	usd, ok := findRow(*spendCalls, "SUM(cost_in_usd), 0) FROM request_logs")
	require.True(t, ok, "the USD budget month query must ship")
	requireHalfOpen(t, "usd budget month", usd, "created_at >= $2 AND created_at < $3", wantArgs)

	capsStore := newCapsStore(t, capsFixtures{usageRows: 1})
	capsCalls := captureRows(capsStore)
	_, err = capsStore.GetBudgetCapsStatus(context.Background(), capsOrgID, nil)
	require.NoError(t, err)
	carbon, ok := findRow(*capsCalls, "carbon_factors")
	require.True(t, ok, "the carbon budget month query must ship")
	requireHalfOpen(t, "carbon budget month", carbon, "created_at >= $2 AND created_at < $3", wantArgs)
}

// driverMicros is the binary timestamptz value the pinned pgx driver puts on
// the wire for at: timestamptz stores whole microseconds, so a finer instant
// is truncated.
func driverMicros(t *testing.T, at time.Time) int64 {
	t.Helper()
	value := pgtype.Timestamptz{Time: at, Valid: true}
	codec := pgtype.TimestamptzCodec{}
	plan := codec.PlanEncode(nil, 0, pgtype.BinaryFormatCode, value)
	buf := make([]byte, 8)
	_, err := plan.Encode(value, buf[:0])
	require.NoError(t, err)
	var micros int64
	planScan := (pgtype.Int8Codec{}).PlanScan(nil, 0, pgtype.BinaryFormatCode, &micros)
	require.NoError(t, planScan.Scan(buf, &micros))
	return micros
}

// gridCase is one stored row and whether it must fall in a window whose
// bounds are put on the wire by the driver.
type gridCase struct {
	name   string
	row    time.Time
	inside bool
}

// requireWireWindow runs the half-open comparison the database performs:
// a stored microsecond against the encoded bounds of every windowed query
// the named read shipped.
func requireWireWindow(t *testing.T, name string, calls []capturedQuery, cases []gridCase) {
	t.Helper()
	reads := 0
	for _, q := range calls {
		bounds := wireBounds(t, q)
		if len(bounds) == 0 {
			continue
		}
		require.Len(t, bounds, 2, "a windowed query binds from and to: %s", q.sql)
		reads++
		for _, c := range cases {
			row := driverMicros(t, c.row)
			got := row >= bounds[0] && row < bounds[1]
			assert.Equal(t, c.inside, got, "%s / %s: row %s vs bounds %v (%s)", name, c.name, c.row, bounds, q.sql)
		}
	}
	require.NotZero(t, reads, "%s must ship at least one windowed query", name)
}

// TestBudgetCapsStatus_OneMonthThroughout: the clock crosses midnight into
// the next month during the budget-status read. The USD cap must measure the
// month the payload advertises, not the month a later clock read lands in.
func TestBudgetCapsStatus_OneMonthThroughout(t *testing.T) {
	janLast := time.Date(2026, 1, 31, 23, 59, 59, 999000000, time.UTC)
	febFirst := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	reads := 0
	previous := budgetStatusNow
	budgetStatusNow = func() time.Time {
		reads++
		if reads == 1 {
			return janLast
		}
		return febFirst
	}
	t.Cleanup(func() { budgetStatusNow = previous })

	store := newCapsStore(t, capsFixtures{usageRows: 1})
	captured := captureRows(store)
	status, err := store.GetBudgetCapsStatus(context.Background(), capsOrgID, nil)
	require.NoError(t, err)

	wantArgs := []interface{}{capsOrgID, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), febFirst}
	assert.Equal(t, "2026-01-01T00:00:00Z", status.Window.From)
	assert.Equal(t, "2026-02-01T00:00:00Z", status.Window.To)
	for name, marker := range map[string]string{
		"usd budget month":    "SUM(cost_in_usd), 0) FROM request_logs",
		"carbon budget month": "carbon_factors",
	} {
		q, ok := findRow(*captured, marker)
		require.True(t, ok, "the %s query must ship", name)
		requireHalfOpen(t, name, q, "created_at >= $2 AND created_at < $3", wantArgs)
	}
}

// wireBounds returns the microseconds the driver encodes for the time.Time
// args of one shipped query, in argument order.
func wireBounds(t *testing.T, q capturedQuery) []int64 {
	t.Helper()
	var out []int64
	for _, arg := range q.args {
		if at, ok := arg.(time.Time); ok {
			out = append(out, driverMicros(t, at))
		}
	}
	return out
}

// windowedReads runs every windowed store read against a capture DB and
// returns what each shipped to the driver.
func windowedReads(t *testing.T, from, to time.Time) map[string][]capturedQuery {
	t.Helper()
	orgID := "11111111-1111-1111-1111-111111111111"
	ctx := context.Background()
	reads := map[string][]capturedQuery{}

	w := &windowCapture{}
	store := newForTest(w.db(spendRowFor(), rollupQueryMarkers()...), newTestLogger(), nil)
	_, err := store.GetUnitSpendRollup(ctx, orgID, from, to)
	require.NoError(t, err)
	reads["unit spend rollup"] = append(append([]capturedQuery{}, w.rowCalls...), w.queryCalls...)

	w = &windowCapture{}
	store = newForTest(w.db(spendRowFor(), rollupQueryMarkers()...), newTestLogger(), nil)
	_, err = store.GetCostAnalytics(ctx, orgID, from, to, "")
	require.NoError(t, err)
	reads["cost report"] = append(append([]capturedQuery{}, w.rowCalls...), w.queryCalls...)

	w = &windowCapture{}
	store = newForTest(w.db(spendRowFor(), rollupQueryMarkers()...), newTestLogger(), nil)
	_, err = store.GetGlobalCostStats(ctx, from, to)
	require.NoError(t, err)
	reads["global cost report"] = append(append([]capturedQuery{}, w.rowCalls...), w.queryCalls...)

	w = &windowCapture{}
	store = newForTest(w.db(cacheRowFor), newTestLogger(), nil)
	_, err = store.GetCacheAnalytics(ctx, orgID, from, to)
	require.NoError(t, err)
	reads["cache analytics"] = append(append([]capturedQuery{}, w.rowCalls...), w.queryCalls...)

	w = &windowCapture{}
	store = newForTest(w.db(spendRowFor()), newTestLogger(), nil)
	_, err = store.carbonWindowAggregates(ctx, orgID, from, to)
	require.NoError(t, err)
	reads["carbon window"] = append(append([]capturedQuery{}, w.rowCalls...), w.queryCalls...)

	return reads
}

// TestSpendWindow_SubMicrosecondEndKeepsRowsBeforeIt: an end half a
// microsecond above a representable instant is not storable, and the rows
// strictly below it must survive the driver's truncation.
func TestSpendWindow_SubMicrosecondEndKeepsRowsBeforeIt(t *testing.T) {
	from := time.Date(2020, 1, 1, 0, 0, 0, 500, time.UTC)
	to := time.Date(2020, 1, 2, 0, 0, 0, 500, time.UTC)
	underFrom := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	underTo := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	cases := []gridCase{
		{"row just under a non-representable start is outside", underFrom, false},
		{"row one microsecond above a non-representable start is inside", underFrom.Add(time.Microsecond), true},
		{"row just under a non-representable end is inside", underTo, true},
		{"row one microsecond above a non-representable end is outside", underTo.Add(time.Microsecond), false},
	}
	for name, calls := range windowedReads(t, from, to) {
		requireWireWindow(t, name, calls, cases)
	}
}

// TestSpendWindow_NanosecondAboveGridSelectsTheNextCell: a bound one
// nanosecond above a grid point is what the units-spend parser hands the
// store for digits past the nanosecond. It stands for an exact instant
// inside the next cell, so the row on the grid point is on the far side of
// the bound and the row one microsecond up is on the near side.
func TestSpendWindow_NanosecondAboveGridSelectsTheNextCell(t *testing.T) {
	base := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	from := base.Add(time.Nanosecond)
	to := base.Add(time.Hour).Add(time.Nanosecond)
	cases := []gridCase{
		{"row on the grid point under the start is outside", base, false},
		{"row one microsecond above the start is inside", base.Add(time.Microsecond), true},
		{"row on the grid point under the end is inside", base.Add(time.Hour), true},
		{"row one microsecond above the end is outside", base.Add(time.Hour).Add(time.Microsecond), false},
	}
	for name, calls := range windowedReads(t, from, to) {
		requireWireWindow(t, name, calls, cases)
	}
}

// TestSpendWindow_RepresentableEndExcludesItsRow: an end that is storable is
// exclusive, and the row exactly on it belongs to the next window.
func TestSpendWindow_RepresentableEndExcludesItsRow(t *testing.T) {
	from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	cases := []gridCase{
		{"row exactly on the start is inside", from, true},
		{"row one microsecond under the end is inside", to.Add(-time.Microsecond), true},
		{"row exactly on the end is outside", to, false},
	}
	for name, calls := range windowedReads(t, from, to) {
		requireWireWindow(t, name, calls, cases)
	}
}

// TestUnitSpendRollup_ServedWindowIsReplayable: the window the rollup
// returns names the measured bounds exactly, so a client that replays it
// re-reads the same rows. A bound with sub-second digits is not a whole
// second: the row at `.000100Z` is inside the measured window and must stay
// inside the replayed one.
func TestUnitSpendRollup_ServedWindowIsReplayable(t *testing.T) {
	from := time.Date(2020, 1, 2, 0, 0, 0, 100000, time.UTC)
	to := time.Date(2020, 1, 2, 0, 0, 0, 101000, time.UTC)

	w := &windowCapture{}
	store := newForTest(w.db(spendRowFor(), rollupQueryMarkers()...), newTestLogger(), nil)
	rollup, err := store.GetUnitSpendRollup(context.Background(), "org-1", from, to)
	require.NoError(t, err)

	servedFrom, err := time.Parse(time.RFC3339, rollup.Window.From)
	require.NoError(t, err, "window.from must be RFC3339: %q", rollup.Window.From)
	servedTo, err := time.Parse(time.RFC3339, rollup.Window.To)
	require.NoError(t, err, "window.to must be RFC3339: %q", rollup.Window.To)
	assert.True(t, from.Equal(servedFrom), "served from %s must be the measured %s", servedFrom, from)
	assert.True(t, to.Equal(servedTo), "served to %s must be the measured %s", servedTo, to)

	replay := &windowCapture{}
	replayStore := newForTest(replay.db(spendRowFor(), rollupQueryMarkers()...), newTestLogger(), nil)
	_, err = replayStore.GetUnitSpendRollup(context.Background(), "org-1", servedFrom, servedTo)
	require.NoError(t, err)
	requireWireWindow(t, "replayed rollup", replay.rowCalls, []gridCase{
		{"row at the measured start is inside", from, true},
		{"row at the measured end is outside", to, false},
	})
}
