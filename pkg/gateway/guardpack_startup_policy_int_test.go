package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/reireirei/yabanin/pkg/testdb"
)

func startupPolicyPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := testdb.Postgres(t)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), `DELETE FROM guard_pack_state WHERE id = 1`)
		if err != nil {
			t.Errorf("cleanup guard_pack_state: %v", err)
		}
	})
	return pool
}

func startupPolicyWiring(t *testing.T, pool *pgxpool.Pool, root, policy, active string) *gatewayWiring {
	t.Helper()
	signedWiringEnv(t, root, "")
	t.Setenv("YABANIN_GUARD_PACK_STARTUP", policy)
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", active)
	w := &gatewayWiring{pool: pool, l: testLogger()}
	w.cfg.GuardMode = "deny"
	return w
}

func TestGuardPackStartupPolicyDatabaseLegacy_Integration(t *testing.T) {
	for _, policy := range []string{"", "database"} {
		t.Run("policy="+policy, func(t *testing.T) {
			pool := startupPolicyPool(t)
			root := t.TempDir()
			writeVersionedPack(t, root, "legacy", "1", "LEGACY123")
			writeVersionedPack(t, root, "envpack", "2", "ENV123")
			_, err := pool.Exec(t.Context(), `INSERT INTO guard_pack_state (id, active_version, previous_version) VALUES (1, 'legacy@1', 'prior@1')`)
			require.NoError(t, err)
			cas := policystore.NewGuardPolicyCAS(pool)
			before, err := cas.ActiveGuardPackState(t.Context())
			require.NoError(t, err)
			require.EqualValues(t, 0, before.Revision)
			require.Equal(t, "legacy@1", before.ActiveVersion)
			require.Equal(t, "prior@1", before.PreviousVersion)
			require.Empty(t, before.ActiveManifestSHA256)
			row := guardPackBootstrapRow(t, pool)
			w := startupPolicyWiring(t, pool, root, policy, "envpack")
			assertGuardPackBootstrapEgress(t, w, "LEGACY123", "ENV123")
			require.Equal(t, row, guardPackBootstrapRow(t, pool))
		})
	}
}

func TestGuardPackStartupPolicyDatabaseMissingSelected_Integration(t *testing.T) {
	pool := startupPolicyPool(t)
	root := t.TempDir()
	writeVersionedPack(t, root, "legacy", "1", "LEGACY123")
	writeVersionedPack(t, root, "envpack", "2", "ENV123")
	_, err := pool.Exec(t.Context(), `INSERT INTO guard_pack_state (id, active_version, previous_version) VALUES (1, 'legacy@1', 'prior@1')`)
	require.NoError(t, err)
	row := guardPackBootstrapRow(t, pool)
	w := startupPolicyWiring(t, pool, root, "database", "envpack")
	require.NoError(t, os.Remove(filepath.Join(root, "legacy", "manifest.json")))
	_, err = startGuardPackBootstrapGateway(t, w)
	require.Error(t, err)
	require.Equal(t, row, guardPackBootstrapRow(t, pool))
}

