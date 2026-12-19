package cli

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/reireirei/yabanin/pkg/testdb"
)

// countingGuardStore delegates to the real durable CAS and counts writes so
// the adopt path can prove it did not touch the row.
type countingGuardStore struct {
	GuardPackPolicyStore
	mu       sync.Mutex
	casCount int
}

func (c *countingGuardStore) CompareAndSwap(ctx context.Context, from, to string) error {
	c.mu.Lock()
	c.casCount++
	c.mu.Unlock()
	return c.GuardPackPolicyStore.CompareAndSwap(ctx, from, to)
}

func (c *countingGuardStore) casWrites() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.casCount
}

func TestGuardPackDurableReconcile_Integration(t *testing.T) {
	pool := testdb.Postgres(t)
	ctx := t.Context()
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), `DELETE FROM guard_pack_state WHERE id = 1`)
		require.NoError(t, err, "cleanup guard_pack_state")
	})
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))

	const (
		goldenInput   = "GOLDEN_INT_VALUE"
		alphaInput    = "ALPHA_INT_VALUE"
		goldenVersion = "golden@1"
		alphaVersion  = "alpha@2"
	)
	packRoot := t.TempDir()
	writeVersionedPack(t, packRoot, "golden", "1", "GOLDEN_INT_[A-Z]+")
	writeVersionedPack(t, packRoot, "alpha", "2", "ALPHA_INT_[A-Z]+")

	cas := &countingGuardStore{GuardPackPolicyStore: policystore.NewGuardPolicyCAS(pool)}
	reconcile := func(packID string) *guardhooks.PackLifecycle {
		t.Helper()
		lifecycle, err := reconcileGuardPackLifecycle(ctx, cas, logger, guardhooks.ModeDeny, packRoot, testPackSources(t, packRoot, packID), nil, config.GuardPackStartupEnv)
		require.NoError(t, err, "reconcile %q", packID)
		require.NotNil(t, lifecycle, "reconcile %q degraded to built-in hooks", packID)
		return lifecycle
	}

	bootstrapped := reconcile("golden")
	assertGuardPackRevisionEffects(t, bootstrapped.ActiveHook(), "bootstrap", goldenInput)
	requireGuardPackDurableVersions(t, cas, "bootstrap", goldenVersion, "core")
	require.Equal(t, 1, cas.casWrites(), "bootstrap must write exactly once")

	admin := mustHydrated(t, ctx, cas, packRoot)
	assertGuardPackRevisionEffects(t, admin.ActiveHook(), "admin hydration", goldenInput)
	_, err := stageAndActivate(t, admin, packRoot, "alpha")
	require.NoError(t, err, "API-path activation")
	requireGuardPackDurableVersions(t, cas, "API activation", alphaVersion, goldenVersion)
	writesAfterAPIActivation := cas.casWrites()

	aligned := reconcile("alpha")
	assertGuardPackRevisionEffects(t, aligned.ActiveHook(), "adoption after API activation", alphaInput)
	require.Equal(t, writesAfterAPIActivation, cas.casWrites(), "adoption must not write")

	stale := reconcile("golden")
	assertGuardPackRevisionEffects(t, stale.ActiveHook(), "stale-env re-assertion", goldenInput)
	require.Equal(t, writesAfterAPIActivation+1, cas.casWrites(), "stale-env re-assertion must write exactly once")
	requireGuardPackDurableVersions(t, cas, "stale-env re-assertion", goldenVersion, alphaVersion)

	restartedAdmin := mustHydrated(t, ctx, cas, packRoot)
	assertGuardPackRevisionEffects(t, restartedAdmin.ActiveHook(), "admin restart", goldenInput)
	require.NoError(t, restartedAdmin.Rollback(ctx), "rollback after admin restart")
	requireGuardPackDurableVersions(t, cas, "rollback after admin restart", alphaVersion, goldenVersion)
	assertGuardPackRevisionEffects(t, restartedAdmin.ActiveHook(), "rollback after admin restart", alphaInput, goldenInput)

	afterRollback := reconcile("alpha")
	// Re-assertion and rollback each write once; the aligned restart does not write.
	require.Equal(t, writesAfterAPIActivation+2, cas.casWrites(), "post-rollback restart must adopt without writing")
	assertGuardPackRevisionEffects(t, afterRollback.ActiveHook(), "adoption after rollback", alphaInput, goldenInput)
}

func requireGuardPackDurableVersions(t *testing.T, cas GuardPackPolicyStore, phase, active, previous string) {
	t.Helper()
	state, err := cas.ActiveGuardPackState(t.Context())
	require.NoError(t, err, "%s: read durable row", phase)
	require.Equal(t, active, state.ActiveVersion, "%s: active version", phase)
	require.Equal(t, previous, state.PreviousVersion, "%s: previous version", phase)
}

// mustHydrated runs the admin-side read-only hydration (the exact core the
// admin runner drives) against the wrapped durable CAS.
func mustHydrated(t *testing.T, ctx context.Context, cas GuardPackPolicyStore, packRoot string) *guardhooks.PackLifecycle {
	t.Helper()
	lifecycle, err := hydrateGuardPackLifecycle(ctx, cas, slog.New(slog.NewTextHandler(os.Stderr, nil)), guardhooks.ModeDeny, packRoot, nil)
	if err != nil {
		t.Fatalf("hydrate: %v", err)
	}
	return lifecycle
}

// stageAndActivate drives the admin-handler activation shape: stage the
// requested pack, then publish through the durable CAS.
func stageAndActivate(t *testing.T, lifecycle *guardhooks.PackLifecycle, packRoot, packID string) (string, error) {
	t.Helper()
	manifest, err := os.ReadFile(filepath.Join(packRoot, packID, "manifest.json")) // #nosec G304 -- both components are test-controlled fixture paths, never user input.
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lifecycle.Stage(filepath.Join(packRoot, packID), manifest); err != nil {
		return "", err
	}
	return lifecycle.StagedVersion(), lifecycle.Activate(context.Background())
}

func isGuardDenied(err error) bool {
	return errors.Is(err, guardhooks.ErrDenied)
}
