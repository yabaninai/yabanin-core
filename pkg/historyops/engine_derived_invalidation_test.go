package historyops

// Derived-invalidation failure modes: the hook must never let a purge report
// success (or cancel) with stale derived rows, a deferral or a lost lease
// must stand down without store mutations (recovery re-drives), and the
// hook's work must be bounded so it can no longer outlive LeaseTTL. The
// engine cases run on the in-memory harness (no PostgreSQL) because the
// deletion-then-hook ordering, the lease/deferral lifecycle and the
// retry/failure paths are engine seams; the real-wiring path (PurgeRunner's
// job-scoped advisory lock driving loggerd's refresher after real deletions)
// is pinned by the purge rollup integration tests on the stand.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// invalidatingRunner adds a DerivedInvalidator to the scripted runner: the
// hook's windows and per-window outcome are scriptable, every call is
// counted, and hookHeld models the job-scoped advisory lock another worker's
// hook would hold (BeginDerived must then defer).
type invalidatingRunner struct {
	*scriptedRunner

	// Scripted hook behavior (nil fields = success defaults).
	beginErr     error          // BeginDerived hard error (not deferral)
	hookErr      error          // per-window InvalidateDerived error
	windows      [][2]time.Time // windows BeginDerived hands out (nil → one synthetic window)
	beforeWindow func()         // runs before the first window refresh, then disarms

	// Park support: the first window refresh blocks until park is closed.
	park     chan struct{}
	entered  chan struct{}
	parkOnce sync.Once

	mu          sync.Mutex
	beginCalls  int
	windowCalls int
	hookHeld    bool // models the job-scoped advisory lock
}

func newInvalidatingRunner(scripted *scriptedRunner) *invalidatingRunner {
	return &invalidatingRunner{scriptedRunner: scripted}
}

func (r *invalidatingRunner) BeginDerived(_ context.Context, _ *Job) ([][2]time.Time, func(), error) {
	r.mu.Lock()
	r.beginCalls++
	defer r.mu.Unlock()
	if r.beginErr != nil {
		return nil, nil, r.beginErr
	}
	if r.hookHeld {
		return nil, nil, ErrDerivedDeferred
	}
	r.hookHeld = true
	windows := r.windows
	if len(windows) == 0 {
		windows = [][2]time.Time{{{}, {}}}
	}
	handed := append([][2]time.Time(nil), windows...)
	return handed, func() {
		r.mu.Lock()
		r.hookHeld = false
		r.mu.Unlock()
	}, nil
}

func (r *invalidatingRunner) InvalidateDerived(ctx context.Context, _ *Job, from, to time.Time) error {
	_ = ctx
	_ = from
	_ = to
	r.mu.Lock()
	r.windowCalls++
	fn := r.beforeWindow
	r.beforeWindow = nil // a scripted slow/parking window happens once
	r.mu.Unlock()
	if fn != nil {
		fn()
	}
	if r.park != nil {
		r.parkOnce.Do(func() { close(r.entered) })
		<-r.park
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hookErr
}

func (r *invalidatingRunner) beginCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.beginCalls
}

func (r *invalidatingRunner) windowCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.windowCalls
}

// cancelOnReloadStore requests a cancel ahead of the engine's first
// pre-batch reload, so the reload observes CancelRequested before batch 0
// runs and the cancel finalizes with zero confirmed rows.
type cancelOnReloadStore struct {
	JobStore
	t     *testing.T
	orgID string
	jobID string
	now   func() time.Time

	mu    sync.Mutex
	fired bool
}

func (s *cancelOnReloadStore) JobByID(ctx context.Context, orgID, jobID string) (*Job, error) {
	s.mu.Lock()
	fire := !s.fired
	s.fired = true
	s.mu.Unlock()
	if fire {
		require.NoError(s.t, s.RequestCancel(ctx, s.orgID, s.jobID, s.now()))
	}
	return s.JobStore.JobByID(ctx, orgID, jobID)
}

