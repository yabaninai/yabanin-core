package historyops

// A purge deletes request rows, so the analytics rollups must stop reporting
// the purged requests before the job reports success (or cancel) — every
// bucket the closed selection period overlaps is refreshed by the
// derived-invalidation hook. These cases pin that law against real
// PostgreSQL through the standard testdb stand (one disposable container per
// test binary; the CI tests gate runs them, -short skips them like every
// testdb suite). YABANIN_TEST_STAND_PG_DSN overrides the stand for
// Dockerless environments: a locally provided, EMPTY disposable database
// migrated in place through pkg/migrate (the repo migration runner); the
// override never silently skips — an unusable DSN fails loudly.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/migrate"
	"github.com/reireirei/yabanin/pkg/regionrouter"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/reireirei/yabanin/services/loggerd/consumer"
)

// standRegion pins the stand to one deployment region: the rollup tables key
// on home_region (defaulted from the app.region GUC the region hook sets on
// every pooled connection, mirroring a real regional pool).
const standRegion = "sg"

// standPool returns the region-bearing stand pool: the YABANIN_TEST_STAND_PG_DSN
// override when set, the standard testdb container otherwise.
func standPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if dsn := os.Getenv("YABANIN_TEST_STAND_PG_DSN"); dsn != "" {
		if testing.Short() {
			t.Skip("-short skips the integration stands even with an override")
		}
		return externalStandPool(t, dsn, standRegion)
	}
	return testdb.PostgresRegion(t, standRegion)
}

// regionlessPool returns a pool to the SAME stand database without the
// app.region GUC hook — the composition a wiring layer that never calls
// regionrouter hands over (the fail-closed scenario). Same override rules
// as standPool; both pools must share one database so the regionless purge
// sees the region-pool's seeds.
func regionlessPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if dsn := os.Getenv("YABANIN_TEST_STAND_PG_DSN"); dsn != "" {
		if testing.Short() {
			t.Skip("-short skips the integration stands even with an override")
		}
		return externalStandPool(t, dsn, "")
	}
	return testdb.Postgres(t)
}

