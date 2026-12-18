package trcli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/pricing"
)

func TestPricingVerifyPreviousAndJSON(t *testing.T) {
	dir := t.TempDir()

	p1 := refPackBuild(t, dir, "p1", "0.1.0-verify", "", 2.0)
	d1 := mustDigestOf(t, p1)
	p2 := refPackBuild(t, dir, "p2", "0.2.0-verify", d1, 2.5)
	pack2, cat2 := refPackLoad(t, p2)

	t.Run("valid chain reports verified predecessor", func(t *testing.T) {
		stdout, stderr, err := runPricingVerifyArgs(t, "pricing", "verify",
			"--pack", p2, "--previous", p1, "--json")
		require.NoError(t, err)
		require.Empty(t, stderr)

		var report refPackVerifyReport
		require.NoError(t, json.Unmarshal([]byte(stdout), &report),
			"--json must emit exactly one parseable document")
		require.True(t, report.Verified)
		require.Equal(t, len(cat2.Models), report.Models)
		require.Equal(t, cat2.Version, report.CatalogVersion)
		require.Equal(t, pack2.CatalogDigest, report.CatalogDigest)
		require.Equal(t, pack2.PackSHA256, report.PackSHA256)
		require.Equal(t, pricing.RefPackSchemaVersion, report.PackSchemaVersion)
		require.Equal(t, cat2.GeneratedAt, report.GeneratedAt)
		require.Equal(t, refPackPrevVerified, report.Previous)
		require.Equal(t, d1, report.PreviousDigest)
	})

	t.Run("corrupt pack refuses with no output", func(t *testing.T) {
		bad := refPackCorrupt(t, dir, "corrupt-target.pack.json", refPackBuild(t, dir, "corrupt-src", "0.1.0-verify", "", 2.0))
		for _, extra := range [][]string{{}, {"--json"}} {
			stdout, _, err := runPricingVerifyArgs(t, append([]string{"pricing", "verify", "--pack", bad}, extra...)...)
			require.Error(t, err, "mode %v: tampered input must be refused", extra)
			require.Empty(t, stdout, "mode %v: a failed verify must not emit a positive result", extra)
		}
	})

	t.Run("invalid predecessor refuses with no output", func(t *testing.T) {
		badPrev := refPackCorrupt(t, dir, "corrupt-prev.pack.json", p1)
		for _, extra := range [][]string{{}, {"--json"}} {
			stdout, _, err := runPricingVerifyArgs(t, append([]string{"pricing", "verify", "--pack", p2, "--previous", badPrev}, extra...)...)
			require.Error(t, err, "mode %v: an invalid predecessor must be refused", extra)
			require.Empty(t, stdout, "mode %v: a failed verify must not emit a positive result", extra)
		}
	})

	t.Run("wrong predecessor refuses with no output", func(t *testing.T) {
		other := refPackBuild(t, dir, "other", "0.1.0-verify", "", 9.0)
		require.NotEqual(t, d1, mustDigestOf(t, other))
		for _, extra := range [][]string{{}, {"--json"}} {
			stdout, _, err := runPricingVerifyArgs(t, append([]string{"pricing", "verify", "--pack", p2, "--previous", other}, extra...)...)
			require.Error(t, err, "mode %v: a mismatched supersedes chain must be refused", extra)
			require.Empty(t, stdout, "mode %v: a failed verify must not emit a positive result", extra)
		}
	})

	t.Run("a root catalog cannot claim a predecessor", func(t *testing.T) {
		stdout, _, err := runPricingVerifyArgs(t, "pricing", "verify", "--pack", p1, "--previous", p2, "--json")
		require.Error(t, err)
		require.Empty(t, stdout)
	})

	t.Run("explicit empty predecessor cannot skip the chain check", func(t *testing.T) {
		stdout, _, err := runPricingVerifyArgs(t, "pricing", "verify", "--pack", p2, "--previous=", "--json")
		require.Error(t, err)
		require.Empty(t, stdout)
	})

	t.Run("no predecessor reports not_requested", func(t *testing.T) {
		stdout, stderr, err := runPricingVerifyArgs(t, "pricing", "verify", "--pack", p2, "--json")
		require.NoError(t, err)
		require.Empty(t, stderr)

		var report refPackVerifyReport
		require.NoError(t, json.Unmarshal([]byte(stdout), &report))
		require.True(t, report.Verified)
		require.Equal(t, refPackPrevNotRequested, report.Previous)
		require.Empty(t, report.PreviousDigest)
	})

	t.Run("legacy human output is unchanged", func(t *testing.T) {
		stdout, stderr, err := runPricingVerifyArgs(t, "pricing", "verify", "--pack", p2)
		require.NoError(t, err)
		require.Empty(t, stderr)
		require.Equal(t, fmt.Sprintf(
			"catalog: yabanin-catalog@%s %s sha256:%s\nmodels: %d\npack_sha256: %s\nschema_version: %d\n",
			cat2.Version, cat2.GeneratedAt, pack2.CatalogDigest, len(cat2.Models), pack2.PackSHA256, pack2.PackSchemaVersion), stdout,
			"the default output must stay byte-identical to the pre-flag behavior")

		stdoutPrev, stderrPrev, err := runPricingVerifyArgs(t, "pricing", "verify", "--pack", p2, "--previous", p1)
		require.NoError(t, err)
		require.Empty(t, stderrPrev)
		require.Equal(t, stdout+"previous: verified "+d1+"\n", stdoutPrev)
	})
}

