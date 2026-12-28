package historyops

// ENT-HIST-05: a purge deletes request rows but nothing invalidates the
// analytics rollups, so rollup-eligible admin analytics keep reporting the
// purged requests until loggerd's next scheduled refresh. These cases run
// against an externally provided PostgreSQL stand (YABANIN_TEST_STAND_PG_DSN)
// because pkg/testdb's container harness needs Docker, which this
// environment forbids — the stand DSN env-var pattern is the substitute
// harness. The DSN must point at an EMPTY disposable database: the first
// use applies the full baseline migration set through pkg/migrate (the repo
// migration runner), and later uses ride the recorded head. -short skips the
// file like the Dockerless fast loop skips the testdb stands.

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/migrate"
	"github.com/reireirei/yabanin/pkg/regionrouter"
	"github.com/reireirei/yabanin/services/loggerd/consumer"
)

// standRegion pins the stand to one deployment region: the rollup tables key
// on home_region (defaulted from the app.region GUC the region hook sets on
// every pooled connection, mirroring a real regional pool).
const standRegion = "sg"

func standPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if testing.Short() {
		t.Skip("stand integration tests are skipped in -short mode (fast loop stays Dockerless)")
	}
	dsn := os.Getenv("YABANIN_TEST_STAND_PG_DSN")
	if dsn == "" {
		t.Skip("YABANIN_TEST_STAND_PG_DSN not set: needs a disposable empty PostgreSQL stand " +
			"(pkg/testdb's Docker harness is unavailable in this environment)")
	}
	ctx := context.Background()
	if _, err := migrate.Run(ctx, dsn, standRegion); err != nil {
		t.Fatalf("apply baseline migrations on the stand: %v", err)
	}
	pc, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	pc.AfterConnect = regionrouter.AfterConnectRegion(standRegion)
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, pool.Ping(ctx))
	return pool
}

// rollupAnalytics runs the read the defect surfaces: hourly requests with no
// filter — the exact query shape adminstore routes to the rollup tables.
func rollupAnalytics(t *testing.T, ctx context.Context, store *adminstore.Store, orgID string) *adminstore.AnalyticsResult {
	t.Helper()
	res, err := store.RunAnalyticsQuery(ctx, &adminstore.AnalyticsQuery{
		OrgID:       orgID,
		From:        time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
		To:          time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC),
		Metrics:     []string{"requests"},
		Granularity: "hour",
		TZ:          time.UTC,
		Now:         previewNow(),
	})
	require.NoError(t, err)
	require.Equal(t, "rollup", res.Source, "query shape must route to the rollup tables")
	return res
}

// bucketCounts reduces the read-path rows to hour → requests, normalized to
// UTC hours so scanned instants compare against the hand-written oracle.
func bucketCounts(t *testing.T, res *adminstore.AnalyticsResult) map[time.Time]float64 {
	t.Helper()
	out := make(map[time.Time]float64, len(res.Rows))
	for _, row := range res.Rows {
		require.Len(t, row, 2)
		var at time.Time
		switch v := row[0].(type) {
		case time.Time:
			at = v
		case string: // the read path returns JSON-shaped values
			parsed, perr := time.Parse(time.RFC3339Nano, v)
			require.NoError(t, perr, "row time %q", v)
			at = parsed
		default:
			require.Failf(t, "unexpected row time", "%v is %T", row[0], row[0])
		}
		n, ok := row[1].(float64)
		require.True(t, ok, "row requests %v is %T", row[1], row[1])
		out[at.UTC().Truncate(time.Hour)] = n
	}
	return out
}

// wantHourBuckets asserts the exact bucket set the hand-computed oracle
// names — no missing buckets, no extra buckets, no wrong counts.
func wantHourBuckets(t *testing.T, got map[time.Time]float64, want map[time.Time]float64) {
	t.Helper()
	require.Len(t, got, len(want), "buckets %v; want %v", got, want)
	for h, n := range want {
		v, ok := got[h.UTC().Truncate(time.Hour)]
		require.True(t, ok, "missing bucket %s in %v", h.UTC(), got)
		require.Equal(t, n, v, "bucket %s", h.UTC())
	}
}

