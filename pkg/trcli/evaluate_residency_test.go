package trcli

import (
	"bytes"
	"crypto/sha256"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	residencyPreviewFixtureDir = "../../packs/residency"
	residencyPreviewSGPack     = "sg_pdpa_mas"
	residencyPreviewSGDigest   = "cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b"
	residencyPreviewINPack     = "in_dpdp_rbi"
	residencyPreviewINDigest   = "ce7baa2d358fae96f9f4da3aca0c991382d50fbdafe152697a0daf21e71b3076"
)

func residencyPreviewFixturePath(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(residencyPreviewFixtureDir)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func readPinnedResidencyFixture(t *testing.T, dir, id, digest string) []byte {
	t.Helper()
	path := filepath.Join(dir, id+".json")
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != digest {
		t.Fatalf("raw SHA-256 of %s = %s, want %s", id, got, digest)
	}
	return data
}

func residencyPreviewTestArgs(dir, id, digest, region, modelRegion, family string) []string {
	return []string{"--dir", dir, "--pack-id", id, "--expected-digest", digest,
		"--region", region, "--model-region", modelRegion, "--family", family}
}

func executeResidencyPreviewTest(out, stderr io.Writer, args ...string) error {
	cmd := RootCommand()
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(out)
	cmd.SetErr(stderr)
	cmd.SetArgs(append([]string{"evaluate", "residency"}, args...))
	return cmd.Execute()
}

type residencyDecisionCase struct {
	name, id, digest, region, modelRegion, family string
	allowed                                       bool
	reason, violation                             string
}

func assertResidencyDecision(t *testing.T, dir, version string, tc residencyDecisionCase) {
	t.Helper()
	var out, stderr bytes.Buffer
	args := residencyPreviewTestArgs(dir, tc.id, tc.digest, tc.region, tc.modelRegion, tc.family)
	if err := executeResidencyPreviewTest(&out, &stderr, args...); err != nil || stderr.Len() != 0 {
		t.Fatalf("preview returned err=%v stderr=%q", err, stderr.String())
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode preview: %v; stdout=%q", err, out.String())
	}
	violations := []any{}
	if tc.violation != "" {
		violations = []any{tc.violation}
	}
	want := map[string]any{
		"pack_id": tc.id, "pack_version": version, "digest": tc.digest, "region": tc.region,
		"allowed": tc.allowed, "reason": tc.reason, "violations": violations,
		"offline": true, "activated": false,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("report = %#v, want %#v", got, want)
	}
}

func TestEvaluateResidencyDecisions(t *testing.T) {
	dir := residencyPreviewFixturePath(t)
	readPinnedResidencyFixture(t, dir, residencyPreviewSGPack, residencyPreviewSGDigest)
	readPinnedResidencyFixture(t, dir, residencyPreviewINPack, residencyPreviewINDigest)

	const familyReason = "model family not whitelisted for SG pack"
	longFamily := "0._-" + strings.Repeat("a", 124)
	for _, tc := range []residencyDecisionCase{
		{"sg-allows-eu", residencyPreviewSGPack, residencyPreviewSGDigest, "SG", "EU", "openai", true, "", ""},
		{"sg-denies-us", residencyPreviewSGPack, residencyPreviewSGDigest, "SG", "US", "openai", false,
			"model upstream region not in PDPA/MAS allowed jurisdictions", "jurisdiction:US"},
		{"sg-family-is-case-sensitive", residencyPreviewSGPack, residencyPreviewSGDigest, "SG", "EU", "OpenAI", false, familyReason, "family:OpenAI"},
		{"in-allows-sg", residencyPreviewINPack, residencyPreviewINDigest, "IN", "SG", "openai", true, "", ""},
		{"in-blacklist-precedes-family", residencyPreviewINPack, residencyPreviewINDigest, "IN", "CN", "OpenAI", false,
			"model upstream region is on the DPDP government blacklist", "blacklist:CN"},
		{"shortest-family", residencyPreviewSGPack, residencyPreviewSGDigest, "SG", "EU", "0", false, familyReason, "family:0"},
		{"longest-family", residencyPreviewSGPack, residencyPreviewSGDigest, "SG", "EU", longFamily, false, familyReason, "family:" + longFamily},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertResidencyDecision(t, dir, "1", tc)
		})
	}
}

