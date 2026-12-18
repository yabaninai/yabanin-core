package cli

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/reireirei/yabanin/pkg/testdb"
)

func TestGuardPackRevisionRejectsSameVersionReplacement_Integration(t *testing.T) {
	pool := testdb.Postgres(t)
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM guard_pack_state WHERE id = 1`); err != nil {
			t.Errorf("cleanup guard_pack_state: %v", err)
		}
	})
	cas := policystore.NewGuardPolicyCAS(pool)
	ctx := t.Context()
	root := t.TempDir()
	const (
		golden  = "REVISION_GOLDEN_VALUE"
		alpha   = "REVISION_ALPHA_VALUE"
		altered = "REVISION_ALTERED_VALUE"
	)
	writeVersionedPack(t, root, "golden", "1", golden)
	writeVersionedPack(t, root, "alpha", "2", alpha)
	lifecycle, err := reconcileForTest(t, cas, root, "golden")
	if err != nil || lifecycle == nil {
		t.Fatalf("bootstrap golden: lifecycle present = %t, err = %v", lifecycle != nil, err)
	}
	w := newGuardPackWatcher(cas, testLogger(), guardhooks.ModeDeny, root, nil, nil)
	w.probeOnce(ctx)
	assertGuardPackRevisionEffects(t, w.currentHook(), "initial probe", golden, alpha, altered)

	if _, err := stageAndActivate(t, lifecycle, root, "alpha"); err != nil {
		t.Fatalf("activate original alpha: %v", err)
	}
	assertGuardPackRevisionEffects(t, lifecycle.ActiveHook(), "activation", alpha, golden, altered)

	// The replacement loads on its own; only the durable revision should reject it.
	writeVersionedPack(t, root, "alpha", "2", altered)
	replacement, err := guardhooks.LoadPackHook(guardhooks.ModeDeny, testPackSources(t, root, "alpha"))
	if err != nil {
		t.Fatalf("load replacement fixture: %v", err)
	}
	assertGuardPackRevisionEffects(t, replacement, "replacement fixture", altered, golden, alpha)
	if _, err := reconcileForTest(t, cas, root, "alpha"); err == nil {
		t.Error("cold reconcile accepted replaced alpha@2")
	}
	w.probeOnce(ctx)
	assertGuardPackRevisionEffects(t, w.currentHook(), "probe with replacement", golden, alpha, altered)

	writeVersionedPack(t, root, "alpha", "2", alpha)
	w.probeOnce(ctx)
	assertGuardPackRevisionEffects(t, w.currentHook(), "probe after restoring alpha", alpha, golden, altered)
}

func assertGuardPackRevisionEffects(t *testing.T, hook *guardhooks.Hook, phase, denied string, allowed ...string) {
	t.Helper()
	if _, _, err := hook.Apply(denied); !isGuardDenied(err) {
		t.Errorf("%s: Apply(%q) = %v, want denial", phase, denied, err)
	}
	for _, input := range allowed {
		if _, _, err := hook.Apply(input); err != nil {
			t.Errorf("%s: Apply(%q) = %v, want allowed", phase, input, err)
		}
	}
}

func TestGuardPackRevisionRollbackAfterRestart_Integration(t *testing.T) {
	pool := testdb.Postgres(t)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DELETE FROM guard_pack_state WHERE id = 1")
		require.NoError(t, err)
	})
	cas := policystore.NewGuardPolicyCAS(pool)
	root, ctx := t.TempDir(), t.Context()
	const original, next, other = "PREVIOUS_ORIGINAL", "NEXT_PACK", "PREVIOUS_SUBSTITUTE"
	writeVersionedPack(t, root, "before", "1", original)
	writeVersionedPack(t, root, "after", "2", next)
	first, err := reconcileForTest(t, cas, root, "before")
	require.NoError(t, err)
	stale := mustHydrated(t, ctx, cas, root)
	_, err = stageAndActivate(t, first, root, "after")
	require.NoError(t, err)
	expected, err := cas.ActiveGuardPackState(ctx)
	require.NoError(t, err)

	writeVersionedPack(t, root, "before", "1", other)
	replica := mustHydrated(t, ctx, cas, root)
	require.Error(t, replica.Rollback(ctx))
	assertGuardPackRevisionEffects(t, replica.ActiveHook(), "rejected rollback", next, original, other)
	actual, err := cas.ActiveGuardPackState(ctx)
	require.NoError(t, err)
	require.Equal(t, expected, actual)

	writeVersionedPack(t, root, "before", "1", original)
	recovered := mustHydrated(t, ctx, cas, root)
	require.NoError(t, recovered.Rollback(ctx))
	assertGuardPackRevisionEffects(t, recovered.ActiveHook(), "rollback", original, next, other)
	_, err = stageAndActivate(t, stale, root, "after")
	require.ErrorIs(t, err, policystore.ErrGuardPackConflict)
	restarted := mustHydrated(t, ctx, cas, root)
	assertGuardPackRevisionEffects(t, restarted.ActiveHook(), "restart", original, next, other)
}

func TestGuardPackRevisionUnpinnedHistory_Integration(t *testing.T) {
	pool := testdb.Postgres(t)
	ctx := t.Context()
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DELETE FROM guard_pack_state WHERE id = 1")
		require.NoError(t, err)
	})
	_, err := pool.Exec(ctx, "INSERT INTO guard_pack_state (id, active_version, previous_version) VALUES (1, 'legacy@1', 'prior@1')")
	require.NoError(t, err)
	cas := policystore.NewGuardPolicyCAS(pool)
	root := t.TempDir()
	writeVersionedPack(t, root, "prior", "1", "SUBSTITUTED_PRIOR")
	writeVersionedPack(t, root, "legacy", "1", "LEGACY_ORIGINAL")
	writeVersionedPack(t, root, "reviewed", "2", "NEW_REVIEWED")
	live := mustHydrated(t, ctx, cas, root)
	before, err := cas.ActiveGuardPackState(ctx)
	require.NoError(t, err)
	require.Error(t, live.Rollback(ctx))
	unchanged, err := cas.ActiveGuardPackState(ctx)
	require.NoError(t, err)
	require.Equal(t, before, unchanged)
	assertGuardPackRevisionEffects(t, live.ActiveHook(), "legacy", "LEGACY_ORIGINAL", "NEW_REVIEWED", "SUBSTITUTED_PRIOR")
	_, err = stageAndActivate(t, live, root, "reviewed")
	require.NoError(t, err)
	require.Error(t, live.Rollback(ctx))
	writeVersionedPack(t, root, "legacy", "1", "LEGACY_ALTERED")
	restarted := mustHydrated(t, ctx, cas, root)
	require.Error(t, restarted.Rollback(ctx))
	assertGuardPackRevisionEffects(t, restarted.ActiveHook(), "unpinned history", "NEW_REVIEWED", "LEGACY_ALTERED")
	state, err := cas.ActiveGuardPackState(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, state.Revision)
	require.Equal(t, "reviewed@2", state.ActiveVersion)
	require.Empty(t, state.PreviousManifestSHA256)
}