// externalStandPool builds a stand pool on a locally provided DSN. A
// non-empty region migrates the baseline (idempotent) and binds the
// regionrouter hook to every pooled connection; an empty region builds the
// deliberately regionless pool over the already-migrated database.
func externalStandPool(t *testing.T, dsn, region string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	if region != "" {
		if _, err := migrate.Run(ctx, dsn, region); err != nil {
			t.Fatalf("apply baseline migrations on the external stand: %v", err)
		}
	}
	pc, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	if region != "" {
		pc.AfterConnect = regionrouter.AfterConnectRegion(region)
	}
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
		require.InDelta(t, n, v, 1e-9, "bucket %s", h.UTC())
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

// rollupHarness builds the purge engine over the given pool with the clock
// exposed for retry/takeover pacing. A nil rollups refresher keeps the
// runner's default (refresher built on the runner's pool with no explicit
// region — the composition a zero-config wiring produces).
func rollupHarness(t *testing.T, pool *pgxpool.Pool, rollups DerivedRefresher) (*Engine, *fakeClock, *MemoryJournaler) {
	t.Helper()
	seedSchemaMigrations(t, context.Background(), pool, 1)
	clock := newFakeClock()
	clock.Advance(8 * 24 * time.Hour) // 2026-03-10T11:30Z: previewPeriod closed
	journal := &MemoryJournaler{}
	engine := NewEngine(NewMemoryJobStore(clock.Now), journal, EngineConfig{
		LeaseTTL:    time.Minute,
		MaxAttempts: 3,
		Now:         clock.Now,
		Stamp: func(ctx context.Context) (SchemaStamp, error) {
			return SchemaStampFromDB(ctx, pool)
		},
	})
	engine.RegisterRunner(OpPurge, NewPurgeRunner(pool, PurgeConfig{BatchSize: 500, Rollups: rollups}))
	engine.SetBatchGuard(NewPurgeGrantGuard(pool))
	return engine, clock, journal
}

// enqueuePurgeJob enqueues one confirmed purge job (the confirmation binds
// the presented digest, mirroring the org-admin confirm step).
func enqueuePurgeJob(t *testing.T, ctx context.Context, engine *Engine,
	orgID string, sel Selection, digest, tag string) *Job {
	t.Helper()
	job, err := engine.Enqueue(ctx, EnqueueRequest{
		OrgID: orgID, Op: OpPurge, Selection: sel,
		PresentedDigest: digest, Confirmation: digest, IdempotencyKey: purgeJobKey(tag),
		Actor: JobActor{Author: "u-admin-1"}, Caller: adminCaller(),
	})
	require.NoError(t, err, tag)
	return job
}

// TestPurgeInvalidatesAnalyticsRollups_Integration pins the invalidation law:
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
	require.InDelta(t, float64(7), pre.Totals["requests"], 1e-9, "pre-purge totals")
	wantRollupBuckets(t, ctx, pool, orgA, map[time.Time]int64{
		at(2, 0, 0): 1, at(2, 10, 0): 3, at(2, 23, 0): 1, at(3, 9, 0): 2,
	})
	preB := rollupAnalytics(t, ctx, store, orgB)
	require.InDelta(t, float64(1), preB.Totals["requests"], 1e-9, "pre-purge org B totals")

	// Purge org A's closed [00:30, 23:59] window on 2026-03-02.
	sel, err := NewSelection(orgA, "", Period{From: at(2, 0, 30), To: at(2, 23, 59)},
		[]Family{FamilyRequestLogs}, SelectionFilters{}, previewNow())
	require.NoError(t, err)
	previewer := newIntPreviewer(t, pool)
	report, err := previewer.Report(ctx, PreviewRequest{Op: OpPurge, Selection: sel, Caller: adminCaller()})
	require.NoError(t, err)
	engine, _, _ := rollupHarness(t, pool, nil)
	job := enqueuePurgeJob(t, ctx, engine, orgA, sel, report.SelectionDigest, "rollup")
	claimed, err := engine.ExecuteNext(ctx, "worker-purge-rollup")
	require.NoError(t, err)
	require.True(t, claimed)
	stored, err := engine.Status(ctx, orgA, job.ID)
	require.NoError(t, err)
	require.Equal(t, JobCompleted, stored.Status, stored.LastError)
	assert.EqualValues(t, 5, stored.Confirmed[FamilyRequestLogs], "in-scope requests deleted")
	assert.EqualValues(t, 2, countScope(t, ctx, pool,
		`SELECT COUNT(*) FROM request_logs WHERE org_id = $1::uuid`, orgA),
		"out-of-window requests survive the purge")

	// THE LAW: the rollup must no longer report the purged requests.
	post := rollupAnalytics(t, ctx, store, orgA)
	wantHourBuckets(t, bucketCounts(t, post), map[time.Time]float64{at(3, 9, 0): 2})
	assert.InDelta(t, float64(2), post.Totals["requests"], 1e-9,
		"rollup-eligible analytics must not report purged requests after the purge completes")
	wantRollupBuckets(t, ctx, pool, orgA, map[time.Time]int64{at(3, 9, 0): 2})

	// Negative control: the invalidation must not disturb buckets outside
	// the purge window — the other org's in-window bucket and org A's
	// out-of-window hour both stay exactly as they were.
	postB := rollupAnalytics(t, ctx, store, orgB)
	assert.InDelta(t, float64(1), postB.Totals["requests"], 1e-9, "other org's in-window bucket survives the refresh")
	wantRollupBuckets(t, ctx, pool, orgB, map[time.Time]int64{at(2, 10, 0): 1})
}

