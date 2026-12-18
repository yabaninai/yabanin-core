package cli

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policystore"
)

func TestGuardPackBootstrapRefusesAmbiguousIdentity_Integration(t *testing.T) {
	for _, tc := range []struct {
		name    string
		id      string
		version string
	}{
		{name: "at-in-id", id: "alpha@beta", version: "1"},
		{name: "comma-in-version", id: "alpha", version: "1,next"},
		{name: "trailing-space-in-version", id: "alpha", version: "1 "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := startupPolicyPool(t)
			root := t.TempDir()
			const golden, candidate = "ROUNDTRIP_GOLDEN", "ROUNDTRIP_CANDIDATE"
			writeVersionedPack(t, root, "golden", "1", golden)
			writeVersionedPack(t, root, tc.id, tc.version, candidate)
			digest := startupManifestHash(t, root, "golden")
			w := startupPolicyWiring(t, pool, root, "database", "golden")
			assertGuardPackBootstrapEgress(t, w, golden, candidate)
			state, err := policystore.NewGuardPolicyCAS(pool).ActiveGuardPackState(t.Context())
			require.NoError(t, err)
			require.Equal(t, "golden@1", state.ActiveVersion)
			require.Equal(t, digest, state.ActiveManifestSHA256)
			pinned := guardPackBootstrapRow(t, pool)

			t.Setenv("YABANIN_GUARD_PACK_STARTUP", "env")
			t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", tc.id)
			gw, err := startGuardPackBootstrapGateway(t, w)
			require.Error(t, err, "env startup accepted %q with version %q", tc.id, tc.version)
			require.Nil(t, gw.guardLifecycle)
			require.Nil(t, gw.guardWatch)
			require.NotNil(t, gw.guardHooks)
			require.Empty(t, gw.guardHooks.ManifestSHA256())
			require.Equal(t, pinned, guardPackBootstrapRow(t, pool), "refused override changed the pinned row")

			t.Setenv("YABANIN_GUARD_PACK_STARTUP", "database")
			assertGuardPackBootstrapEgress(t, w, golden, candidate)
			require.Equal(t, pinned, guardPackBootstrapRow(t, pool), "database-mode restart changed the pinned row")
		})
	}
}

func TestGuardPackBootstrapRefusesStoredRootAlias_Integration(t *testing.T) {
	pool := startupPolicyPool(t)
	root := t.TempDir()
	id := string(filepath.Separator)
	require.Equal(t, root, filepath.Join(root, id))
	writeVersionedPack(t, root, id, "1", "ROOT_ALIAS")
	_, err := pool.Exec(t.Context(), `INSERT INTO guard_pack_state (id, active_version, previous_version) VALUES (1, $1, 'core')`, id+"@1")
	require.NoError(t, err)
	row := guardPackBootstrapRow(t, pool)
	w := startupPolicyWiring(t, pool, root, "database", "unused")
	gw, err := startGuardPackBootstrapGateway(t, w)
	require.ErrorContains(t, err, "malformed durable guard pack identity")
	require.Nil(t, gw.guardLifecycle)
	require.Nil(t, gw.guardWatch)
	require.Equal(t, row, guardPackBootstrapRow(t, pool))
}

func TestGuardPackBootstrapRoundTripsVersionWithAt_Integration(t *testing.T) {
	pool := startupPolicyPool(t)
	root := t.TempDir()
	const alpha, golden = "ROUNDTRIP_ALPHA", "ROUNDTRIP_GOLDEN"
	writeVersionedPack(t, root, "alpha", "1@next", alpha)
	writeVersionedPack(t, root, "golden", "1", golden)
	digest := startupManifestHash(t, root, "alpha")
	w := startupPolicyWiring(t, pool, root, "env", "alpha")
	assertGuardPackBootstrapEgress(t, w, alpha, golden)

	state, err := policystore.NewGuardPolicyCAS(pool).ActiveGuardPackState(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, state.Revision)
	require.Equal(t, "alpha@1@next", state.ActiveVersion)
	require.Equal(t, digest, state.ActiveManifestSHA256)
	require.Equal(t, "core", state.PreviousVersion)
	require.Empty(t, state.PreviousManifestSHA256)
	pinned := guardPackBootstrapRow(t, pool)

	t.Setenv("YABANIN_GUARD_PACK_STARTUP", "database")
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "golden")
	assertGuardPackBootstrapEgress(t, w, alpha, golden)
	require.Equal(t, pinned, guardPackBootstrapRow(t, pool))
}
