package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/stretchr/testify/require"
)

func fuzzGpGapDurable(f *fuzzSeedRegistrar) {
	f.Helper()
	gpGapDispatch(f, gpGapDurableLocal, gpGapDurablePoolAdapter, gpGapDurableReadFailure,
		gpGapDurableStageFailure, gpGapDurableCASFailure, gpGapDurableAdoptsWithoutCAS,
		gpGapDurableRaceAdoptsWinner, gpGapDurableRaceMissingWinner, gpGapDurableRaceCoreWinner,
		gpGapDurableRaceUnreadableWinner, gpGapDurableRaceDamagedWinner, gpGapDurableRaceMismatchedWinner,
		gpGapDurableHydratesPrior, gpGapDurableHydratesCore, gpGapDurableHydrateNoDB,
		gpGapDurableHydrateUnverified, gpGapDurablePriorMissing,
		gpGapDurableIdentityEmpty, gpGapDurableIdentityVersionMismatch, gpGapDurableIdentityDeduplicates,
		gpGapDurableWatcherAdopts)
}

func gpGapDurablePack(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeVersionedPack(t, root, "golden", "1", "GPGOLDEN_[A-Z]+")
	return root
}

func gpGapDurableWinnerStore(active, previous string) *scriptedGuardStore {
	return &scriptedGuardStore{
		state:  policystore.GuardPackState{ActiveVersion: active, PreviousVersion: previous},
		casErr: policystore.ErrGuardPackConflict,
	}
}

func gpGapDurableApply(t *testing.T, lifecycle *guardhooks.PackLifecycle, input string, denied bool) {
	t.Helper()
	out, hits, err := lifecycle.ActiveHook().Apply(input)
	require.Nil(t, out)
	if denied {
		require.ErrorIs(t, err, guardhooks.ErrDenied)
		require.Equal(t, []guardhooks.Hit{{Category: guardhooks.CatSecret, Outcome: guardhooks.OutcomeDeny}}, hits)
		return
	}
	require.NoError(t, err)
	require.Empty(t, hits)
}

func gpGapDurableLocal(t *testing.T, _ string) {
	t.Helper()
	root := gpGapDurablePack(t)
	life, err := ReconcileGuardPackLifecycle(t.Context(), nil, testLogger(), guardhooks.ModeDeny, root, testPackSources(t, root, "golden"), nil)
	require.NoError(t, err)
	require.NotNil(t, life)
	gpGapDurableApply(t, life, "GPGOLDEN_VALUE", true)
	require.NoError(t, life.Rollback(t.Context()))
	gpGapDurableApply(t, life, "GPGOLDEN_VALUE", false)
}

func gpGapDurablePoolAdapter(t *testing.T, _ string) {
	t.Helper()
	// A lazy pool selects the durable adapter without acquiring a connection.
	cfg, err := pgxpool.ParseConfig("postgres://yabanin@127.0.0.1:1/yabanin")
	require.NoError(t, err)
	cfg.MinConns = 0
	cfg.MinIdleConns = 0
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.IsType(t, (*policystore.GuardPolicyCAS)(nil), guardPackPolicyFor(pool))
	require.Zero(t, pool.Stat().TotalConns())
}

func gpGapDurableReadFailure(t *testing.T, _ string) {
	t.Helper()
	root := gpGapDurablePack(t)
	down := errors.New("store unavailable")
	store := &scriptedGuardStore{readErr: down}
	life, err := reconcileForTest(t, store, root, "golden")
	require.ErrorIs(t, err, down)
	require.ErrorContains(t, err, "read durable guard pack state")
	require.Nil(t, life)
	require.Empty(t, store.casCalls())
}

func gpGapDurableStageFailure(t *testing.T, _ string) {
	t.Helper()
	root := gpGapDurablePack(t)
	sources := testPackSources(t, root, "golden")
	require.NoError(t, os.Remove(filepath.Join(root, "golden", "detector.json")))
	store := &scriptedGuardStore{}
	life, err := reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, root, sources, nil, config.GuardPackStartupEnv)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Nil(t, life)
	require.Empty(t, store.casCalls())
}

