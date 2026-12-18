package trcli

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
)

const coverageDetectors = `{"detectors":[` +
	`{"rule_id":"token","rule_version":"1","category":"secret","pattern":"DEMO_TOKEN_[0-9]+"},` +
	`{"rule_id":"label","rule_version":"1","category":"secret","pattern":"DEMO_LABEL_[A-Z]+"}]}`

func TestEvaluatePackCoverageV1(t *testing.T) {
	const manifest = `{"schema_version":"guardpacks.v1","pack_id":"coverage.v1","pack_version":"1.2","runtime_api":"guardrails.v1",` +
		`"files":[{"path":"detector.json","sha256":"%x"}],` +
		`"coverage":[{"rule_id":"label","ev_ids":["EV-A06","EV-A01"],"evidence_test":"fixtures/private_label_test.go:41"},` +
		`{"rule_id":"token","ev_ids":["EV-A04"],"evidence_test":"fixtures/private_token_test.go:29"}],` +
		`"not_covered":[{"ev_id":"EV-A08","state":"not_covered","reason":"Does not check answer quality."},` +
		`{"ev_id":"EV-A05","state":"partial","reason":"Only checks literal labels."}]}`
	const report = `{"pack_id":"coverage.v1","pack_version":"1.2","digest":"%x","key_id":"coverage-signer","scenarios":[` +
		`{"ev_id":"EV-A01","state":"covered","reason":""},` +
		`{"ev_id":"EV-A02","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A03","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A04","state":"covered","reason":""},` +
		`{"ev_id":"EV-A05","state":"partial","reason":"Only checks literal labels."},` +
		`{"ev_id":"EV-A06","state":"covered","reason":""},` +
		`{"ev_id":"EV-A07","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A08","state":"not_covered","reason":"Does not check answer quality."}]}`
	checkCoverageReport(t, coverageDetectors, manifest, report, hex.EncodeToString)
}

func TestEvaluatePackCoverageWeighted(t *testing.T) {
	const detector = `{"rules":[{"rule_id":"digits","rule_version":"2","category":"secret","pattern":"\\b[0-9]{5}\\b",` +
		`"weighted_digits":[{"weights":[2,4,6,8],"modulus":13,"remainder":3}]}]}`
	const manifest = `{"schema_version":"guardpacks.v2-preview.1","pack_id":"coverage.weighted","pack_version":"2.1","runtime_api":"guardrails.v1",` +
		`"files":[{"path":"detector.json","sha256":"%x"}],` +
		`"coverage":[{"rule_id":"digits","ev_ids":["EV-A05","EV-A02"],"evidence_test":"fixtures/private_digits_test.go:53"}],` +
		`"not_covered":[{"ev_id":"EV-A07","state":"not_covered","reason":"Does not track behavior."},` +
		`{"ev_id":"EV-A03","state":"partial","reason":"Only checks numeric markers."}]}`
	const report = `{"pack_id":"coverage.weighted","pack_version":"2.1","digest":"%x","key_id":"coverage-signer","scenarios":[` +
		`{"ev_id":"EV-A01","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A02","state":"covered","reason":""},` +
		`{"ev_id":"EV-A03","state":"partial","reason":"Only checks numeric markers."},` +
		`{"ev_id":"EV-A04","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A05","state":"covered","reason":""},` +
		`{"ev_id":"EV-A06","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A07","state":"not_covered","reason":"Does not track behavior."},` +
		`{"ev_id":"EV-A08","state":"unknown","reason":""}]}`
	checkCoverageReport(t, detector, manifest, report, base64.StdEncoding.EncodeToString)
}

func TestEvaluatePackCoverageWithoutDeclarations(t *testing.T) {
	const manifest = `{"schema_version":"guardpacks.v1","pack_id":"coverage.unspecified","pack_version":"1","runtime_api":"guardrails.v1",` +
		`"files":[{"path":"detector.json","sha256":"%x"}]}`
	const report = `{"pack_id":"coverage.unspecified","pack_version":"1","digest":"%x","key_id":"coverage-signer","scenarios":[` +
		`{"ev_id":"EV-A01","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A02","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A03","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A04","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A05","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A06","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A07","state":"unknown","reason":""},` +
		`{"ev_id":"EV-A08","state":"unknown","reason":""}]}`
	checkCoverageReport(t, coverageDetectors, manifest, report, hex.EncodeToString)
}

func checkCoverageReport(t *testing.T, detector, manifestFormat, reportFormat string, encodeKey func([]byte) string) {
	t.Helper()
	const keyID = "coverage-signer"
	root := t.TempDir()
	path := filepath.Join(root, "manifest.json")
	canonical := fmt.Sprintf(manifestFormat, sha256.Sum256([]byte(detector)))
	digest := sha256.Sum256([]byte(canonical))
	writePreviewTestFile(t, filepath.Join(root, "detector.json"), detector)
	writePreviewTestFile(t, path, canonical)
	public, private := trustKey(t)
	signTrustFixture(t, path, keyID, private)

	cmd := RootCommand()
	in := new(unexpectedPackInput)
	var out, stderr bytes.Buffer
	cmd.SetIn(in)
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"evaluate", "pack", "--coverage", "--manifest", path,
		"--expected-digest", fmt.Sprintf("%x", digest), "--trusted-key", keyID + "=" + encodeKey(public)})
	if err := cmd.Execute(); err != nil || stderr.Len() != 0 || in.read {
		t.Fatalf("coverage command: err=%v stderr=%q read stdin=%t", err, stderr.String(), in.read)
	}
	assertCoverageJSON(t, out.Bytes(), fmt.Sprintf(reportFormat, digest))
}

func assertCoverageJSON(t *testing.T, output []byte, expected string) {
	t.Helper()
	var got, want map[string]any
	if err := jsonv2.Unmarshal(output, &got); err != nil {
		t.Fatalf("invalid coverage report: %v; stdout %q", err, output)
	}
	if err := jsonv2.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatalf("invalid expected coverage JSON: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("coverage report = %s, want %s", output, expected)
	}
}

func TestEvaluatePackSignedPreviewUnaffectedByCoverage(t *testing.T) {
	path, payload := writeCoverageClaim(t)
	public, private := trustKey(t)
	signTrustFixture(t, path, "signer", private)
	out, stderr, err := executePackPreview("TOKEN_9", "--manifest", path+".old", "--manifest", path,
		"--trusted-key", "signer="+hex.EncodeToString(public), coverageDigestFlag(payload))
	if err != nil || stderr != "" {
		t.Fatalf("default preview failed: %v, stderr=%q", err, stderr)
	}
	const expected = `{"at_finding_limit":false,"offline":true,"activated":false,"pack_id":"example.pack","pack_version":"1.0",` +
		`"digest":"%x","key_id":"signer","matches":[{"rule_id":"a-rule","rule_version":"1","start_byte":0,"end_byte":7}]}`
	assertCoverageJSON(t, []byte(out), fmt.Sprintf(expected, sha256.Sum256([]byte(payload))))
}
