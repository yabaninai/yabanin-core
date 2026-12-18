package trcli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeCompareFixture(t *testing.T, id, version, payload string) (string, string) {
	t.Helper()
	return writePreviewPack(t, "guardpacks.v1", id, version, payload)
}

func writePreviewPack(t *testing.T, schema, id, version, payload string) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "manifest.json")
	sum := sha256.Sum256([]byte(payload))
	manifest := fmt.Sprintf(`{"schema_version":%q,"pack_id":%q,"pack_version":%q,"runtime_api":"guardrails.v1","files":[{"path":"detector.json","sha256":"%x"}]}`, schema, id, version, sum)
	writePreviewTestFile(t, filepath.Join(filepath.Dir(path), "detector.json"), payload)
	writePreviewTestFile(t, path, manifest)
	digest := sha256.Sum256([]byte(manifest))
	return path, fmt.Sprintf("%x", digest)
}

func TestEvaluatePackComparison(t *testing.T) {
	current, currentDigest := writePreviewFixture(t)
	payload := `{"detectors":[{"rule_id":"a-rule","rule_version":"3","category":"secret","pattern":"TOKEN_[0-9]+"}]}`
	previous, previousDigest := writeCompareFixture(t, "example.pack", "0.9", payload)
	input := "é TOKEN_42 SECRET_ALPHA TOKEN_9"
	out, stderr, err := executePackPreview(input, "--manifest", current, "--previous-manifest", previous)
	if err != nil {
		t.Fatalf("comparison failed: %v; stderr %s", err, stderr)
	}
	var got packPreviewComparison
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	want := packPreviewComparison{
		packPreviewReport: packPreviewReport{Offline: true, PackID: "example.pack", PackVersion: "1.0", Digest: currentDigest, Matches: []packPreviewMatch{
			{RuleID: "a-rule", RuleVersion: "1", Start: 3, End: 11},
			{RuleID: "a-rule", RuleVersion: "1", Start: 25, End: 32},
			{RuleID: "z-rule", RuleVersion: "2", Start: 12, End: 24},
		}},
		Previous: packPreviewReport{Offline: true, PackID: "example.pack", PackVersion: "0.9", Digest: previousDigest, Matches: []packPreviewMatch{
			{RuleID: "a-rule", RuleVersion: "3", Start: 3, End: 11},
			{RuleID: "a-rule", RuleVersion: "3", Start: 25, End: 32},
		}},
		MatchesChanged: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("comparison = %#v, want %#v", got, want)
	}
	for _, sensitive := range []string{input, "TOKEN_42", "SECRET_ALPHA", "SECRET_[A-Z]+", current, previous} {
		if strings.Contains(out+stderr, sensitive) {
			t.Fatalf("comparison leaked %q", sensitive)
		}
	}
	again, _, err := executePackPreview(input, "--manifest", current, "--previous-manifest", previous)
	if err != nil || again != out {
		t.Fatal("comparison output is not deterministic")
	}
}

func TestEvaluatePackComparisonUnchanged(t *testing.T) {
	current, _ := writePreviewFixture(t)
	previous, _ := writeCompareFixture(t, "example.pack", "0.9", previewFixture)
	for _, input := range []string{"ordinary text", "é TOKEN_42 SECRET_ALPHA"} {
		out, _, err := executePackPreview(input, "--manifest", current, "--previous-manifest", previous)
		if err != nil {
			t.Fatal(err)
		}
		var got packPreviewComparison
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		if got.MatchesChanged || !reflect.DeepEqual(got.Matches, got.Previous.Matches) || got.Matches == nil || got.Previous.Matches == nil {
			t.Fatalf("unexpected comparison: %#v", got)
		}
	}
}

func TestEvaluatePackSingleOutputUnchanged(t *testing.T) {
	path, digest := writePreviewFixture(t)
	out, _, err := executePackPreview("ordinary text", "--manifest", path)
	want := fmt.Sprintf("{\"at_finding_limit\":false,\"offline\":true,\"activated\":false,\"pack_id\":\"example.pack\",\"pack_version\":\"1.0\",\"digest\":\"%s\",\"matches\":[]}\n", digest)
	if err != nil || out != want {
		t.Fatalf("single preview = %q, want %q; err %v", out, want, err)
	}
}