func gpGapDurableCASFailure(t *testing.T, _ string) {
	t.Helper()
	root := gpGapDurablePack(t)
	down := errors.New("activation store offline")
	store := &scriptedGuardStore{casErr: down}
	life, err := reconcileForTest(t, store, root, "golden")
	require.ErrorIs(t, err, down)
	require.Nil(t, life)
	require.Equal(t, []string{"core->golden@1"}, store.casCalls())
	require.Equal(t, policystore.GuardPackState{}, store.state)
}

func gpGapDurableAdoptsWithoutCAS(t *testing.T, _ string) {
	t.Helper()
	root := gpGapDurablePack(t)
	store := &scriptedGuardStore{state: policystore.GuardPackState{ActiveVersion: "golden@1", PreviousVersion: "core"}}
	life, err := reconcileForTest(t, store, root, "golden")
	require.NoError(t, err)
	require.Empty(t, store.casCalls())
	gpGapGuardIsolateMetrics(t)
	gw := guardHookGateway(t, life, testLogger())
	body := []byte(`{"input":"GPGOLDEN_VALUE"}`)
	_, err = gw.applyEgressGuards(body)
	require.ErrorIs(t, err, guardhooks.ErrDenied)
	require.NoError(t, life.Rollback(t.Context()))
	out, err := gw.applyEgressGuards(body)
	require.NoError(t, err)
	require.Equal(t, body, out)
	require.Equal(t, []string{"golden@1->core"}, store.casCalls())
}

func gpGapDurableRaceAdoptsWinner(t *testing.T, _ string) {
	t.Helper()
	root := gpGapDurablePack(t)
	writeVersionedPack(t, root, "alpha", "2", "GPALPHA_[A-Z]+")
	store := gpGapDurableWinnerStore("alpha@2", "golden@1")
	life, err := reconcileForTest(t, store, root, "golden")
	require.NoError(t, err)
	gpGapDurableApply(t, life, "GPALPHA_VALUE", true)
	require.Equal(t, []string{"alpha@2->golden@1"}, store.casCalls())
	store.casErr = nil
	require.NoError(t, life.Rollback(t.Context()))
	gpGapDurableApply(t, life, "GPGOLDEN_VALUE", true)
	gpGapDurableApply(t, life, "GPALPHA_VALUE", false)
	require.Equal(t, []string{"alpha@2->golden@1", "alpha@2->golden@1"}, store.casCalls())
}

func gpGapDurableRaceMissingWinner(t *testing.T, _ string) {
	t.Helper()
	gpGapDurableRaceDegrades(t, gpGapDurablePack(t), "missing@9", "read manifest")
}

func gpGapDurableRaceCoreWinner(t *testing.T, _ string) {
	t.Helper()
	gpGapDurableRaceDegrades(t, gpGapDurablePack(t), "core", "reason=<nil>")
}

func gpGapDurableRaceDamagedWinner(t *testing.T, _ string) {
	t.Helper()
	root := gpGapDurablePack(t)
	writeVersionedPack(t, root, "alpha", "2", "GPALPHA_[A-Z]+")
	require.NoError(t, os.Remove(filepath.Join(root, "alpha", "detector.json")))
	gpGapDurableRaceDegrades(t, root, "alpha@2", "detector.json")
}

func gpGapDurableRaceDegrades(t *testing.T, root, active, reason string) {
	t.Helper()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	store := gpGapDurableWinnerStore(active, "core")
	life, err := reconcileGuardPackLifecycle(t.Context(), store, logger, guardhooks.ModeDeny, root, testPackSources(t, root, "golden"), nil, config.GuardPackStartupEnv)
	require.NoError(t, err)
	require.Contains(t, logs.String(), "running with built-in guard hooks only")
	require.Contains(t, logs.String(), reason)
	require.Equal(t, []string{active + "->golden@1"}, store.casCalls())
	gpGapDurableApply(t, life, "GPGOLDEN_VALUE", false)
}

