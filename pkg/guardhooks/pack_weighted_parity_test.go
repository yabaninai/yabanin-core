package guardhooks

import (
	"os"
	"testing"
)

func TestWeightedExternalINN12(t *testing.T) {
	const root = "testdata/weighted/ru"
	const digits = "500100732259" // ru-inn12-valid in the inputs matrix
	const valid = "ИНН " + digits
	if validateINN(digits) {
		t.Fatal("the matrix fixture must exercise the legacy INN veto")
	}
	manifest, err := os.ReadFile(root + "/manifest.json")
	if err != nil {
		t.Fatalf("read weighted INN12 manifest: %v", err)
	}
	source := PackSource{Root: root, Manifest: manifest}
	evaluator := loadWeightedINN12Evaluator(t, source)

	findings := evaluateWeightedINN12(t, evaluator, valid)
	if len(findings) != 1 {
		t.Fatalf("standalone valid INN12: got %d findings, want 1", len(findings))
	}
	finding := findings[0]
	if finding.Start != 7 || finding.End != 19 {
		t.Errorf("standalone finding byte span = [%d,%d), want [7,19)", finding.Start, finding.End)
	}
	if finding.Detector != "pack:ru:inn12" || finding.Category != CatINNSNILS {
		t.Error("standalone finding must identify the external INN12 rule and INN/SNILS category")
	}

	for _, tc := range []struct{ name, text string }{
		{"last-check-digit-mutated", valid[:len(valid)-1] + "8"},
		{"inn10", "ИНН 7707083893"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := len(evaluateWeightedINN12(t, evaluator, tc.text)); got != 0 {
				t.Errorf("standalone INN12 rule produced %d findings, want 0", got)
			}
		})
	}

	t.Run("combined-redaction", func(t *testing.T) {
		assertWeightedINN12Redaction(t, source, valid)
	})
}

func loadWeightedINN12Evaluator(t *testing.T, source PackSource) *Evaluator {
	t.Helper()
	const digest = "111e546d7bb541adb912e4a3e67c76dfe501e8e3818351f13994a6992e58b4e5"
	pack, rules, err := LoadDetectorPack(source.Root, source.Manifest)
	if err != nil {
		t.Fatalf("load weighted INN12 pack: %v", err)
	}
	if got := pack.Manifest; got.PackID != "ru" || got.PackVersion != "1" || got.SchemaVersion != WeightedPackManifestVersion {
		t.Fatal("unexpected weighted INN12 manifest identity")
	}
	if pack.Digest != digest {
		t.Errorf("weighted INN12 pack digest = %q, want %q", pack.Digest, digest)
	}
	if len(rules) != 1 {
		t.Fatalf("weighted INN12 pack loaded %d rules, want 1", len(rules))
	}
	want := RuleVersion{PackID: "ru", PackVersion: "1", RuleID: "inn12", RuleVersion: "1"}
	if got := rules[0].Identity(); got != want {
		t.Errorf("loaded rule identity = %+v, want %+v", got, want)
	}
	evaluator, err := NewEvaluator(rules...)
	if err != nil {
		t.Fatalf("build standalone weighted INN12 evaluator: %v", err)
	}
	return evaluator
}

func evaluateWeightedINN12(t *testing.T, evaluator *Evaluator, text string) []Finding {
	t.Helper()
	result, err := evaluator.Evaluate(Invocation{
		Context: t.Context(), Version: RuntimeVersion, Phase: PhaseBefore, Kind: ContentText, Text: text,
	})
	if err != nil {
		t.Fatal("standalone weighted INN12 evaluation failed")
	}
	return result.Findings
}

func assertWeightedINN12Redaction(t *testing.T, source PackSource, text string) {
	t.Helper()
	// The legacy veto applies to the built-in label, not the external rule.
	if out, hits, err := New(ModeRedact).Apply(text); err != nil || out != nil || len(hits) != 0 {
		t.Fatal("built-in-only hook must leave the matrix input unchanged without a hit")
	}
	hook, err := LoadPackHook(ModeRedact, []PackSource{source})
	if err != nil {
		t.Fatalf("load combined weighted INN12 hook: %v", err)
	}
	out, hits, err := hook.Apply(text)
	if err != nil {
		t.Fatal("combined weighted INN12 hook failed to apply")
	}
	if len(hits) != 1 || hits[0].Category != CatINNSNILS || hits[0].Outcome != OutcomeRedact {
		t.Error("combined hook must report exactly one INN/SNILS redaction hit")
	}
	if string(out) != "ИНН [REDACTED_ID]" {
		t.Error("combined hook must replace exactly the INN12 span and preserve the prefix")
	}
}
