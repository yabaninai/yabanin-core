package cli

import (
	"testing"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/stretchr/testify/require"
)

func fuzzGpStartupRevisions(f *fuzzSeedRegistrar) {
	f.Helper()
	gpGapDispatch(f, gpStartupStored, gpStartupOverride, gpStartupBadPrior,
		gpStartupRaces, gpStartupInvalidSelections, gpStartupSubstitutedOverride, gpStartupWatcher)
}

func gpStartupFixture(t *testing.T, text string) (string, policystore.GuardPackState, policystore.GuardPackState) {
	t.Helper()
	root := t.TempDir()
	writeVersionedPack(t, root, "golden", "1", "GOLDEN"+text)
	writeVersionedPack(t, root, "alpha", "2", "ALPHA"+text)
	return root, policystore.GuardPackState{ActiveVersion: "golden@1", ActiveManifestSHA256: startupManifestHash(t, root, "golden"), Revision: 4},
		policystore.GuardPackState{ActiveVersion: "alpha@2", ActiveManifestSHA256: startupManifestHash(t, root, "alpha"), Revision: 5}
}

func gpStartupStored(t *testing.T, text string) {
	t.Helper()
	text = text[:min(len(text), 10)]
	root, golden, _ := gpStartupFixture(t, text)
	store := &bootstrapRevisions{startupRevisions: startupRevisions{remaining: []policystore.GuardPackState{golden, golden}}}
	life, err := reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, root, testPackSources(t, root, "alpha"), nil, config.GuardPackStartupDatabase)
	require.NoError(t, err)
	assertGuardPackRevisionEffects(t, life.ActiveHook(), "stored", "GOLDEN"+text, "ALPHA"+text)
	require.Equal(t, golden.ActiveManifestSHA256, life.ActiveHook().ManifestSHA256())
	require.Zero(t, store.writes)
	require.Empty(t, store.remaining)
}

func gpStartupOverride(t *testing.T, text string) {
	t.Helper()
	text = text[:min(len(text), 10)]
	root, golden, alpha := gpStartupFixture(t, text)
	store := &bootstrapRevisions{startupRevisions: startupRevisions{remaining: []policystore.GuardPackState{golden, alpha}}}
	life, err := reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, root, testPackSources(t, root, "alpha"), nil, config.GuardPackStartupEnv)
	require.NoError(t, err)
	assertGuardPackRevisionEffects(t, life.ActiveHook(), "override", "ALPHA"+text, "GOLDEN"+text)
	require.Equal(t, alpha.ActiveManifestSHA256, life.ActiveHook().ManifestSHA256())
	require.Equal(t, 1, store.writes)
	require.NoError(t, life.Rollback(t.Context()))
	require.Equal(t, 2, store.writes)
	assertGuardPackRevisionEffects(t, life.ActiveHook(), "rollback", "GOLDEN"+text, "ALPHA"+text)
	require.Empty(t, store.remaining)
}

func gpStartupSubstitutedOverride(t *testing.T, text string) {
	t.Helper()
	text = text[:min(len(text), 10)]
	root, golden, alpha := gpStartupFixture(t, text)
	writeVersionedPack(t, root, "golden", "1", "CHANGED"+text)
	store := &bootstrapRevisions{startupRevisions: startupRevisions{remaining: []policystore.GuardPackState{golden, alpha}}}
	life, err := reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, root, testPackSources(t, root, "alpha"), nil, config.GuardPackStartupEnv)
	require.NoError(t, err)
	require.Equal(t, 1, store.writes)
	require.Empty(t, store.remaining)
	require.ErrorContains(t, life.Rollback(t.Context()), "not restorable")
	require.Equal(t, 1, store.writes, "refuse before attempting another CAS")
	assertGuardPackRevisionEffects(t, life.ActiveHook(), "replaced", "ALPHA"+text, "CHANGED"+text, "GOLDEN"+text)
}

func gpStartupBadPrior(t *testing.T, text string) {
	t.Helper()
	text = text[:min(len(text), 10)]
	root, golden, alpha := gpStartupFixture(t, text)
	alpha.PreviousVersion = golden.ActiveVersion
	for _, digest := range []string{"", golden.ActiveManifestSHA256} {
		alpha.PreviousManifestSHA256 = digest
		if digest != "" {
			writeVersionedPack(t, root, "golden", "1", "CHANGED"+text)
		}
		store := &bootstrapRevisions{startupRevisions: startupRevisions{remaining: []policystore.GuardPackState{alpha, alpha}}}
		life, err := reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, root, nil, nil, config.GuardPackStartupDatabase)
		require.NoError(t, err)
		require.ErrorContains(t, life.Rollback(t.Context()), "not restorable")
		assertGuardPackRevisionEffects(t, life.ActiveHook(), "unrestorable", "ALPHA"+text, "GOLDEN"+text, "CHANGED"+text)
		require.Zero(t, store.writes)
		require.Empty(t, store.remaining)
	}
}