// wantRollupBuckets reads the org's rollup rows directly — the structural
// oracle independent of the read-path assembly.
func wantRollupBuckets(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID string, want map[time.Time]int64) {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT hour, requests FROM analytics_rollup_hourly
	    WHERE org_id = $1::uuid AND home_region = $2 ORDER BY hour`, orgID, standRegion)
	require.NoError(t, err)
	defer rows.Close()
	got := make(map[time.Time]int64, len(want))
	for rows.Next() {
		var h time.Time
		var n int64
		require.NoError(t, rows.Scan(&h, &n))
		got[h.UTC().Truncate(time.Hour)] = n
	}
	require.NoError(t, rows.Err())
	require.Len(t, got, len(want), "buckets %v; want %v", got, want)
	for h, n := range want {
		v, ok := got[h.UTC().Truncate(time.Hour)]
		require.True(t, ok, "missing rollup row for hour %s in %v", h.UTC(), got)
		require.Equal(t, n, v, "rollup row %s", h.UTC())
	}
}

// TestPurgeInvalidatesAnalyticsRollups_Integration pins the ENT-HIST-05 law:
// after a purge confirms its deletions, the analytics rollups must stop
// reporting the purged requests — before the job reports success — while
// every bucket outside the purge window stays untouched.
//
// ORACLE (hand-computed before any run; region sg, all rows glm-5/200 with
// equal dimensions so every hour collapses to one bucket per org):
//
//	org A seeds 2026-03-02T00:45Z, 10:15Z, 10:30Z, 10:45Z, 23:10Z (inside
//	  the closed purge scope [00:30Z, 23:59Z]) and 2026-03-03T09:10Z,
//	  09:20Z (outside the scope — the negative control);
//	org B seeds 2026-03-02T10:50Z (inside the window, different org).
//	Pre-purge refresh [03-02T00:00, 03-04T00:00) — what loggerd's schedule
//	  would already have built — leaves org A buckets {00:00→1, 10:00→3,
//	  23:00→1, 03-03T09:00→2} (totals 7) and org B {10:00→1}.
//	Purge deletes exactly the 5 in-scope org-A requests.
//	The invalidation window is every hour overlapping the closed period:
//	  [00:00, 03-03T00:00) — floor(From) because 00:45Z's bucket starts at
//	  00:00, floor(To)+1h because 23:10Z's bucket starts at 23:00.
//	Post-purge: org A holds ONLY the out-of-window 09:00 bucket (2) —
//	  totals 2; org B keeps {10:00→1}. On the unfixed base nothing
//	  refreshes: org A still reports totals 7 with every purged bucket.
func TestPurgeInvalidatesAnalyticsRollups_Integration(t *testing.T) {
	pool := standPool(t)
	ctx := context.Background()
	orgA := seedPreviewOrg(t, ctx, pool)
	orgB := seedPreviewOrg(t, ctx, pool)

	at := func(day, hour, min int) time.Time {
		return time.Date(2026, time.March, day, hour, min, 0, 0, time.UTC)
	}
	for _, seedAt := range []time.Time{
		at(2, 0, 45), at(2, 10, 15), at(2, 10, 30), at(2, 10, 45), at(2, 23, 10),
		at(3, 9, 10), at(3, 9, 20),
	} {
		insertRequestLog(t, ctx, pool, orgA, "req-rollup-a-"+seedAt.Format("01-02-1504"), seedAt, nil)
	}
	insertRequestLog(t, ctx, pool, orgB, "req-rollup-b-1050", at(2, 10, 50), nil)

	// Rollups the way loggerd's schedule would have built them pre-purge.
	refresher := &consumer.RollupRefresher{DB: consumer.NewRollupDB(pool)}
	skipped, err := refresher.RefreshWindow(ctx, at(2, 0, 0), at(4, 0, 0))
	require.NoError(t, err)
	require.False(t, skipped, "no concurrent rollup refresher should hold the stand's lock")

	store := adminstore.New(pool, slog.Default(), nil)

	pre := rollupAnalytics(t, ctx, store, orgA)
	wantHourBuckets(t, bucketCounts(t, pre), map[time.Time]float64{
		at(2, 0, 0): 1, at(2, 10, 0): 3, at(2, 23, 0): 1, at(3, 9, 0): 2,
	})
	require.Equal(t, float64(7), pre.Totals["requests"], "pre-purge totals")
	wantRollupBuckets(t, ctx, pool, orgA, map[time.Time]int64{
		at(2, 0, 0): 1, at(2, 10, 0): 3, at(2, 23, 0): 1, at(3, 9, 0): 2,
	})
	preB := rollupAnalytics(t, ctx, store, orgB)
	require.Equal(t, float64(1), preB.Totals["requests"], "pre-purge org B totals")

	// Purge org A's closed [00:30, 23:59] window on 2026-03-02.
	sel, err := NewSelection(orgA, "", Period{From: at(2, 0, 30), To: at(2, 23, 59)},
		[]Family{FamilyRequestLogs}, SelectionFilters{}, previewNow())
	require.NoError(t, err)
	previewer := newIntPreviewer(t, pool)
	report, err := previewer.Report(ctx, PreviewRequest{Op: OpPurge, Selection: sel, Caller: adminCaller()})
	require.NoError(t, err)
	engine, _ := newPurgeHarness(t, pool, 500)
	stored := runPurgeToCompletion(t, ctx, engine, orgA, sel, report.SelectionDigest, "rollup")
	assert.EqualValues(t, 5, stored.Confirmed[FamilyRequestLogs], "in-scope requests deleted")
	assert.EqualValues(t, 2, countScope(t, ctx, pool,
		`SELECT COUNT(*) FROM request_logs WHERE org_id = $1::uuid`, orgA),
		"out-of-window requests survive the purge")

	// THE LAW: the rollup must no longer report the purged requests.
	post := rollupAnalytics(t, ctx, store, orgA)
	wantHourBuckets(t, bucketCounts(t, post), map[time.Time]float64{at(3, 9, 0): 2})
	assert.Equal(t, float64(2), post.Totals["requests"],
		"rollup-eligible analytics must not report purged requests after the purge completes")
	wantRollupBuckets(t, ctx, pool, orgA, map[time.Time]int64{at(3, 9, 0): 2})

	// Negative control: the invalidation must not disturb buckets outside
	// the purge window — the other org's in-window bucket and org A's
	// out-of-window hour both stay exactly as they were.
	postB := rollupAnalytics(t, ctx, store, orgB)
	assert.Equal(t, float64(1), postB.Totals["requests"], "other org's in-window bucket survives the refresh")
	wantRollupBuckets(t, ctx, pool, orgB, map[time.Time]int64{at(2, 10, 0): 1})
}
