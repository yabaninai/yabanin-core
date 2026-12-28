package historyops

// ENT-HIST-05 failure modes: the invalidation hook must never let a purge
// report success with stale derived rows. The engine cases run on the
// in-memory harness (no PostgreSQL) because the deletion-then-hook ordering
// and the retry/failure lifecycle are engine seams; the real-wiring path
// (PurgeRunner's hook driving loggerd's refresher after real deletions) is
// pinned by TestPurgeInvalidatesAnalyticsRollups_Integration on the stand.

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
// hook's outcome is scriptable, and every call is counted.
type invalidatingRunner struct {
	*scriptedRunner

	mu         sync.Mutex
	invalidate func() error
	calls      int
}

func (r *invalidatingRunner) InvalidateDerived(_ context.Context, _ *Job) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.invalidate == nil {
		return nil
	}
	return r.invalidate()
}

func (r *invalidatingRunner) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// TestDerivedInvalidationRetriesToVisibleFailure pins the failure law: a
// rollup refresh error AFTER the rows are deleted must not fail-closed
// silently — the job retries the hook and, once attempts are exhausted,
// fails terminally with the stage and cause in LastError, while the already
// confirmed deletions are never re-executed.
func TestDerivedInvalidationRetriesToVisibleFailure(t *testing.T) {
	base := newTestHarness(t, [][]string{{"r1", "r2"}, {"r3"}}, "r1", "r2", "r3")
	runner := &invalidatingRunner{scriptedRunner: base.runner}
	base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
	runner.invalidate = func() error { return errors.New("rollup refresh unavailable") }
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
	assert.Equal(t, 1, runner.callCount())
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
	assert.Equal(t, 3, runner.callCount(), "the hook runs once per attempt")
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
	runner := &invalidatingRunner{scriptedRunner: base.runner}
	base.engine.RegisterRunner(OpArchiveRemoveHot, runner)
	runner.invalidate = func() error {
		return Refuse(RefusalDigestMismatch, "derived world drifted")
	}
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
	assert.Equal(t, 1, runner.callCount())
	assert.Zero(t, base.journal.Count(JournalAction(OpArchiveRemoveHot, ActionCompleted)))
}

// TestDerivedInvalidationOncePerCompletedJob pins the success wiring: the
// hook runs exactly once per job after all batches — never per batch — and
// never on the empty-plan no-op path (nothing deleted, nothing to refresh).
func TestDerivedInvalidationOncePerCompletedJob(t *testing.T) {
	base := newTestHarness(t, [][]string{{"r1"}, {"r2"}, {"r3"}}, "r1", "r2", "r3")
	runner := &invalidatingRunner{scriptedRunner: base.runner}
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
	assert.Equal(t, 1, runner.callCount(), "one invalidation per completed job, not per batch")

	// Empty plan: the no-op completion must not touch the hook at all.
	empty := newTestHarness(t, nil)
	emptyRunner := &invalidatingRunner{scriptedRunner: empty.runner}
	empty.engine.RegisterRunner(OpArchiveRemoveHot, emptyRunner)
	emptyJob := empty.enqueue(t, OpArchiveRemoveHot, "cleanup-inval-empty")
	claimed, err = empty.engine.ExecuteNext(ctx, "worker-a")
	require.NoError(t, err)
	require.True(t, claimed)
	stored, err = empty.store.JobByID(ctx, testOrg, emptyJob.ID)
	require.NoError(t, err)
	assert.Equal(t, JobCompleted, stored.Status)
	assert.Zero(t, emptyRunner.callCount(), "a no-op purge has nothing derived to invalidate")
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

// TestPurgeInvalidationWindowBounds pins the hour arithmetic: the closed
// period [From, To] overlaps the hourly buckets starting at floor(From) and
// floor(To), so the half-open refresh window must be
// [floor(From), floor(To)+1h) — wide enough for a To on the hour boundary
// (rows AT To belong to the closed period) and no wider.
func TestPurgeInvalidationWindowBounds(t *testing.T) {
	cases := []struct {
		name       string
		from, to   time.Time
		wantFrom   time.Time
		wantToExcl time.Time
	}{
		{
			name:       "off-hour bounds",
			from:       time.Date(2026, 3, 2, 0, 30, 0, 0, time.UTC),
			to:         time.Date(2026, 3, 2, 23, 59, 0, 0, time.UTC),
			wantFrom:   time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC),
			wantToExcl: time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC),
		},
		{
			name:       "To exactly on the hour keeps its bucket",
			from:       time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC),
			to:         time.Date(2026, 3, 2, 11, 0, 0, 0, time.UTC),
			wantFrom:   time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC),
			wantToExcl: time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeRefresher{}
			r := &PurgeRunner{rollups: fake}
			job := &Job{Selection: Selection{Period: Period{From: tc.from, To: tc.to}}}
			require.NoError(t, r.InvalidateDerived(context.Background(), job))
			require.Len(t, fake.windows, 1)
			assert.Equal(t, tc.wantFrom, fake.windows[0][0])
			assert.Equal(t, tc.wantToExcl, fake.windows[0][1])
		})
	}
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

	job := &Job{Selection: Selection{Period: Period{
		From: time.Date(2026, 3, 2, 0, 30, 0, 0, time.UTC),
		To:   time.Date(2026, 3, 2, 23, 59, 0, 0, time.UTC),
	}}}

	t.Run("persistent contention fails visibly", func(t *testing.T) {
		fake := &fakeRefresher{behavior: func(int) (bool, error) { return true, nil }}
		r := &PurgeRunner{rollups: fake}
		err := r.InvalidateDerived(context.Background(), job)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "advisory lock still held")
		assert.Equal(t, rollupSkipRetries+1, len(fake.windows),
			"one refresh attempt per budgeted retry, then the error")
	})

	t.Run("one transient skip absorbs", func(t *testing.T) {
		calls := 0
		fake := &fakeRefresher{behavior: func(int) (bool, error) {
			calls++
			return calls == 1, nil // skip once, then the lock is free
		}}
		r := &PurgeRunner{rollups: fake}
		require.NoError(t, r.InvalidateDerived(context.Background(), job))
		assert.Equal(t, 2, len(fake.windows))
	})

	t.Run("refresh error surfaces", func(t *testing.T) {
		fake := &fakeRefresher{behavior: func(int) (bool, error) {
			return false, errors.New("rebuild failed")
		}}
		r := &PurgeRunner{rollups: fake}
		err := r.InvalidateDerived(context.Background(), job)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "purge rollup refresh")
		assert.Contains(t, err.Error(), "rebuild failed")
		assert.Equal(t, 1, len(fake.windows), "no retry after a hard refresh error")
	})
}
