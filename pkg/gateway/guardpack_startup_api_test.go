package cli

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
)

func TestGuardPackStartupPolicyPublicEntry_Integration(t *testing.T) {
	pool := startupPolicyPool(t)
	cas := policystore.NewGuardPolicyCAS(pool)
	ctx, root, log := t.Context(), t.TempDir(), testLogger()
	const startup = "YABANIN_GUARD_PACK_STARTUP"
	const golden, alpha = "GOLDEN123", "ALPHA123"
	writeVersionedPack(t, root, "golden", "1", golden)
	writeVersionedPack(t, root, "alpha", "2", alpha)
	goldenSources := testPackSources(t, root, "golden")
	alphaSources := testPackSources(t, root, "alpha")

	t.Setenv(startup, "database")
	_, err := ReconcileGuardPackLifecycle(ctx, pool, log, guardhooks.ModeDeny, root, goldenSources, nil)
	require.NoError(t, err)
	saved, err := cas.ActiveGuardPackState(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, saved.Revision)
	require.Equal(t, "golden@1", saved.ActiveVersion)
	row := guardPackBootstrapRow(t, pool)

	t.Setenv(startup, "invalid")
	refused, err := ReconcileGuardPackLifecycle(ctx, pool, log, guardhooks.ModeDeny, root, alphaSources, nil)
	require.ErrorContains(t, err, startup)
	require.Nil(t, refused)
	require.Equal(t, row, guardPackBootstrapRow(t, pool), "invalid startup policy changed the saved row")

	t.Setenv(startup, "database")
	resumed, err := ReconcileGuardPackLifecycle(ctx, pool, log, guardhooks.ModeDeny, root, alphaSources, nil)
	require.NoError(t, err)
	require.NotNil(t, resumed)
	assertGuardPackRevisionEffects(t, resumed.ActiveHook(), "database startup", golden, alpha)
	require.Equal(t, row, guardPackBootstrapRow(t, pool), "database startup changed the saved row")

	t.Setenv(startup, "env")
	switched, err := ReconcileGuardPackLifecycle(ctx, pool, log, guardhooks.ModeDeny, root, alphaSources, nil)
	require.NoError(t, err)
	require.NotNil(t, switched)
	assertGuardPackRevisionEffects(t, switched.ActiveHook(), "env startup", alpha, golden)
	selected, err := cas.ActiveGuardPackState(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, selected.Revision)
	require.Equal(t, "alpha@2", selected.ActiveVersion)
	require.Equal(t, startupManifestHash(t, root, "alpha"), selected.ActiveManifestSHA256)
	require.Equal(t, "golden@1", selected.PreviousVersion)
	require.Equal(t, startupManifestHash(t, root, "golden"), selected.PreviousManifestSHA256)

	require.NoError(t, switched.Rollback(ctx))
	assertGuardPackRevisionEffects(t, switched.ActiveHook(), "rollback", golden, alpha)
	restored, err := cas.ActiveGuardPackState(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 3, restored.Revision)
	require.Equal(t, "golden@1", restored.ActiveVersion)
	require.Equal(t, saved.ActiveManifestSHA256, restored.ActiveManifestSHA256)
	require.Equal(t, "alpha@2", restored.PreviousVersion)
	require.Equal(t, selected.ActiveManifestSHA256, restored.PreviousManifestSHA256)
}

func TestGuardPackStartupPolicyRejectsSubstitutedPrior_Integration(t *testing.T) {
	pool := startupPolicyPool(t)
	ctx, root := t.Context(), t.TempDir()
	writeVersionedPack(t, root, "golden", "1", "GOLDEN123")
	writeVersionedPack(t, root, "alpha", "2", "ALPHA123")
	t.Setenv("YABANIN_GUARD_PACK_STARTUP", "env")
	reconcile := func(id string) *guardhooks.PackLifecycle {
		t.Helper()
		life, err := ReconcileGuardPackLifecycle(ctx, pool, testLogger(), guardhooks.ModeDeny, root, testPackSources(t, root, id), nil)
		require.NoError(t, err)
		require.NotNil(t, life)
		return life
	}
	reconcile("golden")
	writeVersionedPack(t, root, "golden", "1", "CHANGED123")
	switched := reconcile("alpha")
	row := guardPackBootstrapRow(t, pool)
	require.ErrorContains(t, switched.Rollback(ctx), "not restorable")
	require.Equal(t, row, guardPackBootstrapRow(t, pool))
	assertGuardPackRevisionEffects(t, switched.ActiveHook(), "refused rollback", "ALPHA123", "GOLDEN123", "CHANGED123")
}