func TestGuardPackStartupPolicyEnvOverridesPinned_Integration(t *testing.T) {
	pool := startupPolicyPool(t)
	cas := policystore.NewGuardPolicyCAS(pool)
	root := t.TempDir()
	writeVersionedPack(t, root, "golden", "1", "GOLDEN123")
	writeVersionedPack(t, root, "alpha", "2", "ALPHA123")
	goldenDigest := startupManifestHash(t, root, "golden")
	alphaDigest := startupManifestHash(t, root, "alpha")
	w := startupPolicyWiring(t, pool, root, "database", "golden")
	assertGuardPackBootstrapEgress(t, w, "GOLDEN123", "ALPHA123")
	admin := mustHydrated(t, t.Context(), cas, root)
	_, err := stageAndActivate(t, admin, root, "alpha")
	require.NoError(t, err)
	pinned, err := cas.ActiveGuardPackState(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 2, pinned.Revision)
	require.Equal(t, "alpha@2", pinned.ActiveVersion)
	require.Equal(t, alphaDigest, pinned.ActiveManifestSHA256)
	require.Equal(t, "golden@1", pinned.PreviousVersion)
	require.Equal(t, goldenDigest, pinned.PreviousManifestSHA256)

	t.Setenv("YABANIN_GUARD_PACK_STARTUP", "env")
	assertGuardPackBootstrapEgress(t, w, "GOLDEN123", "ALPHA123")
	selected, err := cas.ActiveGuardPackState(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 3, selected.Revision)
	require.Equal(t, "golden@1", selected.ActiveVersion)
	require.Equal(t, goldenDigest, selected.ActiveManifestSHA256)
	require.Equal(t, "alpha@2", selected.PreviousVersion)
	require.Equal(t, alphaDigest, selected.PreviousManifestSHA256)
	row := guardPackBootstrapRow(t, pool)
	assertGuardPackBootstrapEgress(t, w, "GOLDEN123", "ALPHA123")
	require.Equal(t, row, guardPackBootstrapRow(t, pool))

	writeVersionedPack(t, root, "golden", "1", "ALTERED123")
	require.NotEqual(t, goldenDigest, startupManifestHash(t, root, "golden"))
	_, err = startGuardPackBootstrapGateway(t, w)
	require.Error(t, err)
	require.Equal(t, row, guardPackBootstrapRow(t, pool))
	after, err := cas.ActiveGuardPackState(t.Context())
	require.NoError(t, err)
	require.Equal(t, selected, after)
}

func TestGuardPackStartupPolicyBuiltinRollback_Integration(t *testing.T) {
	pool := startupPolicyPool(t)
	root := t.TempDir()
	writeVersionedPack(t, root, "golden", "1", "GOLDEN123")
	w := startupPolicyWiring(t, pool, root, "database", "golden")
	assertGuardPackBootstrapEgress(t, w, "GOLDEN123", "ALPHA123")
	ctx := t.Context()
	cas := policystore.NewGuardPolicyCAS(pool)
	require.NoError(t, mustHydrated(t, ctx, cas, root).Rollback(ctx))
	before := guardPackBootstrapRow(t, pool)
	t.Setenv("YABANIN_GUARD_PACK_MODE", "shadow")
	assertGuardPackBootstrapEgress(t, w, "card 4242 4242 4242 4242", "GOLDEN123")
	require.Equal(t, before, guardPackBootstrapRow(t, pool))
	t.Setenv("YABANIN_GUARD_PACK_MODE", "")
	t.Setenv("YABANIN_GUARD_PACK_STARTUP", "env")
	assertGuardPackBootstrapEgress(t, w, "GOLDEN123", "ALPHA123")
	choice, err := cas.ActiveGuardPackState(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 3, choice.Revision)
	require.Equal(t, "golden@1", choice.ActiveVersion)
	require.Equal(t, "core", choice.PreviousVersion)
	require.Equal(t, startupManifestHash(t, root, "golden"), choice.ActiveManifestSHA256)
}

func TestGuardPackStartupPolicyUnsetDirectory_Integration(t *testing.T) {
	pool := startupPolicyPool(t)
	root := t.TempDir()
	w := startupPolicyWiring(t, pool, "", "database", "")
	_, err := startGuardPackBootstrapGateway(t, w)
	require.NoError(t, err)
	writeVersionedPack(t, root, "golden", "1", "GOLDEN123")
	w = startupPolicyWiring(t, pool, root, "database", "golden")
	assertGuardPackBootstrapEgress(t, w, "GOLDEN123", "ALPHA123")
	row := guardPackBootstrapRow(t, pool)
	t.Setenv("YABANIN_GUARD_PACK_DIR", "")
	for _, mode := range []string{"database", "env"} {
		t.Setenv("YABANIN_GUARD_PACK_STARTUP", mode)
		gw, err := startGuardPackBootstrapGateway(t, w)
		require.ErrorContains(t, err, "YABANIN_GUARD_PACK_DIR")
		require.Nil(t, gw.guardWatch)
		require.Equal(t, row, guardPackBootstrapRow(t, pool))
	}
	cas := policystore.NewGuardPolicyCAS(pool)
	require.NoError(t, mustHydrated(t, t.Context(), cas, root).Rollback(t.Context()))
	t.Setenv("YABANIN_GUARD_PACK_STARTUP", "database")
	_, err = startGuardPackBootstrapGateway(t, w)
	require.NoError(t, err)
}