// TestPurgeRollupRegionlessFailsClosed_Integration pins the fail-closed law:
// a wiring layer that never binds app.region (zero-config runner over a
// regionless pool) makes the default refresher unable to match any region's
// rollup rows — the refresh must ERROR (failing the job visibly), never
// silently no-op, and the existing rollup rows must be left exactly as they
// were. The deletions themselves are final (they happened before the hook),
// which is precisely why the failure must be visible.
func TestPurgeRollupRegionlessFailsClosed_Integration(t *testing.T) {
	seedPool := standPool(t)   // region hook (app.region=sg): seeds + the rollup oracle
	plain := regionlessPool(t) // NO app.region GUC — the defect composition
	ctx := context.Background()

	// Precondition: the plain pool really carries no region.
	var region *string
	require.NoError(t, plain.QueryRow(ctx, "SELECT current_setting('app.region', true)").Scan(&region))
	require.Nil(t, region, "precondition: the plain pool must carry no app.region GUC")

	orgA := seedPreviewOrg(t, ctx, seedPool)
	at := func(day, hour, min int) time.Time {
		return time.Date(2026, time.March, day, hour, min, 0, 0, time.UTC)
	}
	for _, seedAt := range []time.Time{at(2, 10, 15), at(2, 10, 30)} {
		insertRequestLog(t, ctx, seedPool, orgA, "req-regionless-"+seedAt.Format("1504"), seedAt, nil)
	}
	// Rollups as the region-aware loggerd would have built them.
	refresher := &consumer.RollupRefresher{DB: consumer.NewRollupDB(seedPool)}
	skipped, err := refresher.RefreshWindow(ctx, at(2, 0, 0), at(3, 0, 0))
	require.NoError(t, err)
	require.False(t, skipped)
	wantRollupBuckets(t, ctx, seedPool, orgA, map[time.Time]int64{at(2, 10, 0): 2})

	// The purge runs entirely on the regionless pool (preview, plan,
	// batches, default zero-config refresher): planning is org-scoped, not
	// region-scoped, so the deletion succeeds — and the hook must then fail
	// visibly instead of reporting a completed purge over stale rollups.
	sel, err := NewSelection(orgA, "", Period{From: at(2, 0, 30), To: at(2, 23, 59)},
		[]Family{FamilyRequestLogs}, SelectionFilters{}, previewNow())
	require.NoError(t, err)
	previewer := newIntPreviewer(t, plain)
	report, err := previewer.Report(ctx, PreviewRequest{Op: OpPurge, Selection: sel, Caller: adminCaller()})
	require.NoError(t, err)
	engine, clock, _ := rollupHarness(t, plain, nil)
	job := enqueuePurgeJob(t, ctx, engine, orgA, sel, report.SelectionDigest, "regionless")

	var stored *Job
	for attempt := 1; attempt <= 3; attempt++ {
		if attempt > 1 {
			clock.Advance(time.Minute)
		}
		claimed, err := engine.ExecuteNext(ctx, fmt.Sprintf("worker-regionless-%d", attempt))
		require.NoError(t, err)
		require.True(t, claimed)
		stored, err = engine.Status(ctx, orgA, job.ID)
		require.NoError(t, err)
		if stored.Status == JobFailed {
			break
		}
	}
	require.NotNil(t, stored)
	require.Equal(t, JobFailed, stored.Status,
		"the regionless refresh must fail the job, never complete over stale rollups")
	assert.EqualValues(t, 2, stored.Confirmed[FamilyRequestLogs], "the deletions themselves succeeded")
	assert.EqualValues(t, 0, countScope(t, ctx, seedPool,
		`SELECT COUNT(*) FROM request_logs WHERE org_id = $1::uuid`, orgA), "rows are gone")
	assert.Contains(t, stored.LastError, "app.region",
		"the failure must name the missing GUC: %q", stored.LastError)
	assert.Contains(t, stored.LastError, "derived invalidation",
		"the failure must name the stage: %q", stored.LastError)

	// The pre-existing rollup rows are untouched — the refresh errored
	// before writing anything.
	wantRollupBuckets(t, ctx, seedPool, orgA, map[time.Time]int64{at(2, 10, 0): 2})
}

// parkingRefresher wraps the real rollup refresher: the first window parks
// until released, holding the real refresh (and the real job-scoped advisory
// lock BeginDerived claimed) long enough for a takeover.
type parkingRefresher struct {
	inner   *consumer.RollupRefresher
	park    chan struct{}
	entered chan struct{}
	once    sync.Once
	calls   atomic.Int32
}

func (p *parkingRefresher) RefreshWindow(ctx context.Context, from, to time.Time) (bool, error) {
	if p.calls.Add(1) == 1 {
		p.once.Do(func() { close(p.entered) })
		<-p.park
	}
	return p.inner.RefreshWindow(ctx, from, to)
}

