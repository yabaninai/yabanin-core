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

func installGoldenVersion(t *testing.T, root, version, pattern string) string {
	t.Helper()
	src := t.TempDir()
	writeVersionedPack(t, src, "golden", version, pattern)
	hash := startupManifestHash(t, src, "golden")
	versions := filepath.Join(root, "golden", "versions")
	require.NoError(t, os.MkdirAll(versions, 0o700))
	require.NoError(t, os.Rename(filepath.Join(src, "golden"), filepath.Join(versions, version)))
	return hash
}

func TestGuardPackLocationHydrateRollback(t *testing.T) {
	root := t.TempDir()
	installGoldenVersion(t, root, "1", "PRIOR_MARKER")
	installGoldenVersion(t, root, "2", "ACTIVE_MARKER")
	store := &scriptedGuardStore{state: policystore.GuardPackState{ActiveVersion: "golden@2", PreviousVersion: "golden@1"}}
	life, err := hydrateGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, root, nil)
	require.NoError(t, err)
	require.Empty(t, store.casCalls())
	assertGuardPackRevisionEffects(t, life.ActiveHook(), "restored", "ACTIVE_MARKER", "PRIOR_MARKER")
	require.NoError(t, life.Rollback(t.Context()))
	require.Equal(t, []string{"golden@2->golden@1"}, store.casCalls())
	assertGuardPackRevisionEffects(t, life.ActiveHook(), "rolled back", "PRIOR_MARKER", "ACTIVE_MARKER")
}

func TestGuardPackLocationPinnedRestart(t *testing.T) {
	root := t.TempDir()
	writeVersionedPack(t, root, "golden", "2", "ACTIVE_MARKER")
	hash := installGoldenVersion(t, root, "2", "ACTIVE_MARKER")
	store := &scriptedGuardStore{state: policystore.GuardPackState{
		ActiveVersion: "golden@2", ActiveManifestSHA256: hash, PreviousVersion: "core", Revision: 7,
	}}
	restart := func() (*guardhooks.PackLifecycle, error) {
		return reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, root, nil, nil, config.GuardPackStartupDatabase)
	}
	life, err := restart()
	require.NoError(t, err)
	assertGuardPackRevisionEffects(t, life.ActiveHook(), "restarted", "ACTIVE_MARKER", "OTHER_MARKER")
	_, err = resolveDurableGuardPackSources(root, "golden@2,golden@1", nil)
	require.ErrorContains(t, err, "conflicting versions")
	// The flat copy even has the right hash. It cannot rescue a broken version.
	require.NoError(t, os.Remove(filepath.Join(root, "golden", "versions", "2", "manifest.json")))
	life, err = restart()
	require.ErrorContains(t, err, "cannot load the pinned guard pack winner")
	require.Nil(t, life)
	require.Empty(t, store.casCalls())
}
