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

const (
	offlineRatesPrevious = "../pricing/testdata/offline-rates-prev.pack.json"
	offlineRatesNext     = "../pricing/testdata/offline-rates-next.pack.json"
)

func TestPricingVerifyOfflineRates(t *testing.T) {
	stdout, stderr, err := runPricingVerifyArgs(t, "pricing", "verify",
		"--pack", offlineRatesNext, "--previous", offlineRatesPrevious, "--json")
	require.NoError(t, err)
	require.Empty(t, stderr)
	require.JSONEq(t, `{
		"verified": true,
		"models": 3,
		"token_rates": {"known": 1, "free": 1, "unknown": 1},
		"catalog_version": "offline-v2",
		"catalog_digest": "cc5c382afa2fd10282f54f8d6589863c3b56ba226182fb03e25058936189f6bc",
		"pack_sha256": "d835985a339545bfe2261f3f06f0ef830e4ea9e8b69875e2a775f505efb79222",
		"pack_schema_version": 1,
		"generated_at": "2026-01-11",
		"previous": "verified",
		"previous_digest": "0f07e53099ed6baf307f5fabdd34ca3d0fda7892abb76fd9f2a1a2ead3b06de5"
	}`, stdout)
}

func TestPricingVerifyOfflineRatesRefusesInvalidPack(t *testing.T) {
	body, err := os.ReadFile(offlineRatesNext)
	require.NoError(t, err)
	tampered := bytes.Replace(body, []byte(`"amount": 2.5`), []byte(`"amount": 9.5`), 1)
	require.NotEqual(t, body, tampered)
	dir := t.TempDir()
	badPath := filepath.Join(dir, "tampered.pack.json")
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	require.NoError(t, root.WriteFile("tampered.pack.json", tampered, 0o600))

	for _, tc := range []struct{ name, pack, previous, wantErr string }{
		{"changed rate", badPath, offlineRatesPrevious, "pack_sha256 mismatch"},
		{"wrong sealed predecessor", offlineRatesNext, offlineRatesNext, "catalog chain: next supersedes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, _, err := runPricingVerifyArgs(t, "pricing", "verify",
				"--pack", tc.pack, "--previous", tc.previous, "--json")
			require.ErrorContains(t, err, tc.wantErr)
			require.Empty(t, stdout)
		})
	}
}

func TestCountRefTokenRates(t *testing.T) {
	zero, positive := 0.0, 2.5
	for _, tc := range []struct {
		name  string
		rates []pricing.RefRate
		want  refTokenRateCounts
	}{
		{"absent output", []pricing.RefRate{{Axis: pricing.AxisInput, Amount: &zero}}, refTokenRateCounts{Unknown: 1}},
		{"mixed amounts", []pricing.RefRate{
			{Axis: pricing.AxisOutput, Amount: &positive},
			{Axis: pricing.AxisInput, Amount: &zero},
		}, refTokenRateCounts{Known: 1}},
		{"nonzero cache does not change the free pair", []pricing.RefRate{
			{Axis: pricing.AxisInput, Amount: &zero},
			{Axis: pricing.AxisOutput, Amount: &zero},
			{Axis: pricing.AxisCacheRead, Amount: &positive},
		}, refTokenRateCounts{Free: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, countRefTokenRates([]pricing.RefModel{{Rates: tc.rates}}))
		})
	}
}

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
