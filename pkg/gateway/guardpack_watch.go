package cli

// Each request reads one immutable hook snapshot. Local lifecycle changes
// are visible immediately. Replicas poll durable state and atomically adopt
// a validated pack within two jittered intervals plus load time. During an
// outage they retain the last good hook and retry on recovery.

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/metrics"
)

const (
	// guardPackWatchInterval is the durable-version probe cadence (C2/C4).
	guardPackWatchInterval = 2 * time.Second
	// guardPackWatchJitter de-synchronizes replicas so they do not probe the
	// store in lockstep; it also bounds the contract's jitter term.
	guardPackWatchJitter = 0.2
)

// guardPackWatcher adopts durable guard-pack activations into a running
// replica. It owns the atomic hook snapshot the request path reads and is
// the only runtime mutator of that snapshot (single writer, atomic readers).
type guardPackWatcher struct {
	store       GuardPackPolicyStore
	packRoot    string
	mode        guardhooks.Mode
	builtinMode guardhooks.Mode
	log         *slog.Logger
	interval    time.Duration
	// verifier is the static pack-signature verifier resolved once at
	// startup (nil = no verifier configured): every materialized manifest is
	// decoded under it, so a signed durable pack can only be adopted after
	// its signature verifies on this replica too.
	verifier guardhooks.SignatureVerifier

	// hook is the enforced chain: never nil after construction, swapped
	// atomically by the watcher. Readers load it once per request.
	hook atomic.Pointer[guardhooks.Hook]
	// applied is the durable version identity currently enforced; empty
	// until the first probe materializes the row (the startup hook is
	// trusted for requests in that window — it reflects the row by the
	// startup reconciliation contract).
	applied atomic.Pointer[guardhooks.PackRevision]
}

// newGuardPackWatcher builds the watcher around the startup hook. The
// lifecycle that produced it stays the authority for same-process
// transitions; the watcher only ever replaces the snapshot from the durable
// row (under the same signature verifier the startup used).
func newGuardPackWatcher(store GuardPackPolicyStore, l *slog.Logger, mode guardhooks.Mode, packRoot string, initial *guardhooks.Hook, verifier guardhooks.SignatureVerifier) *guardPackWatcher {
	if initial == nil {
		initial = guardhooks.New(mode)
	}
	w := &guardPackWatcher{
		store:       store,
		packRoot:    packRoot,
		mode:        mode,
		builtinMode: mode,
		log:         l,
		interval:    guardPackWatchInterval,
		verifier:    verifier,
	}
	w.hook.Store(initial)
	return w
}

// currentHook returns the enforced chain (one atomic load per request).
func (w *guardPackWatcher) currentHook() *guardhooks.Hook {
	if w == nil {
		return nil
	}
	return w.hook.Load()
}

// appliedVersion reports the durable version identity currently enforced
// ("" until the first successful probe).
func (w *guardPackWatcher) appliedVersion() string {
	if applied := w.applied.Load(); applied != nil {
		return applied.Version
	}
	return ""
}

// Run probes until ctx is cancelled. The first probe fires immediately so a
// replica that started behind the durable row (or degraded at startup)
// converges right away, then probes continue on the jittered interval.
func (w *guardPackWatcher) Run(ctx context.Context) {
	w.probeOnce(ctx)
	timer := time.NewTimer(w.nextDelay())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			w.probeOnce(ctx)
			timer.Reset(w.nextDelay())
		}
	}
}

// nextDelay returns the interval with ±jitter. The jitter source is
// crypto/rand (gosec G404-clean): nothing here needs a reproducible or
// statistically certified sequence, but a security scanner cannot tell
// jitter from value generation, and one 8-byte read per probe interval is
// free — so the weak-source question never arises.
func (w *guardPackWatcher) nextDelay() time.Duration {
	factor := 1 + guardPackWatchJitter*(2*jitterFloat64()-1)
	return time.Duration(float64(w.interval) * factor)
}

// jitterFloat64 returns a uniform float64 in [0,1) from the
// cryptographically secure source, degenerating to the un-jittered midpoint
// if the OS source is unreadable (jitter is a load-shaping nicety, never a
// correctness input — the contract bounds hold with any constant).
func jitterFloat64() float64 {
	var buf [8]byte
	if _, err := cryptorandRead(buf[:]); err != nil {
		return 0.5
	}
	return float64(binary.LittleEndian.Uint64(buf[:])>>11) / (1 << 53)
}

// probeOnce is one durable-version check (C2/C3/C4). Any failure keeps the
// last known-good hook enforcing and is surfaced with both versions.
func (w *guardPackWatcher) probeOnce(ctx context.Context) {
	state, err := w.store.ActiveGuardPackState(ctx)
	if err != nil {
		metrics.GuardPackWatchFailuresTotal.Inc()
		w.log.Warn("guard pack runtime probe failed — keeping last known-good hook",
			"applied_version", w.appliedVersion(), "reason", err.Error())
		return
	}
	selection := state.Selection()
	if applied := w.applied.Load(); applied != nil && *applied == selection {
		return
	}
	requested := selection.Version
	hook, err := w.materialize(requested)
	if err == nil && selection.ManifestSHA256 != "" && hook.ManifestSHA256() != selection.ManifestSHA256 {
		err = errors.New("guard pack manifest does not match durable revision")
	}
	if err != nil {
		metrics.GuardPackWatchFailuresTotal.Inc()
		w.log.Warn("guard pack runtime adoption failed — keeping last known-good hook",
			"requested_version", requested, "applied_version", w.appliedVersion(),
			"reason", err.Error())
		return
	}
	w.hook.Store(hook)
	w.applied.Store(&selection)
	metrics.GuardPackRuntimeAdoptionsTotal.Inc()
	w.log.Info("guard pack runtime adoption applied",
		"requested_version", requested, "applied_version", requested, "mode", string(w.mode))
}

// materialize builds the hook chain for a durable version identity WITHOUT
// touching lifecycle history and without writing the durable row: "core" is
// the built-in chain (the durable rollback posture), anything else must
// resolve from the pack root and verify — exactly the stateless loader the
// hydration path uses for runtime materialization, under this process's
// pack-signature verifier (a tampered or unverifiable signed pack fails
// here, and probeOnce keeps the last known-good hook enforcing).
func (w *guardPackWatcher) materialize(requested string) (*guardhooks.Hook, error) {
	if requested == coreDurableVersion {
		return guardhooks.New(w.builtinMode), nil
	}
	sources, err := resolveDurableGuardPackSources(w.packRoot, requested, w.verifier)
	if err != nil {
		return nil, err
	}
	return guardhooks.LoadPackHookWithVerifier(w.mode, w.verifier, sources)
}
