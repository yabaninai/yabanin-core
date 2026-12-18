package guardhooks

import (
	"slices"
	"testing"
)

func TestWeightedPackTwoStepChain(t *testing.T) {
	const content = `{"rules":[{
		"rule_id":"tile-batch","rule_version":"1","category":"secret","pattern":"\\b[0-9]{6}\\b",
		"weighted_digits":[
			{"weights":[2,5,3,1],"modulus":17,"remainder":7},
			{"weights":[7,1,4,2,3],"modulus":19,"remainder":8}
		]
	}]}`
	root, manifest := writeWeightedPack(t, weightedPackSchema, content)
	_, rules, err := LoadDetectorPack(root, manifest)
	if err != nil {
		t.Fatal(err)
	}
	evaluator, err := NewEvaluator(rules...)
	if err != nil {
		t.Fatal(err)
	}

	// The two sums are 30 and 46 for 241360, and 22 and 55 for 312551.
	// The decoy 241355 passes only step two: 43 % 19 % 8 = 5.
	const text = "Ω 241355 🧪 241360 / 241350 / 241361 / 312551 界"
	in := Invocation{Context: t.Context(), Version: RuntimeVersion, Phase: PhaseBefore, Kind: ContentText, Text: text}
	result, err := evaluator.Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	wantSpans := [][2]int{{15, 21}, {42, 48}}
	if !slices.EqualFunc(result.Findings, wantSpans, func(f Finding, span [2]int) bool {
		return [2]int{f.Start, f.End} == span
	}) {
		t.Errorf("findings = %#v, want byte spans %v", result.Findings, wantSpans)
	}

	const wantMask = "Ω 241355 🧪 [REDACTED_SECRET] / 241350 / 241361 / [REDACTED_SECRET] 界"
	wantHits := []Hit{{Category: CatSecret, Outcome: OutcomeRedact}}
	out, hits, err := NewWithEvaluator(ModeRedact, evaluator).Apply(text)
	if err != nil || string(out) != wantMask || !slices.Equal(hits, wantHits) {
		t.Fatalf("redaction = %q, hits = %#v, err = %v; want %q, %#v", out, hits, err, wantMask, wantHits)
	}
}
