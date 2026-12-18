package trcli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const coverageInputCanary = "coverage-stdin-canary"

func assertCoverageDenied(t *testing.T, args ...string) {
	t.Helper()
	cmd := RootCommand()
	in := new(unexpectedPackInput)
	var out, stderr bytes.Buffer
	cmd.SetIn(in)
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"evaluate", "pack"}, args...))
	err := cmd.Execute()
	const diagnostic = "pack preview: invalid input or evaluation failed"
	if err == nil || err.Error() != diagnostic || in.read || out.Len() != 0 || stderr.String() != "Error: "+diagnostic+"\n" {
		t.Fatalf("want safe denial before stdin with no output: error=%v read=%t stdout=%q stderr=%q", err, in.read, out.String(), stderr.String())
	}
}

func writeCoverageClaim(t *testing.T) (string, string) {
	t.Helper()
	path, _ := writePreviewFixture(t)
	// These compact bytes are the canonical signature payload, without the envelope.
	payload := fmt.Sprintf(`{"schema_version":"guardpacks.v1","pack_id":"example.pack","pack_version":"1.0","runtime_api":"guardrails.v1",`+
		`"files":[{"path":"detector.json","sha256":"%x"}],`+
		`"coverage":[{"rule_id":"a-rule","ev_ids":["EV-A04"],"evidence_test":"CoverageEvidenceCanary"}]}`, sha256.Sum256([]byte(previewFixture)))
	writePreviewTestFile(t, path, payload)
	return path, payload
}

func coverageDigestFlag(payload string) string {
	return fmt.Sprintf("--expected-digest=%x", sha256.Sum256([]byte(payload)))
}

func requireCoverageAccepted(t *testing.T, args ...string) {
	t.Helper()
	if _, _, err := executePackPreview(coverageInputCanary, args...); err != nil {
		t.Fatal("valid coverage control was rejected")
	}
}

func TestEvaluatePackCoverageRejectOptions(t *testing.T) {
	public, private := trustKey(t)
	other, _ := trustKey(t)
	path, payload := writeCoverageClaim(t)
	manifest, pin, key := "--manifest="+path, coverageDigestFlag(payload), "--trusted-key=signer="+hex.EncodeToString(public)
	base := []string{"--coverage", manifest, pin, key}
	t.Run("unsigned", func(t *testing.T) { assertCoverageDenied(t, base...) })
	signTrustFixture(t, path, "signer", private)
	requireCoverageAccepted(t, base...)
	previous, previousDigest := writeCompareFixture(t, "example.pack", "0.9", previewFixture)
	signTrustFixture(t, previous, "signer", private)
	prev, prevPin := "--previous-manifest="+previous, "--expected-previous-digest="+previousDigest
	for name, args := range map[string][]string{
		"duplicate boolean value": append(base, "--coverage=true"),
		"persistent flag":         append(base, "--base-url=https://unused.invalid"),
		"preview flag":            append(base, "--preview-stdin"),
		"import flag":             append(base, "--import-dir=unused"),
		"repeated coverage":       append(base, "--coverage"),
		"empty coverage":          {"--coverage=", manifest, pin, key},
		"empty manifest":          {"--coverage", "--manifest=", pin, key},
		"empty key":               {"--coverage", manifest, pin, "--trusted-key="},
		"empty pin":               {"--coverage", manifest, "--expected-digest=", key},
		"false coverage":          {"--coverage=false", manifest, pin, key},
		"repeated manifest":       append(base, manifest),
		"repeated digest":         append(base, pin),
		"repeated trust":          append(base, key),
		"missing manifest":        {"--coverage", pin, key},
		"missing file":            {"--coverage", manifest + "-missing", pin, key},
		"missing digest":          {"--coverage", manifest, key},
		"missing trust":           {"--coverage", manifest, pin},
		"wrong signer":            {"--coverage", manifest, pin, "--trusted-key=other=" + hex.EncodeToString(public)},
		"wrong public key":        {"--coverage", manifest, pin, "--trusted-key=signer=" + hex.EncodeToString(other)},
		"wrong digest":            {"--coverage", manifest, coverageDigestFlag(previewFixture), key},
		"uppercase digest":        {"--coverage", manifest, "--expected-digest=" + strings.ToUpper(strings.TrimPrefix(pin, "--expected-digest=")), key},
		"malformed digest":        {"--coverage", manifest, "--expected-digest=invalid-digest-canary", key},
		"previous manifest":       append(base, prev),
		"previous digest":         append(base, prevPin),
		"both previous flags":     append(base, prev, prevPin),
		"positional argument":     append(base, "positional-canary"),
		"extra flag":              append(base, "--extra=extra-flag-canary"),
	} {
		t.Run(name, func(t *testing.T) { assertCoverageDenied(t, args...) })
	}
}

func TestEvaluatePackCoverageRejectInvalidDetector(t *testing.T) {
	public, private := trustKey(t)
	broken := strings.Replace(previewFixture, "TOKEN_[0-9]+", "[", 1)
	path, digest := writeCompareFixture(t, "example.pack", "1.0", broken)
	signTrustFixture(t, path, "signer", private)
	assertCoverageDenied(t, "--coverage", "--manifest", path, "--trusted-key", "signer="+hex.EncodeToString(public), "--expected-digest", digest)
}

func TestEvaluatePackCoverageRejectTampering(t *testing.T) {
	public, private := trustKey(t)
	path, payload := writeCoverageClaim(t)
	manifest, key := "--manifest="+path, "--trusted-key=signer="+hex.EncodeToString(public)
	signTrustFixture(t, path, "signer", private)
	requireCoverageAccepted(t, "--coverage", manifest, coverageDigestFlag(payload), key)
	detector := filepath.Join(filepath.Dir(path), "detector.json")
	t.Run("detector bytes", func(t *testing.T) {
		writePreviewTestFile(t, detector, strings.Replace(previewFixture, "TOKEN_", "TAMPERED_", 1))
		assertCoverageDenied(t, "--coverage", manifest, coverageDigestFlag(payload), key)
	})
	writePreviewTestFile(t, detector, previewFixture)
	t.Run("declaration with recomputed pin", func(t *testing.T) {
		signed, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			t.Fatal(err)
		}
		const before, after = "EV-A04", "EV-A03"
		modified := strings.Replace(payload, before, after, 1)
		writePreviewTestFile(t, path, strings.Replace(string(signed), before, after, 1))
		assertCoverageDenied(t, "--coverage", manifest, coverageDigestFlag(modified), key)
		writePreviewTestFile(t, path, modified)
		signTrustFixture(t, path, "signer", private)
		requireCoverageAccepted(t, "--coverage", manifest, coverageDigestFlag(modified), key)
	})
	t.Run("signed claim for absent rule", func(t *testing.T) {
		invalid := strings.Replace(payload, `"a-rule"`, `"coverage-absent-rule"`, 1)
		writePreviewTestFile(t, path, invalid)
		signTrustFixture(t, path, "signer", private)
		assertCoverageDenied(t, "--coverage", manifest, coverageDigestFlag(invalid), key)
	})
}