func TestPricingVerifyRejectsMissingIntermediateDirectory(t *testing.T) {
	dir := t.TempDir()
	previous := refPackBuild(t, dir, "p1", "0.1.0-verify", "", 2.0)
	pack := refPackBuild(t, dir, "p2", "0.2.0-verify", mustDigestOf(t, previous), 2.5)
	_, _, err := runPricingVerifyArgs(t, "pricing", "verify", "--pack", pack, "--previous", previous, "--json")
	require.NoError(t, err)

	sep := string(filepath.Separator)
	missingPrefix := dir + sep + "missing" + sep + ".." + sep
	for _, tc := range []struct {
		flag     string
		pack     string
		previous string
	}{
		{"--pack", missingPrefix + filepath.Base(pack), previous},
		{"--previous", pack, missingPrefix + filepath.Base(previous)},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			stdout, _, err := runPricingVerifyArgs(t, "pricing", "verify",
				"--pack", tc.pack, "--previous", tc.previous, "--json")
			require.Error(t, err)
			require.Empty(t, stdout)
		})
	}
}

func runPricingVerifyArgs(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	root := RootCommand()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(args)
	err := root.Execute()
	return stdout.String(), stderr.String(), err
}

func refPackBuild(t *testing.T, dir, name, version, supersedes string, amt float64) string {
	t.Helper()
	catalog := filepath.Join(dir, name+".catalog.json")
	require.NoError(t, os.WriteFile(catalog, refPackCLIFixture(t, version, supersedes, amt), 0o600))
	pack := filepath.Join(dir, name+".pack.json")
	_, _, err := runPricingVerifyArgs(t, "pricing", "pack", "--catalog", catalog, "--out", pack, "--notice", "verify test")
	require.NoError(t, err)
	return pack
}

func refPackLoad(t *testing.T, path string) (*pricing.RefPack, pricing.Catalog) {
	t.Helper()
	body, err := os.ReadFile(filepath.Clean(path))
	require.NoError(t, err)
	pack, cat, err := pricing.LoadRefPack(body)
	require.NoError(t, err)
	return pack, cat
}

func refPackCorrupt(t *testing.T, dir, name, src string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Clean(src))
	require.NoError(t, err)
	flip := bytes.Index(body, []byte(`"fixture-model"`))
	require.Positive(t, flip)
	body[flip+1] = 'F'
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	require.NoError(t, root.WriteFile(name, body, 0o600))
	return filepath.Join(dir, name)
}
