package trcli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const previewFixture = `{"detectors":[{"rule_id":"z-rule","rule_version":"2","category":"secret","pattern":"SECRET_[A-Z]+"},{"rule_id":"a-rule","rule_version":"1","category":"secret","pattern":"TOKEN_[0-9]+"}]}`

func writePreviewFixture(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	detectorHash := sha256.Sum256([]byte(previewFixture))
	manifest := fmt.Sprintf(`{"schema_version":"guardpacks.v1","pack_id":"example.pack","pack_version":"1.0","runtime_api":"guardrails.v1","files":[{"path":"detector.json","sha256":"%s"}]}`, hex.EncodeToString(detectorHash[:]))
	path := filepath.Join(root, "manifest.json")
	writePreviewTestFile(t, filepath.Join(root, "detector.json"), previewFixture)
	writePreviewTestFile(t, path, manifest)
	digest := sha256.Sum256([]byte(manifest))
	return path, hex.EncodeToString(digest[:])
}

func writePreviewTestFile(t *testing.T, path, contents string) {
	t.Helper()
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := root.WriteFile(filepath.Base(path), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func executePackPreview(input string, args ...string) (string, string, error) {
	cmd := RootCommand()
	var out, stderr bytes.Buffer
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&out)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"evaluate", "pack"}, args...))
	err := cmd.Execute()
	return out.String(), stderr.String(), err
}