// TestPurgeRollupHookSurvivesTakeover_Integration pins the takeover law with
// the real advisory-lock wiring: worker A parks inside its hook past
// LeaseTTL, worker B takes over, finds A's job-scoped pass lock held and
// DEFERS (recorded on the job, released for a bounded retry) instead of
// failing on the lock, then worker C re-drives the job to completion. The
// deletions are applied exactly once and the final rollup state is correct.
func TestPurgeRollupHookSurvivesTakeover_Integration(t *testing.T) {
	pool := standPool(t)
	ctx := context.Background()
	orgA := seedPreviewOrg(t, ctx, pool)

	at := func(day, hour, min int) time.Time {
		return time.Date(2026, time.March, day, hour, min, 0, 0, time.UTC)
	}
	// Two in-window rows the purge deletes; one out-of-window row whose
	// bucket must survive untouched (negative control).
	for _, seedAt := range []time.Time{at(2, 10, 15), at(2, 10, 30)} {
		insertRequestLog(t, ctx, pool, orgA, "req-takeover-"+seedAt.Format("1504"), seedAt, nil)
	}
	insertRequestLog(t, ctx, pool, orgA, "req-takeout-0910", at(3, 9, 10), nil)

	parked := &parkingRefresher{
		inner:   &consumer.RollupRefresher{DB: consumer.NewRollupDB(pool)},
		park:    make(chan struct{}),
		entered: make(chan struct{}),
	}
	engine, clock, journal := rollupHarness(t, pool, parked)

	// Pre-purge rollups (what loggerd already built).
	skipped, err := parked.inner.RefreshWindow(ctx, at(2, 0, 0), at(4, 0, 0))
	require.NoError(t, err)
	require.False(t, skipped)
	wantRollupBuckets(t, ctx, pool, orgA, map[time.Time]int64{at(2, 10, 0): 2, at(3, 9, 0): 1})

	sel, err := NewSelection(orgA, "", Period{From: at(2, 0, 30), To: at(2, 23, 59)},
		[]Family{FamilyRequestLogs}, SelectionFilters{}, previewNow())
	require.NoError(t, err)
	previewer := newIntPreviewer(t, pool)
	report, err := previewer.Report(ctx, PreviewRequest{Op: OpPurge, Selection: sel, Caller: adminCaller()})
	require.NoError(t, err)
	job := enqueuePurgeJob(t, ctx, engine, orgA, sel, report.SelectionDigest, "takeover")

	// Worker A runs everything and parks inside its first hook window.
	doneA := make(chan error, 1)
	go func() {
		_, err := engine.ExecuteNext(ctx, "worker-a")
		doneA <- err
	}()
	<-parked.entered
	require.EqualValues(t, 1, parked.calls.Load(), "worker A is inside the first window")

	// A's lease (1 minute TTL) expires; recovery requeues; B claims, hits
	// A's job-scoped pass lock and defers.
	clock.Advance(2 * time.Minute)
	recovered, err := engine.store.RecoverExpiredLeases(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, recovered)
	doneB := make(chan error, 1)
	go func() {
		_, err := engine.ExecuteNext(ctx, "worker-b")
		doneB <- err
	}()
	require.Eventually(t, func() bool {
		stored, err := engine.Status(ctx, orgA, job.ID)
		if err != nil {
			return false
		}
		// The deferral is bounded now: B records the cause and releases the
		// job for retry instead of silently holding it in processing.
		return stored.Status == JobPending && stored.Attempts == 2 &&
			strings.Contains(stored.LastError, "derived invalidation deferred")
	}, 10*time.Second, 10*time.Millisecond, "worker B must claim, defer on A's pass lock and release the job")
	assert.EqualValues(t, 1, parked.calls.Load(), "the deferred worker never refreshes")

	// A's window finishes; A's checkpoint renewal now fails (the job was
	// already requeued) and A stops silently, releasing the pass.
	close(parked.park)
	require.NoError(t, <-doneA)
	require.NoError(t, <-doneB)
	stored, err := engine.Status(ctx, orgA, job.ID)
	require.NoError(t, err)
	require.Equal(t, JobPending, stored.Status,
		"B's bounded deferral requeued the job; A stopped without finalizing")

	// No lease recovery is needed anymore: the bounded deferral already put
	// the job back into the queue. C re-drives once the retry is due and
	// completes.
	clock.Advance(2 * time.Minute)
	recovered, err = engine.store.RecoverExpiredLeases(ctx)
	require.NoError(t, err)
	require.Equal(t, 0, recovered, "the released job is pending, not lease-expired")
	claimed, err := engine.ExecuteNext(ctx, "worker-c")
	require.NoError(t, err)
	require.True(t, claimed)
	stored, err = engine.Status(ctx, orgA, job.ID)
	require.NoError(t, err)
	require.Equal(t, JobCompleted, stored.Status, stored.LastError)
	assert.Empty(t, stored.LastError)
	assert.EqualValues(t, 2, stored.Confirmed[FamilyRequestLogs])
	assert.Equal(t, 3, stored.Attempts, "A, B and C each consumed one claim")
	assert.Equal(t, 1, journal.Count(JournalAction(OpPurge, ActionCompleted)),
		"exactly one completed entry, from the worker that finished the pass")

	// THE LAW, after the takeover: the rollups no longer report the purged
	// rows, and the out-of-window bucket is untouched.
	wantRollupBuckets(t, ctx, pool, orgA, map[time.Time]int64{at(3, 9, 0): 1})
	store := adminstore.New(pool, slog.Default(), nil)
	post := rollupAnalytics(t, ctx, store, orgA)
	assert.InDelta(t, float64(1), post.Totals["requests"], 1e-9,
		"rollups must not report purged requests across the takeover")
}