func gpGapDurableRaceUnreadableWinner(t *testing.T, _ string) {
	t.Helper()
	// A store outage after a lost CAS prevents the replica from rebasing.
	root := gpGapDurablePack(t)
	down := errors.New("durable winner cannot be read")
	store := &gpGapDurableRaceReadStore{scriptedGuardStore: gpGapDurableWinnerStore("core", ""), gpGapReadFailure: down}
	life, err := reconcileForTest(t, store, root, "golden")
	require.ErrorIs(t, err, down)
	require.ErrorContains(t, err, "re-read durable guard pack state after CAS conflict")
	require.Nil(t, life)
	require.Equal(t, []string{"core->golden@1"}, store.casCalls())
}

type gpGapDurableRaceReadStore struct {
	*scriptedGuardStore
	gpGapReadFailure error
}

// ActiveGuardPackState injects an outage only after the losing write attempt.
func (s *gpGapDurableRaceReadStore) ActiveGuardPackState(ctx context.Context) (policystore.GuardPackState, error) {
	if len(s.casCalls()) != 0 {
		return policystore.GuardPackState{}, s.gpGapReadFailure
	}
	return s.scriptedGuardStore.ActiveGuardPackState(ctx)
}

func gpGapDurableRaceMismatchedWinner(t *testing.T, _ string) {
	t.Helper()
	root := gpGapDurablePack(t)
	writeVersionedPack(t, root, "alpha", "2", "GPALPHA_[A-Z]+")
	// The resolver deduplicates sources, but adoption must not claim to have
	// materialized a noncanonical durable identity.
	store := gpGapDurableWinnerStore("alpha@2,alpha@2", "core")
	life, err := reconcileForTest(t, store, root, "golden")
	require.ErrorContains(t, err, `staged version "alpha@2" does not match the durable active version "alpha@2,alpha@2"`)
	require.Nil(t, life)
	require.Equal(t, []string{"alpha@2,alpha@2->golden@1"}, store.casCalls())
}

func gpGapDurableHydratesPrior(t *testing.T, _ string) {
	t.Helper()
	root := gpGapDurablePack(t)
	writeVersionedPack(t, root, "alpha", "2", "GPALPHA_[A-Z]+")
	store := &scriptedGuardStore{state: policystore.GuardPackState{ActiveVersion: "alpha@2", PreviousVersion: "golden@1"}}
	life, err := hydrateGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, root, nil)
	require.NoError(t, err)
	require.Empty(t, store.casCalls())
	gpGapDurableApply(t, life, "GPALPHA_VALUE", true)
	require.NoError(t, life.Rollback(t.Context()))
	require.Equal(t, []string{"alpha@2->golden@1"}, store.casCalls())
	gpGapDurableApply(t, life, "GPGOLDEN_VALUE", true)
	gpGapDurableApply(t, life, "GPALPHA_VALUE", false)
}

func gpGapDurableHydratesCore(t *testing.T, _ string) {
	t.Helper()
	store := &scriptedGuardStore{}
	life, err := hydrateGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, t.TempDir(), nil)
	require.NoError(t, err)
	gpGapDurableApply(t, life, "GPGOLDEN_VALUE", false)
	require.EqualError(t, life.Rollback(t.Context()), "guard pack rollback: no active pack")
	require.Empty(t, store.casCalls())
}

func gpGapDurableHydrateNoDB(t *testing.T, _ string) {
	t.Helper()
	wiring, err := HydrateGuardPackLifecycle(t.Context(), nil, testLogger(), guardhooks.ModeDeny, t.TempDir(), nil)
	require.ErrorIs(t, err, policystore.ErrNoDB)
	require.NotNil(t, wiring.Policy)
	require.Nil(t, wiring.Lifecycle)
}

