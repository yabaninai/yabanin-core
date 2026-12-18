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
	gpGapDispatch(f, gpBootstrapIdentityRenamed, gpBootstrapIdentityMalformed)
}

func gpBootstrapIdentityRenamed(t *testing.T, text string) {
	t.Helper()
	sample := guardPackNoDBSample + "-" + text[:min(len(text), 10)]
	root := gpBootstrapIdentityFixture(t, sample)
	golden := filepath.Join(root, "golden")
	renamed := filepath.Join(root, "renamed")
	require.NoError(t, os.Rename(golden, renamed))
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "renamed")
	gpBootstrapIdentityRefused(t)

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
	gpBootstrapIdentityRefused(t)
}

func gpBootstrapIdentityFixture(t *testing.T, sample string) string {
	t.Helper()
	root := t.TempDir()
	writeVersionedPack(t, root, "golden", "1", "^"+regexp.QuoteMeta(sample)+"$")
	writeVersionedPack(t, root, "decoy", "1", "^"+guardPackNoDBDecoy+"$")
	signedWiringEnv(t, root, "")
	t.Setenv(guardPackNoDBStartupEnv, "env")
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "golden")
	return root
}

func gpBootstrapIdentityRefused(t *testing.T) {
	t.Helper()
	gw, err := gpBootstrapIdentityLoad(t)
	require.Error(t, err)
	require.Nil(t, gw.guardLifecycle)
}

func gpBootstrapIdentityLoad(t *testing.T) (*gateway, error) {
	t.Helper()
	w := &gatewayWiring{l: testLogger()}
	w.cfg.GuardMode = "deny"
	gw := &gateway{gatewayCore: gatewayCore{log: w.l}}
	return gw, loadGuardHooks(t.Context(), w, gw)
}
