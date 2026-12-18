package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
)

func TestGuardPackBootstrap_RejectsExternalManifestSymlink(t *testing.T) {
	root := gpBootstrapIdentityFixture(t, guardPackNoDBSample)
	t.Setenv(guardPackNoDBStartupEnv, "database")
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "golden")
	restore := linkGuardPackManifestOutsidePack(t, root, "golden")

	t.Run("symlink", func(t *testing.T) {
		gw, err := gpBootstrapIdentityLoad(t)
		require.Error(t, err)
		require.Nil(t, gw.guardLifecycle)
		require.Nil(t, gw.guardWatch)
		require.NotNil(t, gw.guardHooks)
		require.Empty(t, gw.guardHooks.ManifestSHA256())
	})
	t.Run("original restored", func(t *testing.T) {
		restore(t)
		gw, err := gpBootstrapIdentityLoad(t)
		require.NoError(t, err)
		require.NotNil(t, gw.guardLifecycle)
		out, err := gw.applyEgressGuards([]byte(guardPackNoDBSample))
		require.ErrorIs(t, err, guardhooks.ErrDenied)
		require.Nil(t, out)
		out, err = gw.applyEgressGuards([]byte(guardPackNoDBDecoy))
		require.NoError(t, err)
		require.Equal(t, guardPackNoDBDecoy, string(out))
	})
}

func TestReconcileGuardPackLifecycle_DurableRestoreRejectsExternalManifestSymlink(t *testing.T) {
	root := t.TempDir()
	writeVersionedPack(t, root, "golden", "1", "MANIFEST_RESTORE_[A-Z]+")
	state := policystore.GuardPackState{
		ActiveVersion:        "golden@1",
		PreviousVersion:      coreDurableVersion,
		Revision:             1,
		ActiveManifestSHA256: startupManifestHash(t, root, "golden"),
	}
	restore := linkGuardPackManifestOutsidePack(t, root, "golden")

	t.Run("symlink", func(t *testing.T) {
		store := &scriptedGuardStore{state: state}
		lifecycle, err := reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny,
			root, nil, nil, config.GuardPackStartupDatabase)
		require.ErrorContains(t, err, "cannot load the pinned guard pack winner")
		require.Nil(t, lifecycle)
		require.Empty(t, store.casCalls())
	})
	t.Run("original restored", func(t *testing.T) {
		restore(t)
		store := &scriptedGuardStore{state: state}
		lifecycle, err := reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny,
			root, nil, nil, config.GuardPackStartupDatabase)
		require.NoError(t, err)
		require.NotNil(t, lifecycle)
		assertGuardPackRevisionEffects(t, lifecycle.ActiveHook(), "restored manifest", "MANIFEST_RESTORE_VALUE", guardPackNoDBDecoy)
		require.Empty(t, store.casCalls())
	})
}

func linkGuardPackManifestOutsidePack(t *testing.T, root, packID string) func(*testing.T) {
	t.Helper()
	const outsideName = "outside-manifest.json"
	manifest := filepath.Join(root, packID, "manifest.json")
	outside := filepath.Join(root, outsideName)
	require.NoError(t, os.Rename(manifest, outside))
	require.NoError(t, os.Symlink(filepath.Join("..", outsideName), manifest))
	return func(t *testing.T) {
		t.Helper()
		require.NoError(t, os.Remove(manifest))
		require.NoError(t, os.Rename(outside, manifest))
	}
}