func gpGapDurableHydrateUnverified(t *testing.T, _ string) {
	t.Helper()
	priv, _ := signingKeyFixture(t)
	root := t.TempDir()
	writeSignedGuardPackFixture(t, root, "hydrated", "1", wiredSignedPattern, priv, "release-gp")
	store := &scriptedGuardStore{state: policystore.GuardPackState{ActiveVersion: "hydrated@1", PreviousVersion: "core"}}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	life, err := hydrateGuardPackLifecycle(t.Context(), store, logger, guardhooks.ModeDeny, root, nil)
	require.NoError(t, err)
	require.Contains(t, logs.String(), "durable active packs not usable")
	require.Contains(t, logs.String(), "signature declared but no verifier configured")
	gpGapDurableApply(t, life, "WIRED_SIGNED_MARKER_1", false)
	require.Empty(t, store.casCalls())
}

func gpGapDurablePriorMissing(t *testing.T, _ string) {
	t.Helper()
	root := gpGapDurablePack(t)
	store := &scriptedGuardStore{state: policystore.GuardPackState{ActiveVersion: "golden@1", PreviousVersion: "missing@9"}}
	life, err := reconcileForTest(t, store, root, "golden")
	require.NoError(t, err)
	require.ErrorContains(t, life.Rollback(t.Context()), "missing")
	require.Empty(t, store.casCalls())
	gpGapDurableApply(t, life, "GPGOLDEN_VALUE", true)
}

func gpGapDurableIdentityEmpty(t *testing.T, _ string) {
	t.Helper()
	sources, err := resolveDurableGuardPackSources(t.TempDir(), " \t ", nil)
	require.EqualError(t, err, "empty durable guard pack identity")
	require.Empty(t, sources)
}

func gpGapDurableIdentityVersionMismatch(t *testing.T, _ string) {
	t.Helper()
	sources, err := resolveDurableGuardPackSources(gpGapDurablePack(t), "golden@9", nil)
	require.EqualError(t, err, "durable pack golden@9 not found on disk (manifest declares golden@1)")
	require.Empty(t, sources)
}

func gpGapDurableIdentityDeduplicates(t *testing.T, _ string) {
	t.Helper()
	root := gpGapDurablePack(t)
	writeVersionedPack(t, root, "alpha", "2", "GPALPHA_[A-Z]+")
	sources, err := resolveDurableGuardPackSources(root, "golden@1,alpha@2,golden@1", nil)
	require.NoError(t, err)
	require.Equal(t, testPackSources(t, root, "golden", "alpha"), sources)
}

func gpGapDurableWatcherAdopts(t *testing.T, _ string) {
	t.Helper()
	gpGapGuardIsolateMetrics(t)
	prev := metrics.GuardPackRuntimeAdoptionsTotal
	t.Cleanup(func() { metrics.GuardPackRuntimeAdoptionsTotal = prev })
	metrics.GuardPackRuntimeAdoptionsTotal = prometheus.NewCounter(prometheus.CounterOpts{Name: "gp_seed_pack_adoptions_total"})
	root := gpGapDurablePack(t)
	store := &scriptedGuardStore{state: policystore.GuardPackState{ActiveVersion: "golden@1", PreviousVersion: "core"}}
	w := newGuardPackWatcher(store, testLogger(), guardhooks.ModeDeny, root, nil, nil)
	gw := &gateway{guardWatch: w, log: testLogger()}
	body := []byte(`{"input":"GPGOLDEN_VALUE"}`)
	w.probeOnce(t.Context())
	require.Equal(t, "golden@1", w.appliedVersion())
	_, err := gw.applyEgressGuards(body)
	require.ErrorIs(t, err, guardhooks.ErrDenied)
	setGuardStoreState(store, policystore.GuardPackState{ActiveVersion: "core", PreviousVersion: "golden@1"})
	w.probeOnce(t.Context())
	require.Equal(t, "core", w.appliedVersion())
	out, err := gw.applyEgressGuards(body)
	require.NoError(t, err)
	require.Equal(t, body, out)
	require.Empty(t, store.casCalls())
	require.InDelta(t, 2, testutil.ToFloat64(metrics.GuardPackRuntimeAdoptionsTotal), 1e-9)
}
