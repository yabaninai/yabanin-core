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
	"testing/iotest"
)

type verticalTestPack struct {
	dir, id, region, version, digest string
}

func verticalFixtures(t *testing.T) (verticalTestPack, verticalTestPack) {
	t.Helper()
	dir, err := filepath.Abs("../../packs/verticals")
	if err != nil {
		t.Fatal(err)
	}
	return verticalTestPack{dir, "education_ferpa", "US", "1", "67fad89602578ea42165400d304376ca6f8c7d2bde322f19ab3547b485e19612"},
		verticalTestPack{dir, "legal_privilege", "GLOBAL", "1", "3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424"}
}

func (p verticalTestPack) args() []string {
	return []string{"--dir", p.dir, "--pack-id", p.id, "--region", p.region, "--expected-digest", p.digest}
}

func (p verticalTestPack) comparedTo(previous verticalTestPack) []string {
	return append(p.args(), "--previous-dir", previous.dir, "--expected-previous-digest", previous.digest)
}

func (p verticalTestPack) document(t *testing.T) string {
	t.Helper()
	path := filepath.Join(p.dir, p.id+".json")
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != p.digest {
		t.Fatal("fixture differs from approved pack")
	}
	return string(data)
}

func (p verticalTestPack) revision(t *testing.T, contents, revision string) verticalTestPack {
	t.Helper()
	p.dir = t.TempDir()
	p.version = revision
	p.digest = fmt.Sprintf("%x", sha256.Sum256([]byte(contents)))
	writePreviewTestFile(t, filepath.Join(p.dir, p.id+".json"), contents)
	return p
}

type verticalTestEffect struct {
	denied   bool
	reason   string
	metadata map[string]any
}

func (p verticalTestPack) report(effect verticalTestEffect) map[string]any {
	if effect.metadata == nil {
		effect.metadata = map[string]any{}
	}
	return map[string]any{
		"pack_id": p.id, "pack_version": p.version, "digest": p.digest, "region": p.region,
		"denied": effect.denied, "reason": effect.reason, "metadata": effect.metadata,
		"offline": true, "activated": false,
	}
}

func runVerticalPreview(in io.Reader, out, stderr io.Writer, args []string) error {
	cmd := RootCommand()
	cmd.SetIn(in)
	cmd.SetOut(out)
	cmd.SetErr(stderr)
	cmd.SetArgs(append([]string{"evaluate", "vertical"}, args...))
	return cmd.Execute()
}

func expectVerticalReport(t *testing.T, args []string, sample string, want map[string]any) {
	t.Helper()
	var out, stderr bytes.Buffer
	if err := runVerticalPreview(strings.NewReader(sample), &out, &stderr, args); err != nil || stderr.Len() != 0 {
		t.Fatal("valid vertical preview did not succeed silently")
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("expected exactly one offline decision matching %#v", want)
	}
}

