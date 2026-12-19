package guardhooks

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	weightedPackSchema = "guardpacks.v2-preview.1"
	weightedRuleFields = `"rule_id":"inventory","rule_version":"1","category":"secret","pattern":"\\b[0-9]{5}\\b"`
	weightedStepJSON   = `{"weights":[3,1,7,9],"modulus":13,"remainder":10}`
	weightedCheckJSON  = `,"weighted_digits":[` + weightedStepJSON + `]`
	weightedRuleJSON   = `{` + weightedRuleFields + weightedCheckJSON + `}`
	weightedPackJSON   = `{"rules":[` + weightedRuleJSON + `]}`
)

func writeWeightedPack(t *testing.T, schema, content string) (string, []byte) {
	t.Helper()
	root := t.TempDir()
	data := []byte(content)
	if err := os.WriteFile(filepath.Join(root, "detector.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"schema_version":%q,"pack_id":"synthetic.rules","pack_version":"1","runtime_api":"guardrails.v1","files":[{"path":"detector.json","sha256":"%x"}]}`, schema, sha256.Sum256(data))
	return root, []byte(manifest)
}

func weightedPackEvaluator(t *testing.T) *Evaluator {
	t.Helper()
	root, manifest := writeWeightedPack(t, weightedPackSchema, weightedPackJSON)
	pack, rules, err := LoadDetectorPack(root, manifest)
	if err != nil || len(rules) != 1 {
		t.Fatalf("load weighted pack: rules=%d err=%v", len(rules), err)
	}
	if want := fmt.Sprintf("%x", sha256.Sum256(manifest)); pack.Digest != want {
		t.Errorf("canonical pack digest = %q, want %q", pack.Digest, want)
	}
	wantID := RuleVersion{PackID: "synthetic.rules", PackVersion: "1", RuleID: "inventory", RuleVersion: "1"}
	if got := rules[0].Identity(); got != wantID {
		t.Errorf("rule identity = %#v, want %#v", got, wantID)
	}
	evaluator, err := NewEvaluator(rules...)
	if err != nil {
		t.Fatal(err)
	}
	return evaluator
}

func TestWeightedPackSpan(t *testing.T) {
	in := Invocation{Context: t.Context(), Version: RuntimeVersion, Phase: PhaseBefore, Kind: ContentText, Text: "Ω 12340 12341"}
	result, err := weightedPackEvaluator(t).Evaluate(in)
	if err != nil || len(result.Findings) != 1 {
		t.Fatalf("weighted findings = %#v, err=%v", result.Findings, err)
	}
	if f := result.Findings[0]; f.Start != 3 || f.End != 8 || f.Category != CatSecret {
		t.Errorf("finding = %#v, want secret at byte span [3,8)", f)
	}
}

func TestWeightedPackHook(t *testing.T) {
	evaluator := weightedPackEvaluator(t)
	for _, tc := range []struct {
		mode Mode
		out  Outcome
		text string
		err  error
	}{
		{ModeRedact, OutcomeRedact, "Ω [REDACTED_SECRET] 12341", nil},
		{ModeDeny, OutcomeDeny, "", ErrDenied},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			hook := NewWithEvaluator(tc.mode, evaluator)
			out, hits, err := hook.Apply("Ω 12340 12341")
			if !errors.Is(err, tc.err) || string(out) != tc.text || len(hits) != 1 {
				t.Fatalf("weighted hook: output=%q hits=%#v err=%v", out, hits, err)
			}
			if hits[0].Category != CatSecret || hits[0].Outcome != tc.out {
				t.Errorf("weighted hit = %#v, want secret:%s", hits[0], tc.out)
			}
			if out, hits, err := hook.Apply("Ω 12341"); out != nil || len(hits) != 0 || err != nil {
				t.Errorf("decoy changed the verdict: output=%q hits=%#v err=%v", out, hits, err)
			}
		})
	}
}