func TestEvaluatePackComparisonMatchIdentity(t *testing.T) {
	currentPayload := `{"detectors":[{"rule_id":"rule","rule_version":"1","category":"secret","pattern":"TOKEN_[0-9]+"}]}`
	current, _ := writeCompareFixture(t, "example.pack", "1", currentPayload)
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"rule ID", `{"detectors":[{"rule_id":"other","rule_version":"1","category":"secret","pattern":"TOKEN_[0-9]+"}]}`},
		{"rule version", `{"detectors":[{"rule_id":"rule","rule_version":"2","category":"secret","pattern":"TOKEN_[0-9]+"}]}`},
		{"byte span", `{"detectors":[{"rule_id":"rule","rule_version":"1","category":"secret","pattern":"TOKEN"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous, _ := writeCompareFixture(t, "example.pack", "0", tc.payload)
			out, _, err := executePackPreview("é TOKEN_42", "--manifest", current, "--previous-manifest", previous)
			if err != nil {
				t.Fatal(err)
			}
			var got packPreviewComparison
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatal(err)
			}
			if !got.MatchesChanged || len(got.Matches) != 1 || len(got.Previous.Matches) != 1 {
				t.Fatalf("unexpected comparison: %#v", got)
			}
		})
	}
}

func TestEvaluatePackComparisonRejectsInvalidPrevious(t *testing.T) {
	current, _ := writePreviewFixture(t)
	previous, _ := writePreviewFixture(t)
	assertPackPreviewRejected(t, "SECRET_INPUT", "--manifest", current, "--previous-manifest=")
	assertPackPreviewRejected(t, "SECRET_INPUT", "--manifest", current, "--previous-manifest", previous+"-missing")
	writePreviewTestFile(t, filepath.Join(filepath.Dir(previous), "detector.json"), "SECRET_TAMPERED")
	assertPackPreviewRejected(t, "SECRET_INPUT", "--manifest", current, "--previous-manifest", previous)
	other, _ := writeCompareFixture(t, "other.pack", "0.9", previewFixture)
	assertPackPreviewRejected(t, "SECRET_INPUT", "--manifest", current, "--previous-manifest", other)
	signedPath, _ := writePreviewFixture(t)
	data, err := os.ReadFile(filepath.Clean(signedPath))
	if err != nil {
		t.Fatal(err)
	}
	signed := strings.TrimSuffix(string(data), "}") + `,"signature":{"version":"guardpack-sig.v1","key_id":"key","algorithm":"ed25519","value":"AA=="}}`
	if !json.Valid([]byte(signed)) {
		t.Fatal("invalid signed fixture")
	}
	writePreviewTestFile(t, signedPath, signed)
	assertPackPreviewRejected(t, "SECRET_INPUT", "--manifest", current, "--previous-manifest", signedPath)
	valid, _ := writePreviewFixture(t)
	writePreviewTestFile(t, filepath.Join(filepath.Dir(current), "detector.json"), "SECRET_TAMPERED")
	assertPackPreviewRejected(t, "SECRET_INPUT", "--manifest", current, "--previous-manifest", valid)
}

type unexpectedPackInput struct{ read bool }

func (in *unexpectedPackInput) Read([]byte) (int, error) {
	in.read = true
	return 0, io.EOF
}

func TestEvaluatePackRejectsInvalidManifestBeforeReadingInput(t *testing.T) {
	valid, _ := writePreviewFixture(t)
	other, _ := writeCompareFixture(t, "other.pack", "1.0", previewFixture)
	for _, args := range [][]string{
		{"--manifest", valid + "-missing"},
		{"--manifest", valid, "--previous-manifest", valid + "-missing"},
		{"--manifest", valid, "--previous-manifest", other},
	} {
		cmd := evaluatePackCmd()
		in := new(unexpectedPackInput)
		cmd.SetIn(in)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil || in.read {
			t.Fatalf("read input before rejecting manifests: %v", err)
		}
	}
}

func TestEvaluatePackComparisonAtLimit(t *testing.T) {
	hits, _ := writePreviewFixture(t)
	misses, _ := writeCompareFixture(t, "example.pack", "0.9", strings.ReplaceAll(previewFixture, "TOKEN_", "OTHER_"))
	for _, pair := range [][2]string{{hits, misses}, {misses, hits}, {hits, hits}} {
		out, _, err := executePackPreview(strings.Repeat("TOKEN_1 ", 10001), "--manifest", pair[0], "--previous-manifest", pair[1])
		if err != nil {
			t.Fatal(err)
		}
		var result packPreviewComparison
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		if !result.ComparisonAtLimit || result.MatchesChanged != (pair[0] != pair[1]) {
			t.Fatal("expected capped comparison with the reported match differences")
		}
	}
}
