package cli

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
)

func TestGuardPackStartupRejectsAmbiguousSuppliedPack_Integration(t *testing.T) {
	pool := startupPolicyPool(t)
	ctx, root, log := t.Context(), t.TempDir(), testLogger()
	const startup, keyID = "YABANIN_GUARD_PACK_STARTUP", "fixture-author"
	const golden, candidate = "GOLDEN123", "CANDIDATE123"
	priv, pub := signingKeyFixture(t)
	verifier, configured, err := guardhooks.NewVerifierFromConfig(writeVerifierKeyDir(t, keyID, pub), nil)
	require.NoError(t, err)
	require.True(t, configured)

	writeSignedGuardPackFixture(t, root, "golden", "1", golden, priv, keyID)
	// A comma in the version is indistinguishable from a pack separator in storage.
	writeSignedGuardPackFixture(t, root, "candidate", "2,rc1", candidate, priv, keyID)
	supplied := testPackSources(t, root, "candidate")

	t.Setenv(startup, "database")
	initial, err := ReconcileGuardPackLifecycle(ctx, pool, log, guardhooks.ModeDeny, root, testPackSources(t, root, "golden"), verifier)
	require.NoError(t, err)
	require.NotNil(t, initial)
	assertGuardPackRevisionEffects(t, initial.ActiveHook(), "signed bootstrap", golden, candidate)
	pinned, err := policystore.NewGuardPolicyCAS(pool).ActiveGuardPackState(ctx)
	require.NoError(t, err)
	require.Equal(t, guardhooks.PackRevision{
		Version: "golden@1", Revision: 1, ManifestSHA256: startupManifestHash(t, root, "golden"),
	}, pinned.Selection())
	row := guardPackBootstrapRow(t, pool)

	resumed, err := ReconcileGuardPackLifecycle(ctx, pool, log, guardhooks.ModeDeny, root, supplied, verifier)
	require.NoError(t, err)
	require.NotNil(t, resumed)
	assertGuardPackRevisionEffects(t, resumed.ActiveHook(), "database startup", golden, candidate)
	require.Equal(t, row, guardPackBootstrapRow(t, pool), "database startup changed the pinned row")

	t.Setenv(startup, "env")
	refused, err := ReconcileGuardPackLifecycle(ctx, pool, log, guardhooks.ModeDeny, root, supplied, verifier)
	require.Equal(t, row, guardPackBootstrapRow(t, pool), "env startup changed the pinned row")
	require.ErrorContains(t, err, "invalid version")
	require.Nil(t, refused)

	writeSignedGuardPackFixture(t, root, "candidate", "2@rc1", candidate, priv, keyID)
	replacement := testPackSources(t, root, "candidate")
	selected, err := ReconcileGuardPackLifecycle(ctx, pool, log, guardhooks.ModeDeny, root, replacement, verifier)
	require.NoError(t, err)
	assertGuardPackRevisionEffects(t, selected.ActiveHook(), "signed replacement", candidate, golden)
	t.Setenv(startup, "database")
	restarted, err := ReconcileGuardPackLifecycle(ctx, pool, log, guardhooks.ModeDeny, root, nil, verifier)
	require.NoError(t, err)
	assertGuardPackRevisionEffects(t, restarted.ActiveHook(), "signed restart", candidate, golden)
	require.Equal(t, startupManifestHash(t, root, "candidate"), restarted.ActiveHook().ManifestSHA256())
}
