package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/stretchr/testify/require"
)

// fuzzGuardPackProbeStore answers one scripted durable-row read; the
// runtime probe never writes the row, so a write is a test failure.
type fuzzGuardPackProbeStore struct {
	state   policystore.GuardPackState
	err     error
	reads   atomic.Int64
	onRead  func()
	written atomic.Int64
}

func (s *fuzzGuardPackProbeStore) CompareAndSwap(context.Context, string, string) error {
	s.written.Add(1)
	return errors.New("the runtime probe must not write the durable row")
}

func (s *fuzzGuardPackProbeStore) ActiveGuardPackState(context.Context) (policystore.GuardPackState, error) {
	if s.reads.Add(1) >= 2 && s.onRead != nil {
		s.onRead()
	}
	return s.state, s.err
}

// fuzzSeedGuardPackRuntimeProbe pins the watcher's last-known-good contract:
// an unreadable row or a version that cannot be materialized keeps the
// enforcing hook and the applied version untouched, the built-in chain is
// adopted from an empty row, a row already enforced is not materialized
// again, and Run keeps probing on its interval until the context ends.
func fuzzSeedGuardPackRuntimeProbe(f *fuzzSeedRegistrar) {
	for scenario := range uint8(5) {
		f.Add(scenario, []byte("durable row bytes"))
	}
	f.Fuzz(func(t *testing.T, scenario uint8, _ []byte) {
		t.Helper()
		fuzzGuardPackRuntimeProbe(t, scenario%5)
	})
}

func fuzzGuardPackRuntimeProbe(t *testing.T, scenario uint8) {
	t.Helper()
	cases := []struct {
		name, version, applied, log string
		unreadable                  bool
	}{
		{"store unreadable", "", "", "runtime probe failed", true},
		{"empty durable row", "", coreDurableVersion, "runtime adoption applied", false},
		{"unknown pack version", "pack-unresolvable", "", "runtime adoption failed", false},
		{"row already enforced", coreDurableVersion, coreDurableVersion, "runtime adoption applied", false},
	}
	tc := cases[scenario%4]
	if scenario == 4 {
		fuzzGuardPackProbeRun(t)
		return
	}
	store := &fuzzGuardPackProbeStore{err: errors.New("policy store unavailable")}
	if !tc.unreadable {
		store.err, store.state.ActiveVersion = nil, tc.version
	}
	var logs bytes.Buffer
	watcher := newGuardPackWatcher(store, slog.New(slog.NewTextHandler(&logs, nil)), guardhooks.ModeLog, "", nil, nil)
	enforcing := watcher.currentHook()

	watcher.probeOnce(t.Context())
	adopted := watcher.currentHook()
	require.Equal(t, tc.applied, watcher.appliedVersion(), logs.String())
	require.Contains(t, logs.String(), tc.log)

	// A second probe of the same row changes nothing: the enforced hook is
	// the very one left by the first probe.
	watcher.probeOnce(t.Context())
	require.Same(t, adopted, watcher.currentHook(), "an unchanged row must not be materialized again")
	require.Zero(t, store.written.Load(), "the runtime probe must not write the durable row")
	if tc.applied != "" {
		return
	}
	require.Same(t, enforcing, adopted, "a failed probe must keep the last known-good hook")
	if tc.unreadable {
		require.Contains(t, logs.String(), `reason="policy store unavailable"`)
		return
	}
	require.Contains(t, logs.String(), "requested_version="+tc.version)
}

// fuzzGuardPackProbeRun drives Run on a millisecond interval against a row
// that ends the context on its second read: the first probe runs at once,
// the timer delivers the next one, and the cancelled context returns.
func fuzzGuardPackProbeRun(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := &fuzzGuardPackProbeStore{onRead: cancel}
	watcher := newGuardPackWatcher(store, slog.New(slog.DiscardHandler), guardhooks.ModeLog, "", nil, nil)
	watcher.interval = time.Millisecond

	done := make(chan struct{})
	go func() {
		defer close(done)
		watcher.Run(ctx)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	require.GreaterOrEqual(t, store.reads.Load(), int64(2), "the first probe and one timer probe must both run")
	require.Equal(t, coreDurableVersion, watcher.appliedVersion())
	require.Zero(t, store.written.Load())
}
