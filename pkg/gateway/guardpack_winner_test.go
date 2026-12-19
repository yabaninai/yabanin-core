package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/config"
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
	source := testPackSources(t, root, id)[0]
	digest := sha256.Sum256(source.Manifest)
	return hex.EncodeToString(digest[:])
}

func TestReconcileGuardPackLifecycle_PinnedWinner(t *testing.T) {
	for _, condition := range []string{"available", "missing manifest", "changed detector"} {
		t.Run(condition, func(t *testing.T) {
			root := t.TempDir()
			writeVersionedPack(t, root, "golden", "1", "GOLDEN_LOSE_[A-Z]+")
			writeVersionedPack(t, root, "alpha", "2", "ALPHA_WIN_[A-Z]+")
			initial := policystore.GuardPackState{ActiveVersion: "core"}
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
			require.Equal(t, guardhooks.PackRevision{Version: "core"}, store.attempts[0][0])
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

type startupRevisions struct {
	scriptedGuardStore
	remaining []policystore.GuardPackState
}

func (s *startupRevisions) ActiveGuardPackState(context.Context) (policystore.GuardPackState, error) {
	if len(s.remaining) == 0 {
		return policystore.GuardPackState{}, errors.New("no further revision available")
	}
	next := s.remaining[0]
	s.remaining = s.remaining[1:]
	return next, nil
}

func TestReconcileGuardPackLifecycle_ConfirmStartupRevision(t *testing.T) {
	root := t.TempDir()
	writeVersionedPack(t, root, "golden", "1", "GOLDEN123")
	writeVersionedPack(t, root, "alpha", "2", "ALPHA123")
	before := policystore.GuardPackState{ActiveVersion: "golden@1", Revision: 4, ActiveManifestSHA256: startupManifestHash(t, root, "golden")}
	after := policystore.GuardPackState{ActiveVersion: "alpha@2", Revision: 5, ActiveManifestSHA256: startupManifestHash(t, root, "alpha")}
	builtin := policystore.GuardPackState{ActiveVersion: "core", Revision: 6}
	for _, tt := range []struct {
		name    string
		reads   []policystore.GuardPackState
		wantErr string
	}{
		{"concurrent activation", []policystore.GuardPackState{before, after, after}, ""},
		{"rollback to builtins", []policystore.GuardPackState{before, builtin, builtin}, ""},
		{"confirmation failed", []policystore.GuardPackState{before}, "confirm durable guard pack revision"},
		{"regression", []policystore.GuardPackState{after, before}, "revision did not advance"},
		{"continuous writes", []policystore.GuardPackState{before, after, builtin, {ActiveVersion: "core", Revision: 7}}, "kept changing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := &startupRevisions{remaining: tt.reads}
			life, err := reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, root, nil, nil, config.GuardPackStartupDatabase)
			require.Empty(t, store.casCalls())
			require.Empty(t, store.remaining)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, life)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, life)
			_, _, err = life.ActiveHook().Apply("GOLDEN123")
			require.NoError(t, err)
			_, _, err = life.ActiveHook().Apply("ALPHA123")
			if tt.name == "rollback to builtins" {
				require.NoError(t, err)
				require.Empty(t, life.ActiveHook().ManifestSHA256())
				return
			}
			require.ErrorIs(t, err, guardhooks.ErrDenied)
			require.Equal(t, after.ActiveManifestSHA256, life.ActiveHook().ManifestSHA256())
		})
	}
}

type bootstrapRevisions struct {
	startupRevisions
	writes int
}

func (s *bootstrapRevisions) CompareAndSwapRevision(context.Context, guardhooks.PackRevision, guardhooks.PackRevision) error {
	s.writes++
	return nil
}

func TestReconcileGuardPackLifecycle_ConfirmBootstrap(t *testing.T) {
	root := t.TempDir()
	writeVersionedPack(t, root, "golden", "1", "GOLDEN123")
	writeVersionedPack(t, root, "alpha", "2", "ALPHA123")
	legacy := policystore.GuardPackState{ActiveVersion: "golden@1"}
	empty := policystore.GuardPackState{}
	after := policystore.GuardPackState{ActiveVersion: "alpha@2", Revision: 2, ActiveManifestSHA256: startupManifestHash(t, root, "alpha")}
	for _, tt := range []struct {
		name        string
		reads       []policystore.GuardPackState
		missingRoot bool
		writes      int
		wantErr     string
	}{
		{"legacy adopt", []policystore.GuardPackState{legacy, after, after}, false, 0, ""},
		{"activation followed by another writer", []policystore.GuardPackState{empty, after, after}, false, 1, ""},
		{"missing bootstrap root", []policystore.GuardPackState{empty, after, after}, true, 0, ""},
		{"failed read", []policystore.GuardPackState{legacy}, false, 0, "confirm guard pack bootstrap"},
		{"lost commit", []policystore.GuardPackState{empty, empty}, false, 1, "bootstrap revision did not advance"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := &bootstrapRevisions{startupRevisions: startupRevisions{remaining: tt.reads}}
			startup := guardPackStartup{source: config.GuardPackStartupEnv, policy: store, log: testLogger(), mode: guardhooks.ModeDeny, root: root}
			life, err := startup.start(t.Context(), func() ([]guardhooks.PackSource, error) {
				if tt.missingRoot {
					return nil, errGuardPackRootUnavailable
				}
				return testPackSources(t, root, "golden"), nil
			})
			require.Equal(t, tt.writes, store.writes)
			require.Empty(t, store.remaining)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, life)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, life)
			require.Equal(t, after.ActiveManifestSHA256, life.ActiveHook().ManifestSHA256())
			assertGuardPackRevisionEffects(t, life.ActiveHook(), "bootstrap", "ALPHA123", "GOLDEN123")
		})
	}
}