// TestDerivedInvalidationRetriesToVisibleFailure pins the failure law: a
// rollup refresh error AFTER the rows are deleted must not fail-closed
// silently — the job retries the hook and, once attempts are exhausted,
// fails terminally with the stage and cause in LastError, while the already
// confirmed deletions are never re-executed.
func TestDerivedInvalidationRetriesToVisibleFailure(t *testing.T) {
	base := newTestHarness(t, [][]string{{"r1", "r2"}, {"r3"}}, "r1", "r2", "r3")
	runner := newInvalidatingRunner(base.runner)
	base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
	runner.hookErr = errors.New("rollup refresh unavailable")
	ctx := context.Background()

	job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-inval-fail")

	// Attempt 1: both batches confirm (effects applied exactly once), the
	// hook fails, the job returns to pending for a visible retry.
	claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
	require.NoError(t, err)
	require.True(t, claimed)
	stored, err := base.store.JobByID(ctx, testOrg, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobPending, stored.Status, "hook failure is transient, not terminal")
	assert.Equal(t, "derived invalidation: rollup refresh unavailable", stored.LastError)
	assert.Equal(t, 1, runner.beginCount())
	assert.Equal(t, 1, runner.windowCount())
	_, applied, exec := runner.snapshot()
	for _, id := range []string{"r1", "r2", "r3"} {
		assert.Equal(t, 1, applied[id], "confirmed deletions persist across the hook retry")
	}
	assert.Equal(t, 1, exec[0], "batch 0 executed once")
	assert.Equal(t, 1, exec[1], "batch 1 executed once — no re-execution after the hook failure")

	// Attempts 2 and 3: backoff passes, the hook fails again, retries are
	// exhausted → terminal failure. The deletion count never grows.
	for attempt := 2; attempt <= 3; attempt++ {
		base.clock.Advance(time.Minute)
		claimed, err = base.engine.ExecuteNext(ctx, "worker-a")
		require.NoError(t, err)
		require.True(t, claimed)
	}
	stored, err = base.store.JobByID(ctx, testOrg, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobFailed, stored.Status)
	assert.Equal(t, 3, stored.Attempts)
	assert.Equal(t, 3, runner.beginCount(), "the hook is claimed once per attempt")
	assert.Equal(t, 3, runner.windowCount(), "one window per attempt")
	assert.Equal(t, "derived invalidation: rollup refresh unavailable", stored.LastError,
		"the failure must name the invalidation stage and cause")
	_, applied, _ = runner.snapshot()
	for _, id := range []string{"r1", "r2", "r3"} {
		assert.Equal(t, 1, applied[id], "deletions still applied exactly once after the visible failure")
	}
	assert.Zero(t, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCompleted)),
		"no completed entry while the derived refresh failed")
}

// TestDerivedInvalidationRefusalFailsClosed pins the refusal branch: a
// refusal from the hook is terminal on the first occurrence — no retry.
func TestDerivedInvalidationRefusalFailsClosed(t *testing.T) {
	base := newTestHarness(t, [][]string{{"r1"}}, "r1")
	runner := newInvalidatingRunner(base.runner)
	base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
	runner.hookErr = Refuse(RefusalDigestMismatch, "derived world drifted")
	ctx := context.Background()

	job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-inval-refusal")
	claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
	require.NoError(t, err)
	require.True(t, claimed)

	stored, err := base.store.JobByID(ctx, testOrg, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobFailed, stored.Status)
	assert.Equal(t, 1, stored.Attempts, "refusal consumed exactly one attempt, no retry")
	assert.Contains(t, stored.LastError, "derived world drifted", "the refusal cause is visible")
	assert.Equal(t, 1, runner.beginCount())
	assert.Zero(t, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCompleted)))
}