func TestEvaluatePackPreview(t *testing.T) {
	path, digest := writePreviewFixture(t)
	input := "é TOKEN_42 SECRET_ALPHA TOKEN_9"
	out, stderr, err := executePackPreview(input, "--manifest", path)
	if err != nil {
		t.Fatalf("preview failed: %v; stderr %s", err, stderr)
	}
	var got packPreviewReport
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	want := packPreviewReport{Offline: true, PackID: "example.pack", PackVersion: "1.0", Digest: digest, Matches: []packPreviewMatch{
		{RuleID: "a-rule", RuleVersion: "1", Start: 3, End: 11},
		{RuleID: "a-rule", RuleVersion: "1", Start: 25, End: 32},
		{RuleID: "z-rule", RuleVersion: "2", Start: 12, End: 24},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("report = %#v, want %#v", got, want)
	}
	for _, sensitive := range []string{input, "TOKEN_42", "SECRET_ALPHA", "SECRET_[A-Z]+"} {
		if strings.Contains(out+stderr, sensitive) {
			t.Fatalf("preview leaked %q", sensitive)
		}
	}
	again, _, err := executePackPreview(input, "--manifest", path)
	if err != nil || again != out {
		t.Fatal("preview output is not deterministic")
	}
}

func TestEvaluatePackNoMatch(t *testing.T) {
	path, _ := writePreviewFixture(t)
	out, _, err := executePackPreview("ordinary text", "--manifest", path)
	if err != nil {
		t.Fatal(err)
	}
	var got packPreviewReport
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.Matches == nil || len(got.Matches) != 0 || !got.Offline || got.Activated {
		t.Fatalf("unexpected no-match report: %#v", got)
	}
}

func TestEvaluatePackAcceptsTextAtLimit(t *testing.T) {
	path, _ := writePreviewFixture(t)
	out, _, err := executePackPreview(strings.Repeat("x", packPreviewMaxText), "--manifest", path)
	if err != nil || !strings.Contains(out, `"matches":[]`) {
		t.Fatalf("input at limit rejected: %v", err)
	}
}

func TestEvaluatePackDistinguishesRuleVersions(t *testing.T) {
	path, _ := writePreviewFixture(t)
	payload := `{"detectors":[{"rule_id":"rule","rule_version":"1","category":"secret","pattern":"ONE"},{"rule_id":"rule","rule_version":"2","category":"secret","pattern":"TWO"}]}`
	sum := sha256.Sum256([]byte(payload))
	manifest := fmt.Sprintf(`{"schema_version":"guardpacks.v1","pack_id":"example.pack","pack_version":"1.0","runtime_api":"guardrails.v1","files":[{"path":"detector.json","sha256":"%x"}]}`, sum)
	writePreviewTestFile(t, filepath.Join(filepath.Dir(path), "detector.json"), payload)
	writePreviewTestFile(t, path, manifest)
	out, _, err := executePackPreview("TWO ONE", "--manifest", path)
	if err != nil {
		t.Fatal(err)
	}
	var got packPreviewReport
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	want := []packPreviewMatch{{RuleID: "rule", RuleVersion: "1", Start: 4, End: 7}, {RuleID: "rule", RuleVersion: "2", Start: 0, End: 3}}
	if !reflect.DeepEqual(got.Matches, want) {
		t.Fatalf("matches = %#v, want %#v", got.Matches, want)
	}
}

func assertPackPreviewRejected(t *testing.T, input string, args ...string) {
	t.Helper()
	out, stderr, err := executePackPreview(input, args...)
	if err == nil || err.Error() != "pack preview: invalid input or evaluation failed" || out != "" {
		t.Fatalf("expected safe rejection, got out=%q stderr=%q err=%v", out, stderr, err)
	}
	if strings.Contains(stderr, input) && input != "" {
		t.Fatal("stderr contains input")
	}
}

func TestEvaluatePackRejectsTamperingAndUnverifiableSignature(t *testing.T) {
	path, _ := writePreviewFixture(t)
	writePreviewTestFile(t, filepath.Join(filepath.Dir(path), "detector.json"), "SECRET_TAMPERED")
	assertPackPreviewRejected(t, "SECRET_INPUT", "--manifest", path)

	path, _ = writePreviewFixture(t)
	manifest, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	signed := strings.TrimSuffix(strings.TrimSpace(string(manifest)), "}") + `,"signature":{"version":"guardpack-sig.v1","key_id":"key","algorithm":"ed25519","value":"AA=="}}`
	writePreviewTestFile(t, path, signed)
	assertPackPreviewRejected(t, "SECRET_INPUT", "--manifest", path)
}

func TestEvaluatePackRejectsInvalidInput(t *testing.T) {
	path, _ := writePreviewFixture(t)
	assertPackPreviewRejected(t, "SECRET_INPUT", "--manifest", path+"-missing")
	assertPackPreviewRejected(t, "SECRET_INPUT")
	assertPackPreviewRejected(t, "SECRET_INPUT", "--manifest", path, "extra")
	assertPackPreviewRejected(t, strings.Repeat("x", packPreviewMaxText+1), "--manifest", path)
	assertPackPreviewRejected(t, string([]byte{0xff}), "--manifest", path)
	assertPackPreviewRejected(t, "a\x00b", "--manifest", path)
	writePreviewTestFile(t, path, "SECRET_INVALID_MANIFEST")
	assertPackPreviewRejected(t, "SECRET_INPUT", "--manifest", path)
}

func TestEvaluatePackMetadataAndLimits(t *testing.T) {
	path, _ := writePreviewFixture(t)
	assertPackPreviewRejected(t, "sensitive text", "--unknown-flag")
	original, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"private/path", strings.Repeat("a", 129)} {
		writePreviewTestFile(t, path, strings.Replace(string(original), "example.pack", id, 1))
		assertPackPreviewRejected(t, "sensitive text", "--manifest", path)
	}
	writePreviewTestFile(t, path, strings.Replace(string(original), "example.pack", strings.Repeat("a", 128), 1))
	for _, count := range []int{9999, 10000, 10001} {
		out, _, err := executePackPreview(strings.Repeat("TOKEN_4 ", count), "--manifest", path)
		if err != nil {
			t.Fatal(err)
		}
		var report packPreviewReport
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatal(err)
		}
		if report.AtLimit != (count >= 10000) || len(report.Matches) != min(count, 10000) {
			t.Fatalf("input %d: got %d findings, at limit %t", count, len(report.Matches), report.AtLimit)
		}
	}
	writePreviewTestFile(t, path, string(original)+strings.Repeat(" ", 1<<20))
	assertPackPreviewRejected(t, "sensitive text", "--manifest", path)
}

func TestEvaluatePackRefusesOutsideManifest(t *testing.T) {
	path, _ := writePreviewFixture(t)
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "manifest.json")
	writePreviewTestFile(t, outside, string(data))
	link := filepath.Join(filepath.Dir(path), "linked.json")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	assertPackPreviewRejected(t, "TOKEN_4", "--manifest", link)
}

func TestEvaluatePackAcceptsLocalManifestLink(t *testing.T) {
	path, _ := writePreviewFixture(t)
	link := filepath.Join(filepath.Dir(path), "local.json")
	if err := os.Symlink(filepath.Base(path), link); err != nil {
		t.Fatal(err)
	}
	out, _, err := executePackPreview("TOKEN_4", "--manifest", link)
	if err != nil {
		t.Fatal(err)
	}
	var report packPreviewReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Matches) != 1 || report.Matches[0].RuleID != "a-rule" {
		t.Fatal("local manifest did not load its detector")
	}
}
