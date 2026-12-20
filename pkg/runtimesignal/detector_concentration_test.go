package runtimesignal_test

import (
	"math"
	"strings"
	"testing"

	signal "github.com/reireirei/yabanin/pkg/runtimesignal"
)

func dispatches(labels ...signal.DispatchLabel) []signal.DispatchEvent {
	events := make([]signal.DispatchEvent, len(labels))
	for i, label := range labels {
		events[i] = signal.DispatchEvent{Sequence: uint64(i) + 1, Label: label}
	}
	return events
}

func TestProviderConcentration(t *testing.T) {
	a := signal.DispatchLabel{Provider: "a", Model: "vendor/fast@v1"}
	a2 := signal.DispatchLabel{Provider: "a", Model: "vendor/slow:2"}
	b := signal.DispatchLabel{Provider: "b", Model: a.Model}
	for _, tc := range []struct {
		name        string
		labels      []signal.DispatchLabel
		minShare    float64
		groupModels bool
		want        *signal.ProviderConcentrationEvidence
	}{
		{"below by one float step", []signal.DispatchLabel{a, a, a, b}, math.Nextafter(0.75, 1), true, nil},
		{"at threshold", []signal.DispatchLabel{a, a, a, b}, 0.75, true, concentrationEvidence(a, 3, 4, 0.75)},
		{"above threshold", []signal.DispatchLabel{a, a, a, a}, 0.75, true, concentrationEvidence(a, 4, 4, 1)},
		{"at minimum samples", []signal.DispatchLabel{a, a}, 1, true, concentrationEvidence(a, 2, 2, 1)},
		{"older concentration drops out", []signal.DispatchLabel{a, a, a, a, b, b}, 0.75, true, nil},
		{"older diversity drops out", []signal.DispatchLabel{b, b, a, a, a, b}, 0.75, true, concentrationEvidence(a, 3, 4, 0.75)},
		{"tie across providers", []signal.DispatchLabel{b, b, a, a}, 0.5, true, concentrationEvidence(a, 2, 4, 0.5)},
		{"tie across models", []signal.DispatchLabel{a2, a2, a, a}, 0.5, true, concentrationEvidence(a, 2, 4, 0.5)},
		{"models split the provider count", []signal.DispatchLabel{a, a2, a, b}, 0.75, true, nil},
		{"provider-only grouping", []signal.DispatchLabel{a, a2, a, b}, 0.75, false, concentrationEvidence(signal.DispatchLabel{Provider: "a"}, 3, 4, 0.75)},
		{"provider-only without model", []signal.DispatchLabel{{Provider: "a"}, a}, 1, false, concentrationEvidence(signal.DispatchLabel{Provider: "a"}, 2, 2, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			detector, err := signal.NewProviderConcentrationDetector(signal.ProviderConcentrationConfig{
				WindowSize: 4, MinSamples: 2, MinShare: tc.minShare, GroupByModel: tc.groupModels,
			})
			if err != nil {
				t.Fatal(err)
			}
			got, reason := detector.Detect(signal.ProviderConcentrationInput{Dispatches: dispatches(tc.labels...)})
			if reason != "" || !equalEvidence(got, tc.want) {
				t.Fatalf("Detect = %+v, %q; want %+v, no abstention", got, reason, tc.want)
			}
		})
	}
}

func concentrationEvidence(label signal.DispatchLabel, count, samples int, share float64) *signal.ProviderConcentrationEvidence {
	return &signal.ProviderConcentrationEvidence{
		Finding: signal.Finding{Kind: signal.KindProviderConcentration, Action: "flag"},
		Label:   label, Count: count, Samples: samples, Share: share,
	}
}

