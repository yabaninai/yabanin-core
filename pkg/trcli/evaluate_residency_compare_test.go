package trcli

import (
	"bytes"
	"crypto/sha256"
	json "encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestEvaluateResidencyCompareDecisions(t *testing.T) {
	const jurisdictionReason = "model upstream region not in PDPA/MAS allowed jurisdictions"
	const familyReason = "model family not whitelisted for SG pack"
	const newReason = "model region is outside the approved jurisdictions"
	shipped := residencyPreviewFixturePath(t)
	data := string(readPinnedResidencyFixture(t, shipped, residencyPreviewSGPack, residencyPreviewSGDigest))
	v2 := strings.Replace(data, `"pack_version": "1"`, `"pack_version": "2"`, 1)
	swapped := strings.Replace(v2, `"SG", "EU"`, `"SG", "US"`, 1)
	familyDenial := strings.NewReplacer(`"openai", `, "", familyReason, jurisdictionReason).Replace(swapped)
	allow := residencyCompareDecision{allowed: true}
	denyEU := residencyCompareDecision{false, jurisdictionReason, "jurisdiction:EU"}
	denyUS := residencyCompareDecision{false, jurisdictionReason, "jurisdiction:US"}
	denyFamily := residencyCompareDecision{false, familyReason, "family:OpenAI"}
	for _, tc := range []struct {
		name, pack, version, modelRegion, family string
		current, previous                        residencyCompareDecision
		changed                                  bool
	}{
		{"allow-to-deny", swapped, "2", "EU", "openai", denyEU, allow, true},
		{"new-version-same-denial", v2, "2", "EU", "OpenAI", denyFamily, denyFamily, false},
		{"identical-digest", data, "1", "EU", "openai", allow, allow, false},
		{"reason-only", strings.Replace(v2, jurisdictionReason, newReason, 1), "2", "US", "openai",
			residencyCompareDecision{false, newReason, "jurisdiction:US"}, denyUS, true},
		{"violation-only", familyDenial, "2", "US", "openai",
			residencyCompareDecision{false, jurisdictionReason, "family:openai"}, denyUS, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, digest := writeResidencyComparePack(t, tc.pack)
			args := residencyPreviewTestArgs(dir, residencyPreviewSGPack, digest, "SG", tc.modelRegion, tc.family)
			args = append(args, residencyCompareFlags(shipped, residencyPreviewSGDigest)...)
			want := residencyCompareResult(tc.version, digest, tc.current)
			want["previous"] = residencyCompareResult("1", residencyPreviewSGDigest, tc.previous)
			want["decision_changed"] = tc.changed
			assertResidencyCompareResult(t, want, args)
		})
	}
}

func TestEvaluateResidencyCompareRejected(t *testing.T) {
	shipped := residencyPreviewFixturePath(t)
	data := string(readPinnedResidencyFixture(t, shipped, residencyPreviewSGPack, residencyPreviewSGDigest))
	v2 := strings.Replace(data, `"pack_version": "1"`, `"pack_version": "2"`, 1)
	v2Dir, _ := writeResidencyComparePack(t, v2)
	modified, modifiedPin := writeResidencyComparePack(t, data+" ")
	broken, brokenPin := writeResidencyComparePack(t, v2+"{")
	wrongID, wrongIDPin := writeResidencyComparePack(t, strings.Replace(v2, residencyPreviewSGPack, residencyPreviewINPack, 1))
	wrongRegion, wrongRegionPin := writeResidencyComparePack(t, strings.ReplaceAll(v2, `"SG"`, `"IN"`))
	args := residencyPreviewTestArgs(shipped, residencyPreviewSGPack, residencyPreviewSGDigest, "SG", "EU", "openai")
	pair := residencyCompareFlags(shipped, residencyPreviewSGDigest)
	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{"missing-previous-dir", pair[2:]},
		{"missing-previous-digest", pair[:2]},
		{"duplicate-previous-dir", slices.Concat(pair, []string{"--previous-dir=" + shipped})},
		{"duplicate-previous-digest", slices.Concat(pair, pair[2:])},
		{"duplicate-current-dir", slices.Concat(pair, args[:2])},
		{"positional", slices.Concat(pair, []string{"--", "UNEXPECTED_INPUT"})},
		{"empty-previous-dir", residencyCompareFlags("", residencyPreviewSGDigest)},
		{"relative-previous-dir", residencyCompareFlags(residencyPreviewFixtureDir, residencyPreviewSGDigest)},
		{"nonexistent-previous-dir", residencyCompareFlags(filepath.Join(t.TempDir(), "absent"), residencyPreviewSGDigest)},
		{"file-as-previous-dir", residencyCompareFlags(filepath.Join(shipped, residencyPreviewSGPack+".json"), residencyPreviewSGDigest)},
		{"malformed-previous-digest", residencyCompareFlags(shipped, strings.ToUpper(residencyPreviewSGDigest))},
		{"stale-previous-digest", residencyCompareFlags(v2Dir, residencyPreviewSGDigest)},
		{"same-version-different-digest", residencyCompareFlags(modified, modifiedPin)},
		{"malformed-previous-pack", residencyCompareFlags(broken, brokenPin)},
		{"wrong-previous-id", residencyCompareFlags(wrongID, wrongIDPin)},
		{"wrong-previous-region", residencyCompareFlags(wrongRegion, wrongRegionPin)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertResidencyPreviewRejected(t, slices.Concat(args, tc.extra)...)
		})
	}
	t.Run("unknown-region", func(t *testing.T) {
		unknown := residencyPreviewTestArgs(shipped, residencyPreviewSGPack, residencyPreviewSGDigest, "ZZ", "EU", "openai")
		assertResidencyPreviewRejected(t, append(unknown, pair...)...)
	})
	t.Run("stale-current-digest", func(t *testing.T) {
		stale := residencyPreviewTestArgs(v2Dir, residencyPreviewSGPack, residencyPreviewSGDigest, "SG", "EU", "openai")
		assertResidencyPreviewRejected(t, append(stale, pair...)...)
	})
}

func residencyCompareFlags(dir, digest string) []string {
	return []string{"--previous-dir", dir, "--expected-previous-digest", digest}
}

type residencyCompareDecision struct {
	allowed           bool
	reason, violation string
}

func residencyCompareResult(version, digest string, decision residencyCompareDecision) map[string]any {
	violations := []any{}
	if decision.violation != "" {
		violations = []any{decision.violation}
	}
	return map[string]any{
		"pack_id": residencyPreviewSGPack, "pack_version": version, "digest": digest, "region": "SG",
		"allowed": decision.allowed, "reason": decision.reason, "violations": violations,
		"offline": true, "activated": false,
	}
}

func assertResidencyCompareResult(t *testing.T, want map[string]any, args []string) {
	t.Helper()
	var out, stderr bytes.Buffer
	if err := executeResidencyPreviewTest(&out, &stderr, args...); err != nil || stderr.Len() != 0 {
		t.Fatalf("comparison returned err=%v stderr=%q", err, stderr.String())
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode comparison: %v; stdout=%q", err, out.String())
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("comparison = %#v, want %#v", got, want)
	}
}

func writeResidencyComparePack(t *testing.T, data string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	contents := []byte(data)
	writeErr := root.WriteFile(residencyPreviewSGPack+".json", contents, 0o600)
	if closeErr := root.Close(); writeErr != nil || closeErr != nil {
		t.Fatalf("write pack: %v; close root: %v", writeErr, closeErr)
	}
	return dir, fmt.Sprintf("%x", sha256.Sum256(contents))
}
