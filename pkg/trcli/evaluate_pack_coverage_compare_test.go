package trcli

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const coverageCompareID = "publisher.pack"

const coverageCompareCurrentClaims = `,"coverage":[{"rule_id":"a-rule","ev_ids":["EV-A02","EV-A01"],"evidence_test":"CurrentEvidenceCanary"}],` +
	`"not_covered":[{"ev_id":"EV-A08","state":"not_covered","reason":"Does not assess answer quality."},` +
	`{"ev_id":"EV-A05","state":"partial","reason":"Only literal labels are declared."}]`

const coverageComparePreviousClaims = `,"coverage":[{"rule_id":"a-rule","ev_ids":["EV-A07","EV-A01"],"evidence_test":"PreviousEvidenceCanary"}],` +
	`"not_covered":[{"ev_id":"EV-A08","state":"not_covered","reason":"Does not assess answer quality."},` +
	`{"ev_id":"EV-A05","state":"partial","reason":"Only uppercase labels are declared."}]`

const coverageCompareReportFormat = `{"pack_id":"publisher.pack","pack_version":%q,"digest":%q,"key_id":%q,"scenarios":%s}`

const coverageCompareCurrentRows = `[` +
	`{"ev_id":"EV-A01","state":"covered","reason":""},` +
	`{"ev_id":"EV-A02","state":"covered","reason":""},` +
	`{"ev_id":"EV-A03","state":"unknown","reason":""},` +
	`{"ev_id":"EV-A04","state":"unknown","reason":""},` +
	`{"ev_id":"EV-A05","state":"partial","reason":"Only literal labels are declared."},` +
	`{"ev_id":"EV-A06","state":"unknown","reason":""},` +
	`{"ev_id":"EV-A07","state":"unknown","reason":""},` +
	`{"ev_id":"EV-A08","state":"not_covered","reason":"Does not assess answer quality."}]`

const coverageComparePreviousRows = `[` +
	`{"ev_id":"EV-A01","state":"covered","reason":""},` +
	`{"ev_id":"EV-A02","state":"unknown","reason":""},` +
	`{"ev_id":"EV-A03","state":"unknown","reason":""},` +
	`{"ev_id":"EV-A04","state":"unknown","reason":""},` +
	`{"ev_id":"EV-A05","state":"partial","reason":"Only uppercase labels are declared."},` +
	`{"ev_id":"EV-A06","state":"unknown","reason":""},` +
	`{"ev_id":"EV-A07","state":"covered","reason":""},` +
	`{"ev_id":"EV-A08","state":"not_covered","reason":"Does not assess answer quality."}]`

type coverageCompareTestPack struct{ path, digest string }

func writeCoverageCompareTestPack(t *testing.T, id, version, claims string) coverageCompareTestPack {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "manifest.json")
	payload := fmt.Sprintf(`{"schema_version":"guardpacks.v1","pack_id":%q,"pack_version":%q,"runtime_api":"guardrails.v1",`+
		`"files":[{"path":"detector.json","sha256":"%x"}]%s}`, id, version, sha256.Sum256([]byte(previewFixture)), claims)
	writePreviewTestFile(t, filepath.Join(root, "detector.json"), previewFixture)
	writePreviewTestFile(t, path, payload)
	return coverageCompareTestPack{path: path, digest: fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))}
}

func coverageCompareTestArgs(current, previous coverageCompareTestPack, key string) []string {
	return []string{"--compare-coverage", "--manifest=" + current.path, "--expected-digest=" + current.digest,
		"--previous-manifest=" + previous.path, "--expected-previous-digest=" + previous.digest, "--trusted-key=" + key}
}

func executeCoverageCompareTest(t *testing.T, args ...string) []byte {
	t.Helper()
	cmd := RootCommand()
	in := new(unexpectedPackInput)
	var out, stderr bytes.Buffer
	cmd.SetIn(in)
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"evaluate", "pack"}, args...))
	if err := cmd.Execute(); err != nil || stderr.Len() != 0 || in.read {
		t.Fatalf("coverage comparison: err=%v stderr=%q read stdin=%t", err, stderr.String(), in.read)
	}
	return out.Bytes()
}