func TestProviderConcentrationAbstains(t *testing.T) {
	detector, err := signal.NewProviderConcentrationDetector(signal.ProviderConcentrationConfig{WindowSize: 2, MinSamples: 2, MinShare: 1, GroupByModel: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		want   signal.DetectorAbstention
		change func(*signal.ProviderConcentrationInput)
	}{
		{"empty", signal.AbstainInsufficient, func(in *signal.ProviderConcentrationInput) { in.Dispatches = nil }},
		{"short", signal.AbstainInsufficient, func(in *signal.ProviderConcentrationInput) { in.Dispatches = in.Dispatches[2:] }},
		{"reported truncation", signal.AbstainTruncated, func(in *signal.ProviderConcentrationInput) { in.Truncated = true }},
		{"over input limit", signal.AbstainTruncated, func(in *signal.ProviderConcentrationInput) { in.Dispatches = make([]signal.DispatchEvent, 4097) }},
		{"gap in prefix", signal.AbstainTruncated, func(in *signal.ProviderConcentrationInput) {
			in.Dispatches[1].Sequence = 3
			in.Dispatches[2].Sequence = 4
		}},
		{"duplicate", signal.AbstainOutOfOrder, func(in *signal.ProviderConcentrationInput) { in.Dispatches[1].Sequence = 1 }},
		{"reversed", signal.AbstainOutOfOrder, func(in *signal.ProviderConcentrationInput) {
			in.Dispatches[1], in.Dispatches[2] = in.Dispatches[2], in.Dispatches[1]
		}},
		{"zero sequence", signal.AbstainInvalidEvent, func(in *signal.ProviderConcentrationInput) { in.Dispatches[0].Sequence = 0 }},
		{"missing provider", signal.AbstainInvalidEvent, func(in *signal.ProviderConcentrationInput) { in.Dispatches[1].Label.Provider = "" }},
		{"missing model", signal.AbstainInvalidEvent, func(in *signal.ProviderConcentrationInput) { in.Dispatches[1].Label.Model = "" }},
		{"oversized model", signal.AbstainInvalidEvent, func(in *signal.ProviderConcentrationInput) { in.Dispatches[1].Label.Model = strings.Repeat("a", 129) }},
		{"malformed model", signal.AbstainInvalidEvent, func(in *signal.ProviderConcentrationInput) { in.Dispatches[1].Label.Model = "a\nb" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := signal.DispatchLabel{Provider: "a", Model: "m"}
			input := signal.ProviderConcentrationInput{Dispatches: dispatches(a, a, a)}
			tc.change(&input)
			if got, reason := detector.Detect(input); got != nil || reason != tc.want {
				t.Fatalf("Detect = %+v, %q; want no finding, %q", got, reason, tc.want)
			}
		})
	}
}

func TestProviderConcentrationConfig(t *testing.T) {
	for _, cfg := range []signal.ProviderConcentrationConfig{
		{WindowSize: 0, MinSamples: 1, MinShare: 0.5},
		{WindowSize: 4097, MinSamples: 1, MinShare: 0.5},
		{WindowSize: 4, MinSamples: 0, MinShare: 0.5},
		{WindowSize: 4, MinSamples: 5, MinShare: 0.5},
		{WindowSize: 4, MinSamples: 2, MinShare: 0},
		{WindowSize: 4, MinSamples: 2, MinShare: 1.01},
		{WindowSize: 4, MinSamples: 2, MinShare: math.NaN()},
		{WindowSize: 4, MinSamples: 2, MinShare: math.Inf(1)},
	} {
		if _, err := signal.NewProviderConcentrationDetector(cfg); err == nil {
			t.Errorf("accepted invalid config %+v", cfg)
		}
	}
	var zero signal.ProviderConcentrationDetector
	if got, reason := zero.Detect(signal.ProviderConcentrationInput{}); got != nil || reason != signal.AbstainInvalidConfig {
		t.Fatalf("zero detector = %+v, %q; want invalid config", got, reason)
	}
}

func TestProviderConcentrationFullWindow(t *testing.T) {
	detector, err := signal.NewProviderConcentrationDetector(signal.ProviderConcentrationConfig{WindowSize: 4096, MinSamples: 4096, MinShare: 1, GroupByModel: true})
	if err != nil {
		t.Fatal(err)
	}
	label := signal.DispatchLabel{Provider: "a", Model: strings.Repeat("m", 128)}
	events := make([]signal.DispatchEvent, 4096)
	for i := range events {
		events[i] = signal.DispatchEvent{Sequence: 50 + uint64(i), Label: label}
	}
	input := signal.ProviderConcentrationInput{Dispatches: events}
	want := concentrationEvidence(label, 4096, 4096, 1)
	for _, name := range []string{"first caller", "second caller"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got, reason := detector.Detect(input); reason != "" || !equalEvidence(got, want) {
				t.Fatalf("Detect = %+v, %q; want %+v, no abstention", got, reason, want)
			}
		})
	}
}