// passLockHolder returns the PID of the backend currently granted this job's
// advisory pass lock, or 0 when the lock is free server-side. The bigint key
// splits into the pg_locks (classid, objid) pair inside PostgreSQL, mirroring
// the single-bigint advisory-lock tag.
func passLockHolder(t *testing.T, ctx context.Context, pool *pgxpool.Pool, jobID string) int {
	t.Helper()
	key := jobHookLockKey(jobID)
	var pid int
	err := pool.QueryRow(ctx, `SELECT pid FROM pg_locks WHERE locktype='advisory' AND granted
	    AND classid = ($1::bigint >> 32)::oid AND objid = ($1::bigint & 4294967295)::oid AND objsubid = 1`,
		key).Scan(&pid)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0
	}
	require.NoError(t, err)
	return pid
}

// TestPurgeRollupPassLockReleasesAcrossPools_Integration pins the pass-lock
// release law across worker PROCESSES: worker A's pass ends (lease lost
// mid-hook) while a second engine waits on a SEPARATE pool — one pool per
// engine, so pgxpool connection reuse cannot mask the release. Once A's pass
// ended, the session advisory lock must be free server-side, and worker B
// must drive the hook to completion instead of deferring.
func TestPurgeRollupPassLockReleasesAcrossPools_Integration(t *testing.T) {
	poolA := standPool(t)
	ctx := context.Background()
	orgA := seedPreviewOrg(t, ctx, poolA)

	// Worker B's pool: a second pool to the SAME stand database, standing in
	// for another worker process.
	var poolB *pgxpool.Pool
	if dsn := os.Getenv("YABANIN_TEST_STAND_PG_DSN"); dsn != "" {
		poolB = externalStandPool(t, dsn, standRegion)
	} else {
		poolB = testdb.PostgresRegion(t, standRegion)
	}

	at := func(day, hour, min int) time.Time {
		return time.Date(2026, time.March, day, hour, min, 0, 0, time.UTC)
	}
	for _, seedAt := range []time.Time{at(2, 10, 15), at(2, 10, 30)} {
		insertRequestLog(t, ctx, poolA, orgA, "req-xpool-"+seedAt.Format("1504"), seedAt, nil)
	}
	insertRequestLog(t, ctx, poolA, orgA, "req-xout-0910", at(3, 9, 10), nil)

	parked := &parkingRefresher{
		inner:   &consumer.RollupRefresher{DB: consumer.NewRollupDB(poolA)},
		park:    make(chan struct{}),
		entered: make(chan struct{}),
	}

	// Two engines over one shared queue, one pool each: the advisory lock
	// lives in PostgreSQL, not in the job store.
	clock := newFakeClock()
	clock.Advance(8 * 24 * time.Hour)
	shared := NewMemoryJobStore(clock.Now)
	journalA, journalB := &MemoryJournaler{}, &MemoryJournaler{}
	newCrossEngine := func(pool *pgxpool.Pool, rollups DerivedRefresher, journal *MemoryJournaler) *Engine {
		t.Helper()
		seedSchemaMigrations(t, context.Background(), pool, 1)
		engine := NewEngine(shared, journal, EngineConfig{
			LeaseTTL:    time.Minute,
			MaxAttempts: 3,
			Now:         clock.Now,
			Stamp: func(ctx context.Context) (SchemaStamp, error) {
				return SchemaStampFromDB(ctx, pool)
			},
		})
		engine.RegisterRunner(OpPurge, NewPurgeRunner(pool, PurgeConfig{BatchSize: 500, Rollups: rollups}))
		engine.SetBatchGuard(NewPurgeGrantGuard(pool))
		return engine
	}
	engineA := newCrossEngine(poolA, parked, journalA)
	engineB := newCrossEngine(poolB,
		&consumer.RollupRefresher{DB: consumer.NewRollupDB(poolB)}, journalB)

	// Pre-purge rollups (what loggerd already built).
	skipped, err := parked.inner.RefreshWindow(ctx, at(2, 0, 0), at(4, 0, 0))
	require.NoError(t, err)
	require.False(t, skipped)

	sel, err := NewSelection(orgA, "", Period{From: at(2, 0, 30), To: at(2, 23, 59)},
		[]Family{FamilyRequestLogs}, SelectionFilters{}, previewNow())
	require.NoError(t, err)
	previewer := newIntPreviewer(t, poolA)
	report, err := previewer.Report(ctx, PreviewRequest{Op: OpPurge, Selection: sel, Caller: adminCaller()})
	require.NoError(t, err)
	job, err := engineA.Enqueue(ctx, EnqueueRequest{
		OrgID: orgA, Op: OpPurge, Selection: sel,
		PresentedDigest: report.SelectionDigest, Confirmation: report.SelectionDigest,
		IdempotencyKey: purgeJobKey("crosspool"),
		Actor:          JobActor{Author: "u-admin-1"}, Caller: adminCaller(),
	})
	require.NoError(t, err)

	// Worker A parks inside its first hook window; its lease expires.
	doneA := make(chan error, 1)
	go func() {
		_, err := engineA.ExecuteNext(ctx, "worker-a")
		doneA <- err
	}()
	<-parked.entered
	require.EqualValues(t, 1, parked.calls.Load(), "worker A is inside the first window")
	clock.Advance(2 * time.Minute)
	recovered, err := shared.RecoverExpiredLeases(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, recovered)

	// A's lease is gone: its next checkpoint renewal stops it silently and
	// its pass ENDS — the release func runs on A's pooled connection.
	close(parked.park)
	require.NoError(t, <-doneA)

	// THE LAW: the job-scoped lock is free server-side, even though A's
	// connection went back to pool A's idle set.
	require.Zero(t, passLockHolder(t, ctx, poolB, job.ID),
		"A's pass ended — the session advisory lock must be released, not pooled")

	// Worker B on the other pool re-drives the job through the hook:
	// completing (not deferring) proves the release.
	claimed, err := engineB.ExecuteNext(ctx, "worker-b")
	require.NoError(t, err)
	require.True(t, claimed)
	stored, err := engineB.Status(ctx, orgA, job.ID)
	require.NoError(t, err)
	require.Equal(t, JobCompleted, stored.Status, stored.LastError)
	assert.Equal(t, 2, stored.Attempts, "A and B each consumed one claim")
	assert.Empty(t, stored.LastError)
	assert.Equal(t, 1, journalB.Count(JournalAction(OpPurge, ActionCompleted)),
		"exactly one completed entry, from the worker that finished the pass")
	assert.Zero(t, journalA.Count(JournalAction(OpPurge, ActionCompleted)))

	// The rollups no longer report the purged rows; the out-of-window
	// bucket survives untouched.
	wantRollupBuckets(t, ctx, poolB, orgA, map[time.Time]int64{at(3, 9, 0): 1})
}