func TestEvaluateResidencyPinnedChange(t *testing.T) {
	const changedPin = "32cca87d28b55d9254a21ecca757fb134cdb13bf6875fca4e9275c42a07590f1"
	original := residencyPreviewFixturePath(t)
	t.Setenv("YABANIN_RESIDENCY_PACK_DIR", original)
	t.Setenv("YABANIN_RESIDENCY_PACK_PINS", residencyPreviewSGPack+"="+residencyPreviewSGDigest)
	data := readPinnedResidencyFixture(t, original, residencyPreviewSGPack, residencyPreviewSGDigest)
	changed := strings.NewReplacer(`"pack_version": "1"`, `"pack_version": "2"`, `"SG", "EU"`, `"SG", "US"`).Replace(string(data))
	dir := t.TempDir()
	writePreviewTestFile(t, filepath.Join(dir, residencyPreviewSGPack+".json"), changed)

	assertResidencyPreviewRejected(t, residencyPreviewTestArgs(dir, residencyPreviewSGPack, residencyPreviewSGDigest, "SG", "EU", "openai")...)
	assertResidencyDecision(t, dir, "2", residencyDecisionCase{
		id: residencyPreviewSGPack, digest: changedPin, region: "SG", modelRegion: "EU", family: "openai",
		allowed: false, reason: "model upstream region not in PDPA/MAS allowed jurisdictions", violation: "jurisdiction:EU",
	})
	readPinnedResidencyFixture(t, dir, residencyPreviewSGPack, changedPin)
}

func assertResidencyPreviewRejected(t *testing.T, args ...string) {
	t.Helper()
	const message = "residency preview: invalid input or evaluation failed"
	var out, stderr bytes.Buffer
	err := executeResidencyPreviewTest(&out, &stderr, args...)
	if err == nil || err.Error() != message || out.Len() != 0 || (stderr.Len() != 0 && stderr.String() != "Error: "+message+"\n") {
		t.Fatalf("expected safe rejection, got stdout=%q stderr=%q err=%v", out.String(), stderr.String(), err)
	}
}

func TestEvaluateResidencyInvalidFlags(t *testing.T) {
	dir := residencyPreviewFixturePath(t)
	t.Setenv("YABANIN_RESIDENCY_PACK_DIR", dir)
	t.Setenv("YABANIN_RESIDENCY_PACK_PINS", residencyPreviewSGPack+"="+residencyPreviewSGDigest)
	args := residencyPreviewTestArgs(dir, residencyPreviewSGPack, residencyPreviewSGDigest, "SG", "EU", "openai")
	for i := 0; i < len(args); i += 2 {
		flag, value := args[i], args[i+1]
		without := slices.Concat(args[:i], args[i+2:])
		for _, tc := range []struct {
			name string
			args []string
		}{
			{"omitted", without},
			{"missing-value", slices.Concat(without, []string{flag})},
			{"empty", slices.Concat(without, []string{flag, ""})},
			{"empty-equals", slices.Concat(without, []string{flag + "="})},
			{"repeated", slices.Concat(args, []string{flag, value})},
			{"repeated-mixed", slices.Concat(args, []string{flag + "=" + value})},
		} {
			t.Run(strings.TrimPrefix(flag, "--")+"/"+tc.name, func(t *testing.T) {
				assertResidencyPreviewRejected(t, tc.args...)
			})
		}
	}
	assertInvalidResidencyFlagValues(t, args)
	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{"positional", []string{"UNEXPECTED_INPUT"}},
		{"positional-after-delimiter", []string{"--", "--private=UNEXPECTED_INPUT"}},
		{"unknown-flag", []string{"--private=UNEXPECTED_INPUT"}},
		{"gateway-flag", []string{"--api-key", "UNEXPECTED_INPUT"}},
		{"org-override", []string{"--org=UNEXPECTED_INPUT"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertResidencyPreviewRejected(t, slices.Concat(args, tc.extra)...)
		})
	}
}