// TestDerivedInvalidationOncePerCompletedJob pins the success wiring: the
// hook runs exactly once per job after all batches — never per batch — and
// never on the empty-plan no-op path (nothing deleted, nothing to refresh).
func TestDerivedInvalidationOncePerCompletedJob(t *testing.T) {
	base := newTestHarness(t, [][]string{{"r1"}, {"r2"}, {"r3"}}, "r1", "r2", "r3")
	runner := newInvalidatingRunner(base.runner)
	base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
	ctx := context.Background()

	job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-inval-ok")
	// One ExecuteNext drives every batch to completion (or the first error).
	claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
	require.NoError(t, err)
	require.True(t, claimed)
	stored, err := base.store.JobByID(ctx, testOrg, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobCompleted, stored.Status)
	assert.Equal(t, 1, runner.beginCount(), "one invalidation pass per completed job, not per batch")
	assert.Equal(t, 1, runner.windowCount(), "one window refresh per pass")
	assert.EqualValues(t, 3, stored.Confirmed[FamilyRequestLogs],
		"the hook's lease renewals must re-persist the accumulated counts, not roll them back to a stale reload")

	// Empty plan: the no-op completion must not touch the hook at all.
	empty := newTestHarness(t, nil)
	emptyRunner := newInvalidatingRunner(empty.runner)
	empty.engine.RegisterRunner(OpArchiveRemoveHot, emptyRunner)
	emptyJob := empty.enqueue(t, OpArchiveRemoveHot, "cleanup-inval-empty")
	claimed, err = empty.engine.ExecuteNext(ctx, "worker-a")
	require.NoError(t, err)
	require.True(t, claimed)
	stored, err = empty.store.JobByID(ctx, testOrg, emptyJob.ID)
	require.NoError(t, err)
	assert.Equal(t, JobCompleted, stored.Status)
	assert.Zero(t, emptyRunner.beginCount(), "a no-op purge has nothing derived to invalidate")
	assert.Zero(t, emptyRunner.windowCount())
}

// TestDerivedInvalidationDeferralStandsDown pins the deferred branch: when
// this job's hook is already running elsewhere (the job-scoped advisory lock
// is held), the worker returns WITHOUT any store mutation — no finalize, no
// retry state change — and a later recovery re-drives the job.
// TestDerivedInvalidationDeferralIsRecorded pins the stand-down visibility:
// a deferral is not a silent no-op — the engine records the cause on the job
// (LastError) and releases it for a bounded retry instead of finalizing, on
// both the completed and the canceled finalize path. The deletion itself is
// never re-run and no terminal entry is written while attempts remain.
func TestDerivedInvalidationDeferralIsRecorded(t *testing.T) {
	t.Run("completed path", func(t *testing.T) {
		base := newTestHarness(t, [][]string{{"r1"}}, "r1")
		runner := newInvalidatingRunner(base.runner)
		base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
		runner.mu.Lock()
		runner.hookHeld = true // another worker's hook for THIS job holds the pass
		runner.mu.Unlock()
		ctx := context.Background()

		job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-inval-defer")
		claimed, err := base.engine.ExecuteNext(ctx, "worker-b")
		require.NoError(t, err)
		require.True(t, claimed)

		stored, err := base.store.JobByID(ctx, testOrg, job.ID)
		require.NoError(t, err)
		assert.Equal(t, JobPending, stored.Status,
			"the deferral releases the job for a bounded retry")
		assert.Contains(t, stored.LastError,
			"derived invalidation deferred: another worker holds the pass")
		assert.Zero(t, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCompleted)))
		assert.Equal(t, 1, runner.beginCount())
		assert.Zero(t, runner.windowCount(), "the deferred worker never refreshes")
	})

	t.Run("canceled path", func(t *testing.T) {
		base := newTestHarness(t, [][]string{{"r1", "r2"}, {"r3"}, {"r4"}}, "r1", "r2", "r3", "r4")
		runner := newInvalidatingRunner(base.runner)
		base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
		runner.mu.Lock()
		runner.hookHeld = true
		runner.mu.Unlock()
		// The cancel request must be visible to a PRE-batch reload: fire it
		// before batch 1, so the reload before batch 2 finalizes the cancel.
		runner.beforeBatch = func(job *Job, idx int) {
			if idx == 1 {
				_ = base.store.RequestCancel(context.Background(), testOrg, job.ID, base.clock.Now())
			}
		}
		ctx := context.Background()

		job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-inval-cancel-defer")
		claimed, err := base.engine.ExecuteNext(ctx, "worker-b")
		require.NoError(t, err)
		require.True(t, claimed)

		stored, err := base.store.JobByID(ctx, testOrg, job.ID)
		require.NoError(t, err)
		assert.Equal(t, JobPending, stored.Status,
			"the cancel finalize also releases on a deferral")
		assert.Contains(t, stored.LastError,
			"derived invalidation deferred: another worker holds the pass")
		assert.False(t, stored.CancelRequested.IsZero())
		assert.Zero(t, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCanceled)),
			"no canceled entry while the deferrals have attempts left")
		assert.Zero(t, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCompleted)))
	})
}

