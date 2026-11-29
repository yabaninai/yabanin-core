package adminstore

// CUI-06-07 window-convention pins at the store boundary: every read this
// leaf lists must ship the half-open window `created_at >= from AND
// created_at < to` (the analytics_query_sql.go reference contract) and bind
// the window args in (org,) from, to order. The pins observe the SQL the
// store actually ships to the driver — the same stable-marker seams the
// mock routing keys on — and double as the in-lane mutation canaries; the
// row-level boundary semantics (boundary row excluded, adjacent windows
// summing to the unsplit result) run against real Postgres in
// spend_window_boundary_int_test.go.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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

// findRow returns the first captured QueryRow carrying the marker.
func (w *windowCapture) findRow(marker string) (capturedQuery, bool) {
	for _, q := range w.rowCalls {
		if strings.Contains(q.sql, marker) {
			return q, true
		}
	}
	return capturedQuery{}, false
}

// allCalls returns every shipped query (QueryRow + Query) in order.
func (w *windowCapture) allCalls() []capturedQuery {
	return append(append([]capturedQuery{}, w.rowCalls...), w.queryCalls...)
}

// requireHalfOpen asserts one shipped query applies the reference window
// convention and binds the window args in (org,) from, to order.
func requireHalfOpen(t *testing.T, name string, q capturedQuery, predicate string, wantArgs []interface{}) {
	t.Helper()
	norm := strings.ReplaceAll(q.sql, "l.created_at", "created_at")
	require.NotContains(t, norm, "BETWEEN", "%s: closed BETWEEN double-counts the boundary row", name)
	require.Contains(t, norm, predicate, "%s: the window must follow the half-open reference convention", name)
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
			return &mockPGXRow{data: [][]interface{}{{4.2, 0.0, int64(0), int64(0), int64(10)}}}
		case strings.Contains(sql, "usage_source"):
			return &mockPGXRow{data: [][]interface{}{{int64(5000), int64(0), int64(0), int64(0), int64(10)}}}
		case strings.Contains(sql, "counterfactual_cost_usd"):
			return &mockPGXRow{data: [][]interface{}{{12.5, 18.0, 10}}}
		case strings.Contains(sql, "models_pricing"):
			return &mockPGXRow{data: [][]interface{}{{int64(0)}}}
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

// TestUnitSpendRollup_HalfOpenWindow pins the token and credit rollup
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

	tokens, ok := w.findRow("usage_source")
	require.True(t, ok, "the tokens rollup window query must ship")
	requireHalfOpen(t, "tokens rollup", tokens, "created_at >= $2 AND created_at < $3",
		[]interface{}{"org-1", from, to})

	credits, ok := w.findRow("credit_transactions")
	require.True(t, ok, "the credits ledger window query must ship")
	requireHalfOpen(t, "credits spend", credits, "created_at >= $2 AND created_at < $3",
		[]interface{}{"org-1", from, to})
}

// TestGetCostAnalytics_HalfOpenWindow pins the per-org cost report: the
// shared whereClause feeds totals, by-model, by-day and pricing coverage —
// every request_logs read in the report must be half-open.
func TestGetCostAnalytics_HalfOpenWindow(t *testing.T) {
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	w := &windowCapture{}
	store := newForTest(w.db(spendRowFor(), rollupQueryMarkers()...), newTestLogger(), nil)

	report, err := store.GetCostAnalytics(context.Background(), "org-1", from, to, "")
	require.NoError(t, err)
	require.NotNil(t, report)

	pinned := 0
	for _, q := range w.allCalls() {
		if !strings.Contains(q.sql, "FROM request_logs") {
			continue
		}
		requireHalfOpen(t, "cost analytics", q, "created_at >= $2 AND created_at < $3",
			[]interface{}{"org-1", from, to})
		pinned++
	}
	require.Greater(t, pinned, 2, "totals, by-model, by-day and coverage reads must all be pinned")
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

	pinned := 0
	for _, q := range w.allCalls() {
		if !strings.Contains(q.sql, "FROM request_logs") {
			continue
		}
		requireHalfOpen(t, "global cost stats", q, "created_at >= $1 AND created_at < $2",
			[]interface{}{from, to})
		pinned++
	}
	require.Greater(t, pinned, 2, "totals, by-model and by-day reads must all be pinned")
}

// TestGetCacheAnalytics_HalfOpenWindow pins the cache view's window.
func TestGetCacheAnalytics_HalfOpenWindow(t *testing.T) {
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	w := &windowCapture{}
	store := newForTest(w.db(spendRowFor()), newTestLogger(), nil)

	got, err := store.GetCacheAnalytics(context.Background(), "org-1", from, to)
	require.NoError(t, err)
	require.NotNil(t, got)

	q, ok := w.findRow("FROM request_logs")
	require.True(t, ok, "the cache analytics window query must ship")
	requireHalfOpen(t, "cache analytics", q, "created_at >= $2 AND created_at < $3",
		[]interface{}{"org-1", from, to})
}
