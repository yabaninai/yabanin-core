package runtimesignal_test

import (
	"math"
	"strings"
	"testing"

	signal "github.com/reireirei/yabanin/pkg/runtimesignal"
)

func contextSteps(tokens ...uint32) []signal.ContextStep {
	steps := make([]signal.ContextStep, len(tokens))
	for i, estimate := range tokens {
		steps[i] = signal.ContextStep{Sequence: uint64(i) + 1, OrgID: "org", SessionID: "session", Tokens: estimate}
	}
	return steps
}

func TestContextInflation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tokens   []uint32
		minRatio float64
		want     *signal.ContextInflationEvidence
	}{
		{"below by one float step", []uint32{100, 150, 200}, math.Nextafter(2, 3), nil},
		{"at threshold", []uint32{100, 150, 200}, 2, inflationEvidence(100, 200, 2)},
		{"above threshold", []uint32{100, 150, 250}, 2, inflationEvidence(100, 250, 2.5)},
		{"flat intermediate step", []uint32{100, 100, 250}, 2, nil},
		{"falling intermediate step", []uint32{100, 90, 250}, 2, nil},
		{"older growth drops out", []uint32{50, 100, 150, 190}, 2, nil},
		{"older decline drops out", []uint32{400, 100, 150, 200}, 2, inflationEvidence(100, 200, 2)},
		{"maximum estimate", []uint32{1, 2, math.MaxUint32}, 2, inflationEvidence(1, math.MaxUint32, 4294967295)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			detector, err := signal.NewContextInflationDetector(signal.ContextInflationConfig{Steps: 3, MinRatio: tc.minRatio})
			if err != nil {
				t.Fatal(err)
			}
			got, reason := detector.Detect(signal.ContextInflationInput{Steps: contextSteps(tc.tokens...)})
			if reason != "" || !equalEvidence(got, tc.want) {
				t.Fatalf("Detect = %+v, %q; want %+v, no abstention", got, reason, tc.want)
			}
		})
	}
}

func inflationEvidence(first, last uint32, ratio float64) *signal.ContextInflationEvidence {
	return &signal.ContextInflationEvidence{
		Finding: signal.Finding{Kind: signal.KindContextInflation, Action: "flag"},
		Steps:   3, FirstTokens: first, LastTokens: last, Ratio: ratio,
	}
}

func equalEvidence[T comparable](got, want *T) bool {
	if got == nil || want == nil {
		return got == want
	}
	return *got == *want
}

func TestContextInflationAbstains(t *testing.T) {
	detector, err := signal.NewContextInflationDetector(signal.ContextInflationConfig{Steps: 3, MinRatio: 2})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		want   signal.DetectorAbstention
		change func(*signal.ContextInflationInput)
	}{
		{"empty", signal.AbstainInsufficient, func(in *signal.ContextInflationInput) { in.Steps = nil }},
		{"short", signal.AbstainInsufficient, func(in *signal.ContextInflationInput) { in.Steps = in.Steps[2:] }},
		{"reported truncation", signal.AbstainTruncated, func(in *signal.ContextInflationInput) { in.Truncated = true }},
		{"over input limit", signal.AbstainTruncated, func(in *signal.ContextInflationInput) { in.Steps = make([]signal.ContextStep, 4097) }},
		{"gap in prefix", signal.AbstainTruncated, func(in *signal.ContextInflationInput) {
			for i := 1; i < len(in.Steps); i++ {
				in.Steps[i].Sequence++
			}
		}},
		{"duplicate", signal.AbstainOutOfOrder, func(in *signal.ContextInflationInput) { in.Steps[2].Sequence = 2 }},
		{"reversed", signal.AbstainOutOfOrder, func(in *signal.ContextInflationInput) { in.Steps[2], in.Steps[3] = in.Steps[3], in.Steps[2] }},
		{"zero sequence", signal.AbstainInvalidEvent, func(in *signal.ContextInflationInput) { in.Steps[0].Sequence = 0 }},
		{"zero estimate", signal.AbstainInvalidEvent, func(in *signal.ContextInflationInput) { in.Steps[1].Tokens = 0 }},
		{"missing session", signal.AbstainInvalidEvent, func(in *signal.ContextInflationInput) { in.Steps[0].SessionID = "" }},
		{"mixed sessions", signal.AbstainInvalidEvent, func(in *signal.ContextInflationInput) { in.Steps[1].SessionID = "other" }},
		{"same name in other org", signal.AbstainInvalidEvent, func(in *signal.ContextInflationInput) { in.Steps[1].OrgID = "other" }},
		{"oversized scope", signal.AbstainInvalidEvent, func(in *signal.ContextInflationInput) { in.Steps[0].OrgID = strings.Repeat("a", 129) }},
		{"malformed scope", signal.AbstainInvalidEvent, func(in *signal.ContextInflationInput) { in.Steps[0].SessionID = "not a token" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			input := signal.ContextInflationInput{Steps: contextSteps(90, 100, 150, 250)}
			tc.change(&input)
			if got, reason := detector.Detect(input); got != nil || reason != tc.want {
				t.Fatalf("Detect = %+v, %q; want no finding, %q", got, reason, tc.want)
			}
		})
	}
}

func TestContextInflationConfig(t *testing.T) {
	for _, cfg := range []signal.ContextInflationConfig{
		{Steps: 1, MinRatio: 2},
		{Steps: 4097, MinRatio: 2},
		{Steps: 3, MinRatio: 1},
		{Steps: 3, MinRatio: math.NaN()},
		{Steps: 3, MinRatio: math.Inf(1)},
	} {
		if _, err := signal.NewContextInflationDetector(cfg); err == nil {
			t.Errorf("accepted invalid config %+v", cfg)
		}
	}
	var zero signal.ContextInflationDetector
	if got, reason := zero.Detect(signal.ContextInflationInput{}); got != nil || reason != signal.AbstainInvalidConfig {
		t.Fatalf("zero detector = %+v, %q; want invalid config", got, reason)
	}
}

func TestContextInflationFullWindow(t *testing.T) {
	detector, err := signal.NewContextInflationDetector(signal.ContextInflationConfig{Steps: 4096, MinRatio: 2})
	if err != nil {
		t.Fatal(err)
	}
	steps := make([]signal.ContextStep, 4096)
	for i := range steps {
		steps[i] = signal.ContextStep{Sequence: math.MaxUint64 - 4095 + uint64(i), SessionID: "retained-session", Tokens: uint32(i) + 1}
	}
	input := signal.ContextInflationInput{Steps: steps}
	want := signal.ContextInflationEvidence{
		Finding: signal.Finding{Kind: signal.KindContextInflation, Action: "flag"},
		Steps:   4096, FirstTokens: 1, LastTokens: 4096, Ratio: 4096,
	}
	for _, name := range []string{"first caller", "second caller"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got, reason := detector.Detect(input); reason != "" || !equalEvidence(got, &want) {
				t.Fatalf("Detect = %+v, %q; want %+v, no abstention", got, reason, want)
			}
		})
	}
}