// TestDerivedInvalidationDeferralExhaustsAttempts pins the bound: a pass
// lock held across every claim drives the job to a terminal failure naming
// the deferral cause after MaxAttempts deferrals — a hook stuck on another
// process can no longer spin claim→defer forever with nothing observable.
func TestDerivedInvalidationDeferralExhaustsAttempts(t *testing.T) {
	base := newTestHarness(t, [][]string{{"r1"}}, "r1")
	runner := newInvalidatingRunner(base.runner)
	base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
	runner.mu.Lock()
	runner.hookHeld = true // the pass stays held for every attempt
	runner.mu.Unlock()
	ctx := context.Background()

	job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-inval-defer-bound")
	// MaxAttempts is 3: the first two deferrals stay retries, each visibly
	// recorded on the job.
	for attempt := 1; attempt <= 2; attempt++ {
		claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
		require.NoError(t, err)
		require.True(t, claimed, "attempt %d", attempt)
		stored, err := base.store.JobByID(ctx, testOrg, job.ID)
		require.NoError(t, err)
		assert.Equal(t, JobPending, stored.Status,
			"deferral %d is a retry, not a finalize", attempt)
		assert.Contains(t, stored.LastError,
			"derived invalidation deferred: another worker holds the pass")
		base.clock.Advance(base.engine.cfg.Interval) // make the retry claimable
	}

	// Third claim: the attempts are exhausted — terminal failure naming the
	// cause, with the deletion still applied exactly once.
	claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
	require.NoError(t, err)
	require.True(t, claimed)
	stored, err := base.store.JobByID(ctx, testOrg, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobFailed, stored.Status)
	assert.Contains(t, stored.LastError,
		"derived invalidation deferred: another worker holds the pass")
	assert.Zero(t, runner.windowCount(), "a deferred pass never refreshes")
	_, applied, _ := runner.snapshot()
	assert.Equal(t, 1, applied["r1"], "the deletion is never re-run")
	assert.Zero(t, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCompleted)))
}

// TestDerivedInvalidationDeferralCancelStillFinalizes pins the cancel law on
// a stuck pass lock: the deferrals count against MaxAttempts and the
// exhausted job finalizes CANCELED with the deferral as its visible cause —
// the operator's cancel wins, exactly like a hook failure does.
func TestDerivedInvalidationDeferralCancelStillFinalizes(t *testing.T) {
	base := newTestHarness(t, [][]string{{"r1", "r2"}, {"r3"}, {"r4"}}, "r1", "r2", "r3", "r4")
	runner := newInvalidatingRunner(base.runner)
	base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
	runner.mu.Lock()
	runner.hookHeld = true // the pass stays held for every attempt
	runner.mu.Unlock()
	runner.beforeBatch = func(job *Job, idx int) {
		if idx == 1 {
			_ = base.store.RequestCancel(context.Background(), testOrg, job.ID, base.clock.Now())
		}
	}
	ctx := context.Background()

	job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-inval-cancel-bound")
	// Claim 1: batches 0 and 1 confirm, the reload before batch 2 finalizes
	// the cancel — the hook defers and the job returns to pending.
	claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
	require.NoError(t, err)
	require.True(t, claimed)
	stored, err := base.store.JobByID(ctx, testOrg, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobPending, stored.Status,
		"the first cancel deferral is a retry, not a finalize")
	assert.Contains(t, stored.LastError,
		"derived invalidation deferred: another worker holds the pass")
	base.clock.Advance(base.engine.cfg.Interval)

	// Claim 2 re-drives the cancel handling and defers again; claim 3
	// exhausts MaxAttempts and finalizes the cancel.
	for attempt := 2; attempt <= 3; attempt++ {
		claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
		require.NoError(t, err)
		require.True(t, claimed, "attempt %d", attempt)
		if attempt < 3 {
			base.clock.Advance(base.engine.cfg.Interval)
		}
	}
	stored, err = base.store.JobByID(ctx, testOrg, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobCanceled, stored.Status,
		"the operator's cancel wins once the deferrals exhaust")
	assert.Contains(t, stored.LastError,
		"canceled by org-admin; derived invalidation deferred: another worker holds the pass")
	assert.EqualValues(t, 3, stored.Confirmed[FamilyRequestLogs])
	assert.Zero(t, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCompleted)))
	assert.Equal(t, 1, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCanceled)))
}

