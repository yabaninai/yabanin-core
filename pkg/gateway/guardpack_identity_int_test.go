package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policystore"
)

func TestGuardPackBootstrapDirectoryIdentity_Integration(t *testing.T) {
	for _, policy := range []string{"database", "env"} {
		t.Run(policy, func(t *testing.T) {
			pool := startupPolicyPool(t)
			assertNoRow := func() {
				t.Helper()
				var count int64
				require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM guard_pack_state`).Scan(&count))
				require.Zero(t, count, "expected no durable guard pack selection")
			}
			assertNoRow()
			root := t.TempDir()
			const golden, beta, alpha = "IDENTITY_GOLDEN", "IDENTITY_BETA", "IDENTITY_ALPHA"
			writeVersionedPack(t, root, "golden", "1", golden)
			w := startupPolicyWiring(t, pool, root, "database", "golden")
			previous, previousDigest, revision := "core", "", 1
			var before string
			if policy == "env" {
				assertGuardPackBootstrapEgress(t, w, golden, beta)
				before = guardPackBootstrapRow(t, pool)
				previous, previousDigest, revision = "golden@1", startupManifestHash(t, root, "golden"), 2
				priv, pub := signingKeyFixture(t)
				writeSignedGuardPackFixture(t, root, "beta", "1", beta, priv, "release")
				t.Setenv("YABANIN_GUARD_PACK_VERIFY_KEYS_DIR", writeVerifierKeyDir(t, "release", pub))
			} else {
				writeVersionedPack(t, root, "beta", "1", beta)
			}

			betaDir, alphaDir := filepath.Join(root, "beta"), filepath.Join(root, "alpha")
			require.NoError(t, os.Rename(betaDir, alphaDir))
			t.Setenv("YABANIN_GUARD_PACK_STARTUP", policy)
			t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "alpha")
			gw, err := startGuardPackBootstrapGateway(t, w)
			require.ErrorContains(t, err, `pack ID "beta" does not match directory "alpha"`)
			require.Nil(t, gw.guardLifecycle)
			require.Nil(t, gw.guardWatch)
			require.NotNil(t, gw.guardHooks)
			require.Empty(t, gw.guardHooks.ManifestSHA256())
			if policy == "env" {
				require.Equal(t, before, guardPackBootstrapRow(t, pool), "refused override changed the selected row")
			} else {
				assertNoRow()
			}

			require.NoError(t, os.Rename(alphaDir, betaDir))
			writeVersionedPack(t, root, "alpha", "1", alpha)
			assertGuardPackBootstrapEgress(t, w, alpha, beta+" "+golden)

			state, err := policystore.NewGuardPolicyCAS(pool).ActiveGuardPackState(t.Context())
			require.NoError(t, err)
			require.EqualValues(t, revision, state.Revision)
			require.Equal(t, "alpha@1", state.ActiveVersion)
			require.Equal(t, startupManifestHash(t, root, "alpha"), state.ActiveManifestSHA256)
			require.Equal(t, previous, state.PreviousVersion)
			require.Equal(t, previousDigest, state.PreviousManifestSHA256)

			row := guardPackBootstrapRow(t, pool)
			t.Setenv("YABANIN_GUARD_PACK_STARTUP", "database")
			t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "beta")
			assertGuardPackBootstrapEgress(t, w, alpha, beta+" "+golden)
			require.Equal(t, row, guardPackBootstrapRow(t, pool))
		})
	}
}