func TestWeightedPackRejectsInvalidRules(t *testing.T) {
	for _, tc := range []struct{ name, old, replacement string }{
		{"negative weight", `3,1,7,9`, `-1,1,7,9`},
		{"weight over 255", `3,1,7,9`, `256,1,7,9`},
		{"all zero weights", `3,1,7,9`, `0,0,0,0`},
		{"string weight", `3,1,7,9`, `"3",1,7,9`},
		{"null weight", `3,1,7,9`, `null,1,7,9`},
		{"omitted check", weightedCheckJSON, ""},
		{"null checks", weightedCheckJSON, `,"weighted_digits":null`},
		{"empty checks", weightedStepJSON, ""},
		{"null step", weightedStepJSON, `null,` + weightedStepJSON},
		{"too many checks", weightedStepJSON, strings.Repeat(weightedStepJSON+",", 4) + weightedStepJSON},
		{"missing rule version", `"rule_version":"1",`, ""},
		{"numeric rule version", `"rule_version":"1"`, `"rule_version":1`},
		{"unknown rule member", `"rule_version":"1"`, `"rule_version":"1","extra":0`},
		{"wrong member case", `"pattern":`, `"PATTERN":`},
		{"duplicate step member", `"modulus":13`, `"modulus":13,"modulus":13`},
		{"same ID across versions", weightedRuleJSON, weightedRuleJSON + "," + strings.Replace(weightedRuleJSON, `"rule_version":"1"`, `"rule_version":"2"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := strings.Replace(weightedPackJSON, tc.old, tc.replacement, 1)
			root, manifest := writeWeightedPack(t, weightedPackSchema, content)
			if _, rules, err := LoadDetectorPack(root, manifest); err == nil || len(rules) != 0 {
				t.Fatalf("invalid pack returned %d rules, err=%v", len(rules), err)
			}
		})
	}
}

func TestWeightedPackRequiresMatchingSchema(t *testing.T) {
	const v1Content = `{"detectors":[{` + weightedRuleFields + `}]}`
	for _, tc := range []struct{ schema, content string }{
		{GuardPackManifestVersion, weightedPackJSON},
		{weightedPackSchema, v1Content},
	} {
		t.Run(tc.schema, func(t *testing.T) {
			root, manifest := writeWeightedPack(t, tc.schema, tc.content)
			if _, rules, err := LoadDetectorPack(root, manifest); err == nil || len(rules) != 0 {
				t.Fatalf("schema/payload mismatch returned %d rules, err=%v", len(rules), err)
			}
		})
	}
}

func TestWeightedPackCandidateBudgetFailsClosed(t *testing.T) {
	hook := NewWithEvaluator(ModeDeny, weightedPackEvaluator(t))
	input := strings.Repeat("12341 ", MaxFindingsPerDetection+1) + "12340"
	out, hits, err := hook.Apply(input)
	if out != nil || !errors.Is(err, ErrDenied) || len(hits) != 1 {
		t.Fatalf("over-budget candidate scan: output=%q hits=%#v err=%v", out, hits, err)
	}
	if hits[0].Category != CatDetectorFailure || hits[0].Outcome != OutcomeDeny {
		t.Errorf("over-budget hit = %#v, want detector failure denial", hits[0])
	}
}

func TestWeightedPackFailedStageRetainsActiveHook(t *testing.T) {
	lifecycle, cas := jsonStageActive(t)
	active := lifecycle.ActiveHook()
	content := strings.Replace(weightedPackJSON, weightedCheckJSON, "", 1)
	root, manifest := writeWeightedPack(t, weightedPackSchema, content)
	if _, err := lifecycle.Stage(root, manifest); err == nil {
		t.Fatal("staged weighted pack without its check")
	}
	if lifecycle.ActiveHook() != active {
		t.Fatal("failed stage replaced the active hook")
	}
	assertJSONStageActive(t, lifecycle, cas)
}