func TestEvaluatePackCoverageCompareReports(t *testing.T) {
	for _, tc := range []struct {
		name, previousClaims, previousRows, changes string
		rotate                                      bool
	}{
		{"same publisher with declaration changes", coverageComparePreviousClaims, coverageComparePreviousRows, `["EV-A02","EV-A05","EV-A07"]`, false},
		{"new version with unchanged declarations", coverageCompareCurrentClaims, coverageCompareCurrentRows, `[]`, false},
		{"rotated key with unchanged declarations", coverageCompareCurrentClaims, coverageCompareCurrentRows, `[]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const keyID = "publisher"
			public, private := trustKey(t)
			current := writeCoverageCompareTestPack(t, coverageCompareID, "2", coverageCompareCurrentClaims)
			previous := writeCoverageCompareTestPack(t, coverageCompareID, "1", tc.previousClaims)
			signTrustFixture(t, current.path, keyID, private)
			args := coverageCompareTestArgs(current, previous, keyID+"="+hex.EncodeToString(public))
			previousID := keyID
			if tc.rotate {
				previousID = "earlier-publisher"
				previousPublic, previousPrivate := trustKey(t)
				signTrustFixture(t, previous.path, previousID, previousPrivate)
				assertCoverageDenied(t, args...)
				args = append(args, "--previous-trusted-key="+previousID+"="+hex.EncodeToString(previousPublic))
			} else {
				signTrustFixture(t, previous.path, previousID, private)
			}
			wantCurrent := fmt.Sprintf(coverageCompareReportFormat, "2", current.digest, keyID, coverageCompareCurrentRows)
			wantPrevious := fmt.Sprintf(coverageCompareReportFormat, "1", previous.digest, previousID, tc.previousRows)
			want := fmt.Sprintf(`{"current":%s,"previous":%s,"changed_scenarios":%s}`, wantCurrent, wantPrevious, tc.changes)
			assertCoverageJSON(t, executeCoverageCompareTest(t, args...), want)
		})
	}
}

func TestEvaluatePackCoverageCompareRejectOptions(t *testing.T) {
	public, private := trustKey(t)
	current, currentDigest := writeCompareFixture(t, coverageCompareID, "2", previewFixture)
	previous, previousDigest := writeCompareFixture(t, coverageCompareID, "1", previewFixture)
	signTrustFixture(t, current, "publisher", private)
	signTrustFixture(t, previous, "publisher", private)
	key := "publisher=" + hex.EncodeToString(public)
	base := coverageCompareTestArgs(coverageCompareTestPack{current, currentDigest}, coverageCompareTestPack{previous, previousDigest}, key)
	args := append(slices.Clone(base), "--previous-trusted-key="+key)
	executeCoverageCompareTest(t, args...)
	for i, arg := range args {
		option, _, _ := strings.Cut(arg, "=")
		t.Run("duplicate "+option, func(t *testing.T) {
			assertCoverageDenied(t, append(slices.Clone(args), arg)...)
		})
		if option == "--compare-coverage" || option == "--previous-trusted-key" {
			continue
		}
		t.Run("missing "+option, func(t *testing.T) {
			assertCoverageDenied(t, slices.Delete(slices.Clone(args), i, i+1)...)
		})
	}
	for _, flag := range []string{
		"--compare-coverage=true", "--coverage", "--preview-stdin", "--import-dir=unused",
		"--base-url=https://unused.invalid", "extra-argument-canary",
	} {
		t.Run(flag, func(t *testing.T) {
			assertCoverageDenied(t, append(slices.Clone(base), flag)...)
		})
	}
	for _, flag := range []string{"--compare-coverage=", "--compare-coverage=false"} {
		t.Run(flag, func(t *testing.T) {
			assertCoverageDenied(t, append([]string{flag}, base[1:]...)...)
		})
	}
}

func TestEvaluatePackCoverageCompareRejectPinsAndKeys(t *testing.T) {
	public, private := trustKey(t)
	otherPublic, _ := trustKey(t)
	current := writeCoverageCompareTestPack(t, coverageCompareID, "2", coverageCompareCurrentClaims)
	previous := writeCoverageCompareTestPack(t, coverageCompareID, "1", coverageComparePreviousClaims)
	key := "publisher=" + hex.EncodeToString(public)
	wrongKey := "publisher=" + hex.EncodeToString(otherPublic)
	args := coverageCompareTestArgs(current, previous, key)
	signTrustFixture(t, current.path, "publisher", private)
	t.Run("unsigned previous", func(t *testing.T) { assertCoverageDenied(t, args...) })
	signTrustFixture(t, previous.path, "publisher", private)
	executeCoverageCompareTest(t, args...)

	unsignedCurrent := writeCoverageCompareTestPack(t, coverageCompareID, "2", coverageCompareCurrentClaims)
	wrongDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(previewFixture)))
	wrongCurrentPin := coverageCompareTestPack{path: current.path, digest: wrongDigest}
	wrongPreviousPin := coverageCompareTestPack{path: previous.path, digest: wrongDigest}
	for name, options := range map[string][]string{
		"unsigned current":   coverageCompareTestArgs(unsignedCurrent, previous, key),
		"wrong current pin":  coverageCompareTestArgs(wrongCurrentPin, previous, key),
		"wrong previous pin": coverageCompareTestArgs(current, wrongPreviousPin, key),
		"wrong current key":  append(coverageCompareTestArgs(current, previous, wrongKey), "--previous-trusted-key="+key),
		"wrong previous key": append(slices.Clone(args), "--previous-trusted-key="+wrongKey),
		"empty previous key": append(slices.Clone(args), "--previous-trusted-key="),
	} {
		t.Run(name, func(t *testing.T) { assertCoverageDenied(t, options...) })
	}
}

func TestEvaluatePackCoverageCompareRejectTampering(t *testing.T) {
	for _, tc := range []struct{ name, side, kind string }{
		{"current signature", "current", "signature"},
		{"previous signature", "previous", "signature"},
		{"current detector", "current", "detector"},
		{"previous detector", "previous", "detector"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			public, private := trustKey(t)
			current := writeCoverageCompareTestPack(t, coverageCompareID, "2", coverageCompareCurrentClaims)
			previous := writeCoverageCompareTestPack(t, coverageCompareID, "1", coverageComparePreviousClaims)
			signTrustFixture(t, current.path, "publisher", private)
			signTrustFixture(t, previous.path, "publisher", private)
			args := coverageCompareTestArgs(current, previous, "publisher="+hex.EncodeToString(public))
			executeCoverageCompareTest(t, args...)
			path := current.path
			if tc.side == "previous" {
				path = previous.path
			}
			if tc.kind == "detector" {
				writePreviewTestFile(t, filepath.Join(filepath.Dir(path), "detector.json"), previewFixture+" ")
			} else {
				data, err := os.ReadFile(filepath.Clean(path))
				if err != nil {
					t.Fatal(err)
				}
				var envelope struct {
					Signature struct {
						Value string `json:"value"`
					} `json:"signature"`
				}
				if err := json.Unmarshal(data, &envelope); err != nil {
					t.Fatal(err)
				}
				signature, err := base64.StdEncoding.DecodeString(envelope.Signature.Value)
				if err != nil || len(signature) == 0 {
					t.Fatal("invalid signature fixture")
				}
				signature[0] ^= 1
				writePreviewTestFile(t, path, strings.Replace(string(data), envelope.Signature.Value, base64.StdEncoding.EncodeToString(signature), 1))
			}
			assertCoverageDenied(t, args...)
		})
	}
}

func TestEvaluatePackCoverageCompareRejectIdentity(t *testing.T) {
	public, private := trustKey(t)
	current := writeCoverageCompareTestPack(t, coverageCompareID, "2", coverageCompareCurrentClaims)
	signTrustFixture(t, current.path, "publisher", private)
	key := "publisher=" + hex.EncodeToString(public)
	previous := writeCoverageCompareTestPack(t, coverageCompareID, "1", coverageComparePreviousClaims)
	signTrustFixture(t, previous.path, "publisher", private)
	executeCoverageCompareTest(t, coverageCompareTestArgs(current, previous, key)...)
	for _, tc := range []struct{ name, id, version, claims string }{
		{"same version with different digest", coverageCompareID, "2", coverageComparePreviousClaims},
		{"same digest at a different path", coverageCompareID, "2", coverageCompareCurrentClaims},
		{"different pack ID", "other.pack", "1", coverageComparePreviousClaims},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := writeCoverageCompareTestPack(t, tc.id, tc.version, tc.claims)
			signTrustFixture(t, candidate.path, "publisher", private)
			assertCoverageDenied(t, coverageCompareTestArgs(current, candidate, key)...)
		})
	}
}

func TestEvaluatePackPreviousTrustedKeyRequiresCoverageCompare(t *testing.T) {
	public, private := trustKey(t)
	current, payload := writeCoverageClaim(t)
	previous, digest := writeCompareFixture(t, "example.pack", "0.9", previewFixture)
	signTrustFixture(t, current, "publisher", private)
	signTrustFixture(t, previous, "publisher", private)
	key := "publisher=" + hex.EncodeToString(public)
	base := []string{"--manifest=" + current, coverageDigestFlag(payload), "--trusted-key=" + key}
	for name, args := range map[string][]string{
		"single preview":   base,
		"match comparison": append(slices.Clone(base), "--previous-manifest="+previous, "--expected-previous-digest="+digest),
		"single coverage":  append(slices.Clone(base), "--coverage"),
	} {
		t.Run(name, func(t *testing.T) {
			if _, stderr, err := executePackPreview("TOKEN_9", args...); err != nil || stderr != "" {
				t.Fatalf("old mode failed without previous key: err=%v stderr=%q", err, stderr)
			}
			assertCoverageDenied(t, append(slices.Clone(args), "--previous-trusted-key="+key)...)
		})
	}
}

func TestEvaluatePackSampleUsesLastPreviousManifest(t *testing.T) {
	current, _ := writePreviewFixture(t)
	previous, digest := writeCompareFixture(t, "example.pack", "0.9", previewFixture)
	out, stderr, err := executePackPreview("TOKEN_9", "--manifest", current,
		"--previous-manifest", previous+"-missing", "--previous-manifest", previous)
	if err != nil || stderr != "" {
		t.Fatalf("sample comparison: err=%v stderr=%q", err, stderr)
	}
	var report trustPreviewComparison
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if report.Previous.Digest != digest || len(report.Previous.Matches) != 1 {
		t.Fatalf("unexpected previous report: %#v", report.Previous)
	}
}
