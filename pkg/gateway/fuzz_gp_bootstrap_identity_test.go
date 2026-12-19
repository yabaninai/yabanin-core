package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/stretchr/testify/require"
)

func fuzzGpBootstrapIdentity(f *fuzzSeedRegistrar) {
	f.Helper()
	gpGapDispatch(f, gpBootstrapIdentityRenamed, gpBootstrapIdentityMalformed, gpBootstrapIdentityRoot,
		gpBootstrapIdentityVersion, gpBootstrapIdentityLegacy, gpSuppliedMismatch, gpSuppliedLocal)
}

func gpBootstrapIdentityRenamed(t *testing.T, text string) {
	t.Helper()
	sample := guardPackNoDBSample + "-" + text[:min(len(text), 10)]
	root := gpBootstrapIdentityFixture(t, sample)
	golden := filepath.Join(root, "golden")
	renamed := filepath.Join(root, "renamed")
	require.NoError(t, os.Rename(golden, renamed))
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "decoy,renamed")
	gpBootstrapIdentityRefused(t, `pack ID "golden" does not match directory "renamed"`)

	require.NoError(t, os.Rename(renamed, golden))
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "golden")
	gw, err := gpBootstrapIdentityLoad(t)
	require.NoError(t, err)
	require.NotNil(t, gw.guardLifecycle)
	out, err := gw.applyEgressGuards([]byte(sample))
	require.ErrorIs(t, err, guardhooks.ErrDenied)
	require.Nil(t, out)
	out, err = gw.applyEgressGuards([]byte(guardPackNoDBDecoy))
	require.NoError(t, err)
	require.Equal(t, guardPackNoDBDecoy, string(out))
}

func gpBootstrapIdentityMalformed(t *testing.T, text string) {
	t.Helper()
	root := gpBootstrapIdentityFixture(t, guardPackNoDBSample)
	manifest := filepath.Join(root, "golden", "manifest.json")
	truncated := `{"pack_id":"golden","pack_version":"` + text + `"`
	require.NoError(t, os.WriteFile(manifest, []byte(truncated), 0o600))
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "decoy,golden")
	gpBootstrapIdentityRefused(t, "guard pack manifest: decode")
}

func gpBootstrapIdentityRoot(t *testing.T, text string) {
	t.Helper()
	root := t.TempDir()
	id := string(filepath.Separator)
	require.Equal(t, root, filepath.Join(root, id))
	writeVersionedPack(t, root, id, "1", regexp.QuoteMeta(text))
	signedWiringEnv(t, root, "")
	t.Setenv(guardPackNoDBStartupEnv, "database")
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", id)
	gpBootstrapIdentityRefused(t, "invalid active pack ID")
	_, err := resolveDurableGuardPackSources(root, id+"@1", nil)
	require.ErrorContains(t, err, "malformed durable guard pack identity")
}

func gpBootstrapIdentityVersion(t *testing.T, text string) {
	t.Helper()
	root := t.TempDir()
	writeVersionedPack(t, root, "alpha", text+",extra", guardPackNoDBSample)
	signedWiringEnv(t, root, "")
	t.Setenv(guardPackNoDBStartupEnv, "env")
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "alpha")
	gpBootstrapIdentityRefused(t, "invalid version")
}

func gpBootstrapIdentityLegacy(t *testing.T, text string) {
	t.Helper()
	root := t.TempDir()
	const id, version = "legacy ", " 1@next"
	writeVersionedPack(t, root, id, version, regexp.QuoteMeta(text))
	sources, err := resolveDurableGuardPackSources(root, "legacy @ 1@next", nil)
	require.NoError(t, err)
	hook, err := guardhooks.LoadPackHook(guardhooks.ModeDeny, sources)
	require.NoError(t, err)
	assertGuardPackRevisionEffects(t, hook, "restored legacy pack", text, guardPackNoDBDecoy)
}

func gpBootstrapIdentityFixture(t *testing.T, sample string) string {
	t.Helper()
	root := t.TempDir()
	writeVersionedPack(t, root, "golden", "1", "^"+regexp.QuoteMeta(sample)+"$")
	writeVersionedPack(t, root, "decoy", "1", "^"+guardPackNoDBDecoy+"$")
	signedWiringEnv(t, root, "")
	t.Setenv(guardPackNoDBStartupEnv, "env")
	return root
}

func gpBootstrapIdentityRefused(t *testing.T, reason string) {
	t.Helper()
	gw, err := gpBootstrapIdentityLoad(t)
	require.ErrorContains(t, err, reason)
	require.Nil(t, gw.guardLifecycle)
	require.NotNil(t, gw.guardHooks)
	require.Empty(t, gw.guardHooks.ManifestSHA256())
	require.Nil(t, gw.guardWatch)
}

func gpBootstrapIdentityLoad(t *testing.T) (*gateway, error) {
	t.Helper()
	w := &gatewayWiring{l: testLogger()}
	w.cfg.GuardMode = "deny"
	gw := &gateway{gatewayCore: gatewayCore{log: w.l}}
	return gw, loadGuardHooks(t.Context(), w, gw)
}