func gpStartupWatcher(t *testing.T, text string) {
	t.Helper()
	gpGapGuardIsolateMetrics(t)
	text = text[:min(len(text), 10)]
	root, golden, alpha := gpStartupFixture(t, text)
	store := &scriptedGuardStore{state: golden}
	w := newGuardPackWatcher(store, testLogger(), guardhooks.ModeDeny, root, nil, nil)
	w.probeOnce(t.Context())
	require.Equal(t, "golden@1", w.appliedVersion())
	setGuardStoreState(store, alpha)
	writeVersionedPack(t, root, "alpha", "2", "CHANGED"+text)
	w.probeOnce(t.Context())
	require.Equal(t, "golden@1", w.appliedVersion())
	assertGuardPackRevisionEffects(t, w.currentHook(), "substituted", "GOLDEN"+text, "CHANGED"+text, "ALPHA"+text)
	writeVersionedPack(t, root, "alpha", "2", "ALPHA"+text)
	w.probeOnce(t.Context())
	require.Equal(t, "alpha@2", w.appliedVersion())
	assertGuardPackRevisionEffects(t, w.currentHook(), "recovered", "ALPHA"+text, "GOLDEN"+text, "CHANGED"+text)
	require.Empty(t, store.casCalls())
}

func gpStartupRaces(t *testing.T, text string) {
	t.Helper()
	text = text[:min(len(text), 10)]
	root, golden, alpha := gpStartupFixture(t, text)
	type state = policystore.GuardPackState
	core := state{ActiveVersion: "core", Revision: 6}
	legacy := state{ActiveVersion: "golden@1"}
	for _, tc := range []struct {
		name    string
		mode    config.GuardPackStartupMode
		reads   []state
		failure string
	}{
		{"resume rollback", config.GuardPackStartupDatabase, []state{golden, core, core}, ""},
		{"resume read", config.GuardPackStartupDatabase, []state{golden}, "confirm durable guard pack revision"},
		{"resume regression", config.GuardPackStartupDatabase, []state{alpha, golden}, "revision did not advance"},
		{"continuous", config.GuardPackStartupDatabase, []state{golden, alpha, core, {ActiveVersion: "core", Revision: 7}}, "kept changing"},
		{"bootstrap rollback", config.GuardPackStartupEnv, []state{legacy, core, core}, ""},
		{"bootstrap read", config.GuardPackStartupEnv, []state{legacy}, "confirm guard pack bootstrap"},
		{"bootstrap regression", config.GuardPackStartupEnv, []state{legacy, {ActiveVersion: "core"}}, "revision did not advance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &bootstrapRevisions{startupRevisions: startupRevisions{remaining: tc.reads}}
			life, err := reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, root, testPackSources(t, root, "golden"), nil, tc.mode)
			require.Zero(t, store.writes)
			require.Empty(t, store.remaining)
			if tc.failure != "" {
				require.ErrorContains(t, err, tc.failure)
				require.Nil(t, life)
				return
			}
			require.NoError(t, err)
			gpGapDurableApply(t, life, "GOLDEN"+text, false)
			require.Empty(t, life.ActiveHook().ManifestSHA256())
		})
	}
}

func gpStartupInvalidSelections(t *testing.T, text string) {
	t.Helper()
	root, golden, _ := gpStartupFixture(t, text)
	for _, tc := range []struct {
		root   string
		state  policystore.GuardPackState
		reason string
	}{
		{"", golden, "YABANIN_GUARD_PACK_DIR"},
		{root, policystore.GuardPackState{ActiveVersion: "missing@9"}, "cannot load the stored guard pack"},
		{root, policystore.GuardPackState{ActiveVersion: "../bad@1", Revision: 2}, "malformed durable guard pack identity"},
		{root, policystore.GuardPackState{ActiveVersion: "golden@1", Revision: 4, ActiveManifestSHA256: "wrong"}, "manifest"},
	} {
		store := &startupRevisions{remaining: []policystore.GuardPackState{tc.state, tc.state}}
		life, err := reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, tc.root, testPackSources(t, root, "golden"), nil, config.GuardPackStartupDatabase)
		require.ErrorContains(t, err, tc.reason)
		require.Nil(t, life)
		require.Empty(t, store.casCalls())
		require.Empty(t, store.remaining)
	}
}