func TestEvaluateVerticalShippedProfiles(t *testing.T) {
	education, legal := verticalFixtures(t)
	annotated := verticalTestEffect{metadata: map[string]any{"ferpa_flagged": "true", "education_data_detected": "true"}}
	for _, tc := range []struct {
		name   string
		pack   verticalTestPack
		sample string
		want   verticalTestEffect
	}{
		{"substring-annotation", education, `{"prompt":"PRIVATE_upGRADE_42"}`, annotated},
		{"system-only-excluded", education, `{"prompt":"PRIVATE_42","system_prompt":"student GPA SYSTEM_42"}`, verticalTestEffect{}},
		{"no-legal-match", legal, `{"prompt":"PRIVATE_42","system_prompt":""}`, verticalTestEffect{}},
		{"legal-system", legal, `{"prompt":"PRIVATE_42","system_prompt":"SYSTEM_42 Work Product Doctrine"}`,
			verticalTestEffect{true, `attorney-client privilege detected — "work product doctrine" blocked`,
				map[string]any{"legal_privilege_detected": "true", "privilege_term": "work product doctrine"}}},
		{"joined-source", legal, `{"prompt":"PRIVATE_42 confidential","system_prompt":"LEGAL ADVICE SYSTEM_42"}`,
			verticalTestEffect{true, `attorney-client privilege detected — "confidential legal advice" blocked`,
				map[string]any{"legal_privilege_detected": "true", "privilege_term": "confidential legal advice"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectVerticalReport(t, tc.pack.args(), tc.sample, tc.pack.report(tc.want))
		})
	}
}

func TestEvaluateVerticalComparesEffects(t *testing.T) {
	_, legal := verticalFixtures(t)
	data := legal.document(t)
	v2 := strings.Replace(data, `"pack_version": "1"`, `"pack_version": "2"`, 1)
	const both = `{"prompt":"PRIVILEGED COMMUNICATION PRIVATE_42","system_prompt":"ATTORNEY-CLIENT SYSTEM_42"}`
	const one = `{"prompt":"ATTORNEY-CLIENT PRIVATE_42"}`
	const reason = `attorney-client privilege detected — "attorney-client" blocked`
	meta := map[string]any{"legal_privilege_detected": "true", "privilege_term": "attorney-client"}
	original := verticalTestEffect{true, reason, meta}
	for _, tc := range []struct {
		name, document, version, sample string
		effect                          verticalTestEffect
		changed                         bool
	}{
		{"identical-pins", data, "1", both, original, false},
		{"version-only", v2, "2", both, original, false},
		{"removed-marker", strings.Replace(v2, `"attorney-client", `, "", 1), "2", one, verticalTestEffect{}, true},
		{"declared-order", strings.Replace(v2, `"attorney-client", "privileged communication"`, `"privileged communication", "attorney-client"`, 1), "2", both,
			verticalTestEffect{true, `attorney-client privilege detected — "privileged communication" blocked`,
				map[string]any{"legal_privilege_detected": "true", "privilege_term": "privileged communication"}}, true},
		{"reason-only", strings.Replace(v2, `"blocked"`, `"withheld"`, 1), "2", both,
			verticalTestEffect{true, `attorney-client privilege detected — "attorney-client" withheld`, meta}, true},
		{"metadata-only", strings.Replace(v2, `"legal_privilege_detected": "true"`, `"legal_privilege_detected": "review"`, 1), "2", both,
			verticalTestEffect{true, reason, map[string]any{"legal_privilege_detected": "review", "privilege_term": "attorney-client"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := legal.revision(t, tc.document, tc.version)
			want := current.report(tc.effect)
			want["previous"] = legal.report(original)
			want["decision_changed"] = tc.changed
			expectVerticalReport(t, current.comparedTo(legal), tc.sample, want)
		})
	}
}

func TestEvaluateVerticalIsolatesAnnotations(t *testing.T) {
	education, _ := verticalFixtures(t)
	data := strings.NewReplacer(`"pack_version": "1"`, `"pack_version": "2"`, `"student"`, `"enrollment"`).Replace(education.document(t))
	current := education.revision(t, data, "2")
	const sample = `{"prompt":"PRIVATE enrollment 42"}`
	annotated := verticalTestEffect{metadata: map[string]any{"ferpa_flagged": "true", "education_data_detected": "true"}}
	want := current.report(annotated)
	want["previous"] = education.report(verticalTestEffect{})
	want["decision_changed"] = true
	expectVerticalReport(t, current.comparedTo(education), sample, want)

	rollback := education.report(verticalTestEffect{})
	rollback["previous"] = current.report(annotated)
	rollback["decision_changed"] = true
	expectVerticalReport(t, education.comparedTo(current), sample, rollback)
}

func expectVerticalFailure(t *testing.T, in io.Reader, args []string) {
	t.Helper()
	const diagnostic = "vertical preview: invalid input or evaluation failed"
	var out, stderr bytes.Buffer
	err := runVerticalPreview(in, &out, &stderr, args)
	if err == nil || err.Error() != diagnostic || out.Len() != 0 || (stderr.Len() != 0 && stderr.String() != "Error: "+diagnostic+"\n") {
		t.Fatal("expected a generic rejection without sample, option values or partial output")
	}
}

func expectVerticalBeforeInput(t *testing.T, args []string) {
	t.Helper()
	input := new(unexpectedPackInput)
	expectVerticalFailure(t, input, args)
	if input.read {
		t.Fatal("read stdin before verifying both selections")
	}
}

func TestEvaluateVerticalRequiresExactOptions(t *testing.T) {
	education, _ := verticalFixtures(t)
	t.Setenv("YABANIN_VERTICAL_PACK_DIR", education.dir)
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", education.id+"="+education.digest)
	args := education.comparedTo(education)
	for i := 0; i < len(args); i += 2 {
		flag, value := args[i], args[i+1]
		without := slices.Concat(args[:i], args[i+2:])
		for _, tc := range []struct {
			name  string
			flags []string
		}{
			{"missing", without},
			{"missing-value", slices.Concat(without, []string{flag})},
			{"empty", slices.Concat(without, []string{flag, ""})},
			{"empty-equals", slices.Concat(without, []string{flag + "="})},
			{"duplicate", slices.Concat(args, []string{flag, value})},
			{"duplicate-mixed", slices.Concat(args, []string{flag + "=" + value})},
		} {
			t.Run(flag+"/"+tc.name, func(t *testing.T) { expectVerticalBeforeInput(t, tc.flags) })
		}
	}
	for _, option := range []string{"--base-url", "--admin-url", "--api-key", "--org", "--unknown", "--model-region", "--"} {
		t.Run(option, func(t *testing.T) {
			expectVerticalBeforeInput(t, append(education.args(), option, "PRIVATE_OPTION"))
		})
	}
	expectVerticalBeforeInput(t, append(education.args(), "PRIVATE_POSITIONAL"))
}

func TestEvaluateVerticalVerifiesBothProfilesBeforeInput(t *testing.T) {
	_, legal := verticalFixtures(t)
	data := legal.document(t)
	v2 := strings.Replace(data, `"pack_version": "1"`, `"pack_version": "2"`, 1)
	modified := legal.revision(t, data+" ", "1")
	for name, bad := range map[string]verticalTestPack{
		"same-version-new-bytes": modified,
		"bad-document":           legal.revision(t, v2+"{", "2"),
		"wrong-id":               legal.revision(t, strings.Replace(v2, "legal_privilege", "wrong_id", 1), "2"),
		"wrong-region":           legal.revision(t, strings.Replace(v2, "GLOBAL", "US", 1), "2"),
	} {
		t.Run(name, func(t *testing.T) {
			expectVerticalBeforeInput(t, legal.comparedTo(bad))
			expectVerticalBeforeInput(t, bad.comparedTo(legal))
		})
	}
	for _, tc := range []struct {
		name, flag, value string
	}{
		{"missing-file", "--dir", t.TempDir()},
		{"relative", "--dir", "../../packs/verticals"},
		{"traversal", "--pack-id", "../verticals/legal_privilege"},
		{"wrong-region-option", "--region", "US"},
		{"lowercase", "--region", "global"},
		{"stale", "--expected-digest", strings.Repeat("a", 64)},
		{"uppercase", "--expected-digest", strings.ToUpper(legal.digest)},
		{"short", "--expected-digest", legal.digest[1:]},
		{"missing-previous", "--previous-dir", t.TempDir()},
		{"relative-previous", "--previous-dir", "../../packs/verticals"},
		{"stale-previous", "--expected-previous-digest", strings.Repeat("a", 64)},
		{"uppercase-previous", "--expected-previous-digest", strings.ToUpper(legal.digest)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := legal.comparedTo(legal)
			args[slices.Index(args, tc.flag)+1] = tc.value
			expectVerticalBeforeInput(t, args)
		})
	}
}

func TestEvaluateVerticalStrictSample(t *testing.T) {
	education, _ := verticalFixtures(t)
	args := education.args()
	boundary := `{"prompt":"x` + strings.Repeat("Ω", 8185) + `"}`
	if len(boundary) != 16384 {
		t.Fatal("wrong UTF-8 boundary fixture")
	}
	expectVerticalReport(t, args, boundary, education.report(verticalTestEffect{}))
	for name, sample := range map[string]string{
		"too-many-bytes":     boundary + " ",
		"empty":              "",
		"non-object":         `["PRIVATE"]`,
		"missing":            `{"system_prompt":"PRIVATE"}`,
		"empty-prompt":       `{"prompt":""}`,
		"null-prompt":        `{"prompt":null}`,
		"numeric-prompt":     `{"prompt":1}`,
		"null-system":        `{"prompt":"PRIVATE","system_prompt":null}`,
		"array-system":       `{"prompt":"PRIVATE","system_prompt":[]}`,
		"duplicate":          `{"prompt":"PRIVATE","prompt":"other"}`,
		"escaped-duplicate":  `{"prompt":"PRIVATE","\u0070rompt":"other"}`,
		"duplicate-system":   `{"prompt":"PRIVATE","system_prompt":"A","system_prompt":"B"}`,
		"unexpected":         `{"prompt":"PRIVATE","metadata":{}}`,
		"wrong-case":         `{"Prompt":"PRIVATE"}`,
		"trailing":           `{"prompt":"PRIVATE"}{}`,
		"malformed":          `{"prompt":"PRIVATE"`,
		"invalid-utf8":       `{"prompt":"` + "\xff" + `"}`,
		"unpaired-surrogate": `{"prompt":"\ud800"}`,
	} {
		t.Run(name, func(t *testing.T) { expectVerticalFailure(t, strings.NewReader(sample), args) })
	}
}

func TestEvaluateVerticalIOFailures(t *testing.T) {
	education, _ := verticalFixtures(t)
	args := education.comparedTo(education)
	const sample = `{"prompt":"PRIVATE student"}`
	expectVerticalFailure(t, io.MultiReader(strings.NewReader(sample), iotest.ErrReader(errors.New("PRIVATE read failure"))), args)
	want := errors.New("output unavailable")
	var stderr bytes.Buffer
	err := runVerticalPreview(strings.NewReader(sample), residencyPreviewErrorWriter{err: want}, &stderr, args)
	if !errors.Is(err, want) || strings.Contains(err.Error(), "PRIVATE") || strings.Contains(stderr.String(), "PRIVATE") {
		t.Fatal("writer error was lost or disclosed private input")
	}
}