// TestDerivedInvalidationOnCanceledJob pins the cancel law: a cancel only
// stops REMAINING batches — the confirmed deletions are final, so the hook
// still runs exactly once for them before the terminal canceled write. With
// nothing confirmed the hook never runs. A hook failure surfaces on the
// canceled job instead of retrying it.
func TestDerivedInvalidationOnCanceledJob(t *testing.T) {
	t.Run("confirmed rows are invalidated exactly once", func(t *testing.T) {
		base := newTestHarness(t, [][]string{{"r1", "r2"}, {"r3"}, {"r4"}}, "r1", "r2", "r3", "r4")
		runner := newInvalidatingRunner(base.runner)
		base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
		// The cancel request must be visible to a PRE-batch reload: fire it
		// before batch 1 (so batch 1 confirms), the reload before batch 2
		// then stops the REMAINING batch and finalizes the cancel.
		runner.beforeBatch = func(job *Job, idx int) {
			if idx == 1 {
				_ = base.store.RequestCancel(context.Background(), testOrg, job.ID, base.clock.Now())
			}
		}
		ctx := context.Background()

		job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-cancel-inval")
		claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
		require.NoError(t, err)
		require.True(t, claimed)

		stored, err := base.store.JobByID(ctx, testOrg, job.ID)
		require.NoError(t, err)
		assert.Equal(t, JobCanceled, stored.Status)
		assert.Equal(t, int64(3), stored.Confirmed.Total(), "batches 0-1's confirmed deletions are final")
		assert.Equal(t, 1, runner.beginCount(), "one invalidation pass for the confirmed rows")
		assert.Equal(t, 1, runner.windowCount(), "invalidation runs exactly once")
		assert.Equal(t, "canceled by org-admin", stored.LastError)
		assert.Equal(t, 1, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCanceled)))
		assert.Zero(t, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCompleted)))
		_, applied, exec := runner.snapshot()
		for _, id := range []string{"r1", "r2", "r3"} {
			assert.Equal(t, 1, applied[id], "confirmed deletions persisted")
		}
		assert.Zero(t, exec[2], "batch 2 (canceled) never ran")
	})

	t.Run("hook failure surfaces on the canceled job", func(t *testing.T) {
		base := newTestHarness(t, [][]string{{"r1"}, {"r2"}, {"r3"}}, "r1", "r2", "r3")
		runner := newInvalidatingRunner(base.runner)
		base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
		runner.hookErr = errors.New("rollup refresh unavailable")
		runner.beforeBatch = func(job *Job, idx int) {
			if idx == 1 {
				_ = base.store.RequestCancel(context.Background(), testOrg, job.ID, base.clock.Now())
			}
		}
		ctx := context.Background()

		job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-cancel-inval-fail")
		claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
		require.NoError(t, err)
		require.True(t, claimed)

		stored, err := base.store.JobByID(ctx, testOrg, job.ID)
		require.NoError(t, err)
		assert.Equal(t, JobCanceled, stored.Status,
			"the operator's cancel wins — no retry of a canceled job")
		assert.Equal(t, 1, stored.Attempts)
		assert.Equal(t, "canceled by org-admin; derived invalidation: rollup refresh unavailable",
			stored.LastError, "the invalidation cause stays visible on the canceled job")
		assert.Zero(t, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCompleted)))
	})

	t.Run("nothing confirmed never touches the hook", func(t *testing.T) {
		base := newTestHarness(t, [][]string{{"r1"}, {"r2"}}, "r1", "r2")
		runner := newInvalidatingRunner(base.runner)
		base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
		// Cancel must be visible at the FIRST pre-batch reload: the wrapper
		// fires the request ahead of the reload itself.
		wrapped := &cancelOnReloadStore{JobStore: base.store, t: t, orgID: testOrg, now: base.clock.Now}
		base.engine.store = wrapped
		ctx := context.Background()

		job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-cancel-zero")
		wrapped.jobID = job.ID
		claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
		require.NoError(t, err)
		require.True(t, claimed)

		stored, err := base.store.JobByID(ctx, testOrg, job.ID)
		require.NoError(t, err)
		assert.Equal(t, JobCanceled, stored.Status)
		assert.Zero(t, stored.Confirmed.Total())
		assert.Zero(t, runner.beginCount(), "nothing deleted — nothing to invalidate")
	})
}

