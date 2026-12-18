package trcli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	weightedPreviewFixtureSchema = "guardpacks.v2-preview.1"
	weightedPreviewUnknownSchema = "guardpacks.v2-preview.99"
	weightedPreviewFixture       = `{"rules":[{"rule_id":"inventory","rule_version":"1","category":"secret","pattern":"\\b[0-9]{5}\\b","weighted_digits":[{"weights":[3,1,7,9],"modulus":13,"remainder":10}]}]}`
	weightedPreviewSample        = "Ω 12340 12341"
)

func writeWeightedPreviewFixture(t *testing.T, schema, payload string) (string, string) {
	t.Helper()
	root := t.TempDir()
	fileHash := sha256.Sum256([]byte(payload))
	canonical := fmt.Sprintf(`{"schema_version":"%s","pack_id":"synthetic.rules","pack_version":"1","runtime_api":"guardrails.v1","files":[{"path":"detector.json","sha256":"%x"}]}`, schema, fileHash)
	path := filepath.Join(root, "manifest.json")
	writePreviewTestFile(t, filepath.Join(root, "detector.json"), payload)
	writePreviewTestFile(t, path, "  "+canonical+"\n")
	return path, fmt.Sprintf("%x", sha256.Sum256([]byte(canonical)))
}

func TestEvaluatePackWeightedPreview(t *testing.T) {
	orderedPayload := strings.TrimSuffix(weightedPreviewFixture, `]}`) +
		`,{"rule_id":"alternate","rule_version":"2","category":"secret","pattern":"\\b[0-9]{5}\\b","weighted_digits":[{"weights":[3,1,7,6],"modulus":13,"remainder":10}]}]}`
	for _, tc := range []struct {
		name, schema, payload, input string
		matches                      []packPreviewMatch
	}{
		{"checksum and byte offsets", weightedPreviewFixtureSchema, weightedPreviewFixture, weightedPreviewSample, []packPreviewMatch{
			{RuleID: "inventory", RuleVersion: "1", Start: 3, End: 8},
		}},
		{"rule and span order", weightedPreviewFixtureSchema, orderedPayload, weightedPreviewSample + " 12340", []packPreviewMatch{
			{RuleID: "alternate", RuleVersion: "2", Start: 9, End: 14},
			{RuleID: "inventory", RuleVersion: "1", Start: 3, End: 8},
			{RuleID: "inventory", RuleVersion: "1", Start: 15, End: 20},
		}},
		{"v1 detector shape", "guardpacks.v1", previewFixture, "TOKEN_42", []packPreviewMatch{
			{RuleID: "a-rule", RuleVersion: "1", Start: 0, End: 8},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, digest := writeWeightedPreviewFixture(t, tc.schema, tc.payload)
			out, stderr, err := executePackPreview(tc.input, "--manifest", path, "--expected-digest", digest)
			if err != nil || stderr != "" {
				t.Fatalf("preview failed: %v; stderr %q", err, stderr)
			}
			var got packPreviewReport
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatal(err)
			}
			want := packPreviewReport{Offline: true, PackID: "synthetic.rules", PackVersion: "1", Digest: digest, Matches: tc.matches}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("report = %#v, want %#v", got, want)
			}
		})
	}
}

func TestEvaluatePackWeightedPreviewRefusesDigestConflict(t *testing.T) {
	path, digest := writeWeightedPreviewFixture(t, weightedPreviewFixtureSchema, weightedPreviewFixture)
	wrongDigest := strings.Repeat("0", sha256.Size*2)
	assertWeightedPreviewRejected(t, "--manifest", path, "--expected-digest", wrongDigest)
	assertWeightedPreviewRejected(t, "--manifest", path, "--expected-digest", wrongDigest, "--expected-digest", digest)
}

func TestEvaluatePackWeightedPreviewRefusesIncompatiblePack(t *testing.T) {
	duplicateRule := strings.TrimPrefix(weightedPreviewFixture, `{"rules":[`)
	duplicateRule = strings.Replace(duplicateRule, `"rule_version":"1"`, `"rule_version":"2"`, 1)
	for _, tc := range []struct{ name, schema, payload string }{
		{"duplicate rule ID across versions", weightedPreviewFixtureSchema, strings.TrimSuffix(weightedPreviewFixture, `]}`) + "," + duplicateRule},
		{"unsupported schema", weightedPreviewUnknownSchema, weightedPreviewFixture},
		{"v1 cannot load rules", "guardpacks.v1", weightedPreviewFixture},
		{"preview cannot load detectors", weightedPreviewFixtureSchema, previewFixture},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, digest := writeWeightedPreviewFixture(t, tc.schema, tc.payload)
			assertWeightedPreviewRejected(t, "--manifest", path, "--expected-digest", digest)
		})
	}
}

func TestEvaluatePackWeightedPreviewRefusesMalformedRules(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"missing category", `"category":"secret",`, ""},
		{"unknown field", `"category":"secret"`, `"category":"secret","extra":true`},
		{"duplicate field", `"category":"secret"`, `"category":"secret","category":"secret"`},
		{"string modulus", `"modulus":13`, `"modulus":"13"`},
		{"no steps", `[{"weights":[3,1,7,9],"modulus":13,"remainder":10}]`, `[]`},
		{"all-zero weights", `[3,1,7,9]`, `[0,0,0,0]`},
		{"weight over limit", `[3,1,7,9]`, `[3,1,7,256]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := strings.Replace(weightedPreviewFixture, tc.from, tc.to, 1)
			path, digest := writeWeightedPreviewFixture(t, weightedPreviewFixtureSchema, payload)
			assertWeightedPreviewRejected(t, "--manifest", path, "--expected-digest", digest)
		})
	}
}

func assertWeightedPreviewRejected(t *testing.T, args ...string) {
	t.Helper()
	out, stderr, err := executePackPreview(weightedPreviewSample, args...)
	if err == nil || err.Error() != "pack preview: invalid input or evaluation failed" || out != "" {
		t.Fatalf("expected safe rejection, got out=%q stderr=%q err=%v", out, stderr, err)
	}
	for _, value := range []string{"Ω", "12340", "12341", "synthetic.rules", "inventory", "a-rule", "z-rule", weightedPreviewFixtureSchema, weightedPreviewUnknownSchema} {
		if strings.Contains(stderr, value) {
			t.Fatalf("diagnostic leaked %q", value)
		}
	}
}
