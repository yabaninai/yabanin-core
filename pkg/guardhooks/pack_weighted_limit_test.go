package guardhooks

import (
	"errors"
	"strings"
	"testing"
)

func TestWeightedPackCombinedLimit(t *testing.T) {
	const pair = `{"rule_id":"pair","rule_version":"1","category":"secret","pattern":"\\b[0-9]{2}\\b","weighted_digits":[{"weights":[1],"modulus":11,"remainder":10}]}`
	root, manifest := writeWeightedPack(t, weightedPackSchema, `{"rules":[`+weightedRuleJSON+`,`+pair+`]}`)
	_, detectors, err := LoadDetectorPack(root, manifest)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewEvaluator(detectors...)
	if err != nil {
		t.Fatal(err)
	}
	in := Invocation{Context: t.Context(), Version: RuntimeVersion, Phase: PhaseBefore, Kind: ContentText}
	in.Text = strings.Repeat("12340 ", 9999) + "11"
	result, err := e.Evaluate(in)
	if err != nil || len(result.Findings) != 10000 {
		t.Fatalf("exact cap: got %d findings, err=%v", len(result.Findings), err)
	}
	if last := result.Findings[9999]; last.Start != 59994 || last.End != 59996 {
		t.Fatalf("missing final pair at cap: %+v", last)
	}
	in.Text = strings.Repeat("12340 ", 10000) + "11"
	assertWeightedOverflow(t, e, in)
}

func assertWeightedOverflow(t *testing.T, e *Evaluator, in Invocation) {
	t.Helper()
	result, err := e.Evaluate(in)
	if err == nil || result.Verdict != "" || result.Findings != nil {
		t.Fatalf("overflow: verdict=%q findings=%d err=%v", result.Verdict, len(result.Findings), err)
	}
}

func TestWeightedPackMixedLimit(t *testing.T) {
	root, manifest := writeWeightedPack(t, weightedPackSchema, weightedPackJSON)
	const legacy = `{"detectors":[{"rule_id":"prefix","rule_version":"1","category":"secret","pattern":"x"}]}`
	text := strings.Repeat("x", 10000) + " 12340"
	for _, id := range []string{"a.first", "z.last"} {
		t.Run(id, func(t *testing.T) {
			dir := t.TempDir()
			h, err := LoadPackHook(ModeRedact, []PackSource{
				{Root: root, Manifest: manifest},
				{Root: dir, Manifest: p8finPack(t, dir, []byte(legacy), id, "1")},
			})
			if err != nil {
				t.Fatal(err)
			}
			assertWeightedOverflow(t, h.evaluator, Invocation{Context: t.Context(), Version: RuntimeVersion, Phase: PhaseBefore, Kind: ContentText, Text: text})
			out, hits, err := h.Apply(text)
			if !errors.Is(err, ErrDenied) || out != nil || len(hits) != 1 || hits[0].Category != CatDetectorFailure || hits[0].Outcome != OutcomeDeny {
				t.Fatalf("overflow: output=%d bytes, hits=%v, err=%v", len(out), hits, err)
			}
		})
	}
}

func TestWeightedPackScanFailure(t *testing.T) {
	evaluator := weightedPackEvaluator(t)
	text := strings.Repeat("12341 ", MaxFindingsPerDetection+1) + "12340"
	for _, tc := range []struct {
		mode    Mode
		outcome Outcome
	}{
		{ModeDeny, OutcomeDeny},
		{ModeRedact, OutcomeDeny},
		{ModeLog, OutcomeLog},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			h := NewWithEvaluator(tc.mode, evaluator)
			want := Hit{Category: CatDetectorFailure, Outcome: tc.outcome}
			if got := h.Scan(text); len(got) != 1 || got[0] != want {
				t.Errorf("Scan = %v, want %v", got, want)
			}
			if _, got, _ := h.Apply(text); len(got) != 1 || got[0] != want {
				t.Errorf("Apply hits = %v, want %v", got, want)
			}
		})
	}
	if got := NewWithEvaluator(ModeOff, evaluator).Scan(text); len(got) > 0 {
		t.Errorf("disabled Scan = %v, want no hits", got)
	}
}