// TestDerivedInvalidationRenewsLeaseBetweenWindows pins the heartbeat: the
// engine renews the lease after every window, so a hook slower than LeaseTTL
// in TOTAL still completes when each window is bounded. Three 20s windows
// span 60s against a 30s TTL — without inter-window renewal the lease would
// lapse mid-hook and the job could never complete.
func TestDerivedInvalidationRenewsLeaseBetweenWindows(t *testing.T) {
	base := newTestHarness(t, [][]string{{"r1"}}, "r1")
	runner := newInvalidatingRunner(base.runner)
	base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
	runner.windows = threeHourlyWindows()
	runner.beforeWindow = func() { base.clock.Advance(20 * time.Second) }
	ctx := context.Background()

	job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-inval-heartbeat")
	claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
	require.NoError(t, err)
	require.True(t, claimed)

	stored, err := base.store.JobByID(ctx, testOrg, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobCompleted, stored.Status,
		"each window renewed the lease — 60s of hook work fits a 30s TTL")
	assert.Equal(t, 3, runner.windowCount(), "all three windows refreshed")
}

// TestDerivedInvalidationLeaseLostMidHookStops pins the lost-lease branch:
// when a window outlives the lease and another worker takes over, this
// worker's checkpoint renewal fails ErrLeaseLost and it stops WITHOUT any
// store mutation — no finalize, no error write against the new owner. The
// new owner re-drives the job and completes it.
func TestDerivedInvalidationLeaseLostMidHookStops(t *testing.T) {
	base := newTestHarness(t, [][]string{{"r1"}}, "r1")
	runner := newInvalidatingRunner(base.runner)
	base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
	runner.windows = threeHourlyWindows()
	runner.beforeWindow = func() { base.clock.Advance(60 * time.Second) } // past the 30s TTL
	ctx := context.Background()

	job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-inval-lease-lost")
	claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
	require.NoError(t, err)
	require.True(t, claimed)

	stored, err := base.store.JobByID(ctx, testOrg, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobProcessing, stored.Status, "a stale worker never finalizes")
	assert.Empty(t, stored.LastError, "the stop is silent — the new owner re-drives")
	assert.Equal(t, 1, runner.windowCount(), "the hook stopped after the first window")
	assert.Zero(t, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCompleted)))

	// Recovery hands the job to a second worker, whose hook completes it.
	_, err = base.store.RecoverExpiredLeases(ctx)
	require.NoError(t, err)
	base.clock.Advance(time.Minute)
	claimed, err = base.engine.ExecuteNext(ctx, "worker-b")
	require.NoError(t, err)
	require.True(t, claimed)
	stored, err = base.store.JobByID(ctx, testOrg, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobCompleted, stored.Status, "the new owner completes the purge")
	assert.Equal(t, 2, runner.beginCount(), "one pass per worker")
	assert.Equal(t, 4, runner.windowCount(), "the takeover re-runs every window (idempotent rebuild)")
}