func assertInvalidResidencyFlagValues(t *testing.T, args []string) {
	t.Helper()
	for _, tc := range []struct {
		flag   string
		values []string
	}{
		{"--pack-id", []string{"../residency/sg_pdpa_mas", "sg_pdpa_mas.json", "sg_pdpa_mas "}},
		{"--region", []string{"S", "SGP", "sg", "Sg", "S1", "É", "SÉ", "SG\n"}},
		{"--model-region", []string{"E", "EUR", "eu", "eU", "E1", "É", "EÜ", " EU"}},
		{"--family", []string{"_openai", ".openai", "-openai", "open/ai", "open ai", "openái", "openai\n", "open\x00ai", strings.Repeat("a", 129)}},
	} {
		i := slices.Index(args, tc.flag) + 1
		for _, value := range tc.values {
			t.Run(fmt.Sprintf("%s/%q", strings.TrimPrefix(tc.flag, "--"), value), func(t *testing.T) {
				bad := slices.Clone(args)
				bad[i] = value
				assertResidencyPreviewRejected(t, bad...)
			})
		}
	}
}

func TestEvaluateResidencyRejectedFiles(t *testing.T) {
	dir := residencyPreviewFixturePath(t)
	data := readPinnedResidencyFixture(t, dir, residencyPreviewSGPack, residencyPreviewSGDigest)
	modified := t.TempDir()
	writePreviewTestFile(t, filepath.Join(modified, residencyPreviewSGPack+".json"), string(data)+" ")
	renamed := t.TempDir()
	writePreviewTestFile(t, filepath.Join(renamed, residencyPreviewINPack+".json"), string(data))

	for _, tc := range []struct{ name, dir, id, digest, region string }{
		{"stale-pin", modified, residencyPreviewSGPack, residencyPreviewSGDigest, "SG"},
		{"missing-file", t.TempDir(), residencyPreviewSGPack, residencyPreviewSGDigest, "SG"},
		{"renamed-with-matching-pin", renamed, residencyPreviewINPack, residencyPreviewSGDigest, "SG"},
		{"wrong-region", dir, residencyPreviewSGPack, residencyPreviewSGDigest, "IN"},
		{"wrong-digest", dir, residencyPreviewSGPack, strings.Repeat("0", 64), "SG"},
		{"prefixed-digest", dir, residencyPreviewSGPack, "sha256:" + residencyPreviewSGDigest, "SG"},
		{"nonhex-digest", dir, residencyPreviewSGPack, "g" + residencyPreviewSGDigest[1:], "SG"},
		{"short-digest", dir, residencyPreviewSGPack, residencyPreviewSGDigest[1:], "SG"},
		{"uppercase-digest", dir, residencyPreviewSGPack, strings.ToUpper(residencyPreviewSGDigest), "SG"},
		{"file-as-directory", filepath.Join(dir, residencyPreviewSGPack+".json"), residencyPreviewSGPack, residencyPreviewSGDigest, "SG"},
		{"relative-directory", residencyPreviewFixtureDir, residencyPreviewSGPack, residencyPreviewSGDigest, "SG"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertResidencyPreviewRejected(t, residencyPreviewTestArgs(tc.dir, tc.id, tc.digest, tc.region, "EU", "openai")...)
		})
	}
}

type residencyPreviewErrorWriter struct{ err error }

func (w residencyPreviewErrorWriter) Write([]byte) (int, error) { return 0, w.err }

func TestEvaluateResidencyWriterError(t *testing.T) {
	dir := residencyPreviewFixturePath(t)
	args := residencyPreviewTestArgs(dir, residencyPreviewSGPack, residencyPreviewSGDigest, "SG", "EU", "openai")
	want := errors.New("residency preview output failed")
	var stderr bytes.Buffer
	if err := executeResidencyPreviewTest(residencyPreviewErrorWriter{err: want}, &stderr, args...); !errors.Is(err, want) {
		t.Fatalf("writer error = %v, want %v; stderr=%q", err, want, stderr.String())
	}
}
