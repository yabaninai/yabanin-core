package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
)

type startupConflict struct {
	scriptedGuardStore
	winner   policystore.GuardPackState
	attempts [][2]guardhooks.PackRevision
}

func (s *startupConflict) CompareAndSwapRevision(_ context.Context, from, to guardhooks.PackRevision) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts = append(s.attempts, [2]guardhooks.PackRevision{from, to})
	s.state = s.winner
	return policystore.ErrGuardPackConflict
}

func startupManifestHash(t *testing.T, root, id string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, id, "manifest.json"))
	require.NoError(t, err)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func TestReconcileGuardPackLifecycle_PinnedWinner(t *testing.T) {
	for _, condition := range []string{"available", "missing manifest", "changed detector"} {
		t.Run(condition, func(t *testing.T) {
			root := t.TempDir()
			writeVersionedPack(t, root, "golden", "1", "GOLDEN_LOSE_[A-Z]+")
			writeVersionedPack(t, root, "alpha", "2", "ALPHA_WIN_[A-Z]+")
			initial := policystore.GuardPackState{ActiveVersion: "core", Revision: 4}
			store := &startupConflict{
				scriptedGuardStore: scriptedGuardStore{state: initial},
				winner: policystore.GuardPackState{ActiveVersion: "alpha@2", PreviousVersion: "core",
					ActiveManifestSHA256: startupManifestHash(t, root, "alpha"), Revision: 5},
			}
			switch condition {
			case "missing manifest":
				require.NoError(t, os.Remove(filepath.Join(root, "alpha", "manifest.json")))
			case "changed detector":
				require.NoError(t, os.WriteFile(filepath.Join(root, "alpha", "detector.json"), []byte("{}"), 0o600))
			}

			life, err := reconcileForTest(t, store, root, "golden")
			require.Len(t, store.attempts, 1)
			require.Equal(t, guardhooks.PackRevision{Version: "core", Revision: 4}, store.attempts[0][0])
			require.Equal(t, guardhooks.PackRevision{Version: "golden@1", ManifestSHA256: startupManifestHash(t, root, "golden")}, store.attempts[0][1])
			require.Equal(t, store.winner, store.state)
			require.Empty(t, store.casCalls())
			if condition != "available" {
				require.ErrorContains(t, err, "cannot load the pinned guard pack winner")
				require.Nil(t, life)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, life)
			require.Equal(t, store.winner.ActiveManifestSHA256, life.ActiveHook().ManifestSHA256())
			_, _, err = life.ActiveHook().Apply("ALPHA_WIN_VALUE")
			require.ErrorIs(t, err, guardhooks.ErrDenied)
			_, _, err = life.ActiveHook().Apply("GOLDEN_LOSE_VALUE")
			require.NoError(t, err)
		})
	}
}