// TestDerivedInvalidationTakeoverDefersThenCompletes drives the full E2
// takeover scenario: worker A parks inside its hook past LeaseTTL, worker B
// takes over, finds A's pass still claimed and DEFERS (stands down) instead
// of failing on the lock, then worker C re-drives the job to completion.
func TestDerivedInvalidationTakeoverDefersThenCompletes(t *testing.T) {
	base := newTestHarness(t, [][]string{{"r1"}}, "r1")
	runner := newInvalidatingRunner(base.runner)
	base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
	runner.windows = threeHourlyWindows()
	runner.park = make(chan struct{})
	runner.entered = make(chan struct{})
	ctx := context.Background()

	job := base.enqueue(t, OpArchiveRemoveHot, "cleanup-inval-takeover")

	doneA := make(chan bool, 1)
	go func() {
		claimed, err := base.engine.ExecuteNext(ctx, "worker-a")
		doneA <- claimed
		if err != nil {
			t.Errorf("worker-a: %v", err)
		}
	}()
	<-runner.entered // worker A is inside its hook window

	// A's lease expires; recovery requeues; B claims and hits A's pass lock.
	base.clock.Advance(31 * time.Second)
	recovered, err := base.store.RecoverExpiredLeases(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, recovered)
	doneB := make(chan bool, 1)
	go func() {
		claimed, err := base.engine.ExecuteNext(ctx, "worker-b")
		doneB <- claimed
		if err != nil {
			t.Errorf("worker-b: %v", err)
		}
	}()
	require.Eventually(t, func() bool {
		return runner.beginCount() == 2 // A claimed the pass, B deferred
	}, 5*time.Second, 5*time.Millisecond, "worker-b must defer on A's pass lock")
	require.Eventually(t, func() bool {
		stored, err := base.store.JobByID(ctx, testOrg, job.ID)
		return err == nil && stored.Status == JobPending
	}, 5*time.Second, 5*time.Millisecond,
		"B's deferral must be recorded and the job released for retry")
	stored, err := base.store.JobByID(ctx, testOrg, job.ID)
	require.NoError(t, err)
	assert.Contains(t, stored.LastError,
		"derived invalidation deferred: another worker holds the pass")

	// A's window finishes; A's lease renewal now fails (B owns the job) and
	// A stops. A's release frees the job-scoped pass lock.
	close(runner.park)
	<-doneA
	require.Eventually(t, func() bool {
		runner.mu.Lock()
		defer runner.mu.Unlock()
		return !runner.hookHeld
	}, 5*time.Second, 5*time.Millisecond, "A's hook released the pass")

	// B's lease expires (B never renewed it); C re-drives and completes.
	base.clock.Advance(40 * time.Second)
	_, err = base.store.RecoverExpiredLeases(ctx)
	require.NoError(t, err)
	claimed, err := base.engine.ExecuteNext(ctx, "worker-c")
	require.NoError(t, err)
	require.True(t, claimed)
	<-doneB

	stored, err = base.store.JobByID(ctx, testOrg, job.ID)
	require.NoError(t, err)
	assert.Equal(t, JobCompleted, stored.Status, "C completed what B deferred")
	assert.Equal(t, 3, stored.Attempts, "A, B and C each consumed one claim")
	assert.Empty(t, stored.LastError)
	_, applied, _ := runner.snapshot()
	assert.Equal(t, 1, applied["r1"], "the deletion is applied exactly once across the takeover")
}

// threeHourlyWindows hands the fake hook three synthetic one-hour windows.
func threeHourlyWindows() [][2]time.Time {
	base := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	out := make([][2]time.Time, 0, 3)
	for i := 0; i < 3; i++ {
		out = append(out, [2]time.Time{base.Add(time.Duration(i) * time.Hour), base.Add(time.Duration(i+1) * time.Hour)})
	}
	return out
}

// fakeRefresher scripts the DerivedRefresher seam: per-call behavior plus
// the windows it was asked to refresh.
type fakeRefresher struct {
	mu       sync.Mutex
	behavior func(call int) (skipped bool, err error)
	windows  [][2]time.Time
}

func (f *fakeRefresher) RefreshWindow(_ context.Context, from, to time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.windows = append(f.windows, [2]time.Time{from, to})
	if f.behavior == nil {
		return false, nil
	}
	return f.behavior(len(f.windows))
}

// TestDerivedInvalidationWindowBounds pins the hour arithmetic: the closed
// period [From, To] overlaps the hourly buckets starting at floor(From) and
// floor(To), so the refresh spans [floor(From), floor(To)+1h) sliced into
// one-hour windows — wide enough for a To on the hour boundary (rows AT To
// belong to the closed period) and no wider.
func TestDerivedInvalidationWindowBounds(t *testing.T) {
	t.Run("off-hour bounds slice into hourly windows", func(t *testing.T) {
		windows := derivedWindows(Period{
			From: time.Date(2026, 3, 2, 0, 30, 0, 0, time.UTC),
			To:   time.Date(2026, 3, 2, 23, 59, 0, 0, time.UTC),
		})
		require.Len(t, windows, 24)
		assert.Equal(t, time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC), windows[0][0])
		assert.Equal(t, time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC), windows[23][1])
		for i, w := range windows {
			assert.Equal(t, w[0].Add(time.Hour), w[1], "window %d is one hour", i)
			if i > 0 {
				assert.Equal(t, windows[i-1][1], w[0], "windows tile without gaps")
			}
		}
	})

	t.Run("To exactly on the hour keeps its bucket", func(t *testing.T) {
		windows := derivedWindows(Period{
			From: time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC),
			To:   time.Date(2026, 3, 2, 11, 0, 0, 0, time.UTC),
		})
		require.Len(t, windows, 2)
		assert.Equal(t, time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC), windows[0][0])
		assert.Equal(t, time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC), windows[1][1])
	})

	t.Run("multi-day period slices every hour", func(t *testing.T) {
		windows := derivedWindows(Period{
			From: time.Date(2026, 3, 1, 23, 30, 0, 0, time.UTC),
			To:   time.Date(2026, 3, 3, 0, 15, 0, 0, time.UTC),
		})
		require.Len(t, windows, 26)
		assert.Equal(t, time.Date(2026, 3, 1, 23, 0, 0, 0, time.UTC), windows[0][0])
		assert.Equal(t, time.Date(2026, 3, 3, 1, 0, 0, 0, time.UTC), windows[25][1])
	})
}

// TestPurgeInvalidationLockContention pins the skipped handling: a refresher
// that keeps reporting skipped (another replica holds the advisory lock)
// must exhaust the bounded budget and then return an error — never a silent
// success — while one transient skip absorbs cleanly.
func TestPurgeInvalidationLockContention(t *testing.T) {
	oldDelay := rollupSkipDelay
	rollupSkipDelay = 0
	t.Cleanup(func() { rollupSkipDelay = oldDelay })
	oldRetries := rollupSkipRetries
	t.Cleanup(func() { rollupSkipRetries = oldRetries })

	job := &Job{ID: "job-hook"}
	from := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)

	t.Run("persistent contention fails visibly", func(t *testing.T) {
		fake := &fakeRefresher{behavior: func(int) (bool, error) { return true, nil }}
		r := &PurgeRunner{rollups: fake}
		err := r.InvalidateDerived(context.Background(), job, from, to)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "advisory lock still held")
		assert.Len(t, fake.windows, rollupSkipRetries+1,
			"one refresh attempt per budgeted retry, then the error")
	})

	t.Run("one transient skip absorbs", func(t *testing.T) {
		calls := 0
		fake := &fakeRefresher{behavior: func(int) (bool, error) {
			calls++
			return calls == 1, nil // skip once, then the lock is free
		}}
		r := &PurgeRunner{rollups: fake}
		require.NoError(t, r.InvalidateDerived(context.Background(), job, from, to))
		assert.Len(t, fake.windows, 2)
	})

	t.Run("refresh error surfaces", func(t *testing.T) {
		fake := &fakeRefresher{behavior: func(int) (bool, error) {
			return false, errors.New("rebuild failed")
		}}
		r := &PurgeRunner{rollups: fake}
		err := r.InvalidateDerived(context.Background(), job, from, to)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "purge rollup refresh")
		assert.Contains(t, err.Error(), "rebuild failed")
		assert.Len(t, fake.windows, 1, "no retry after a hard refresh error")
	})

	t.Run("nil refresher is a no-op", func(t *testing.T) {
		r := &PurgeRunner{}
		require.NoError(t, r.InvalidateDerived(context.Background(), job, from, to))
		windows, release, err := r.BeginDerived(context.Background(), job)
		require.NoError(t, err)
		require.Empty(t, windows, "no rollup config — no windows to refresh")
		require.NotNil(t, release)
		release()
	})
}
