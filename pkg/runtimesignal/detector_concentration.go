package runtimesignal

import (
	"regexp"
	"strings"
)

// ProviderConcentrationConfig sets a dispatch-count window and an inclusive share threshold.
type ProviderConcentrationConfig struct {
	WindowSize   int
	MinSamples   int
	MinShare     float64
	GroupByModel bool // Count provider/model pairs instead of providers alone.
}

// DispatchLabel uses bounded registry names, never credentials or request content.
// Model is required when GroupByModel is set.
type DispatchLabel struct {
	Provider string
	Model    string
}

// DispatchEvent is one dispatch, sequenced within a caller-selected stream.
type DispatchEvent struct {
	Sequence uint64
	Label    DispatchLabel
}

// ProviderConcentrationInput contains contiguous dispatches from one replica and scope.
// Truncated marks missing data, not intentional removal of events older than the window.
type ProviderConcentrationInput struct {
	Dispatches []DispatchEvent
	Truncated  bool
}

// ProviderConcentrationEvidence reports the top label, its count, and the denominator.
type ProviderConcentrationEvidence struct {
	Finding
	Label   DispatchLabel
	Count   int
	Samples int
	Share   float64
}

// ProviderConcentrationDetector does not retain dispatches between calls.
type ProviderConcentrationDetector struct {
	config ProviderConcentrationConfig
}

// NewProviderConcentrationDetector validates and copies the detector settings.
func NewProviderConcentrationDetector(cfg ProviderConcentrationConfig) (ProviderConcentrationDetector, error) {
	if cfg.WindowSize < 1 || cfg.WindowSize > MaxDetectorEvents {
		return ProviderConcentrationDetector{}, &ValidationError{Reason: DropMalformed, Field: "window_size"}
	}
	if cfg.MinSamples < 1 || cfg.MinSamples > cfg.WindowSize {
		return ProviderConcentrationDetector{}, &ValidationError{Reason: DropMalformed, Field: "min_samples"}
	}
	if !(cfg.MinShare > 0 && cfg.MinShare <= 1) {
		return ProviderConcentrationDetector{}, &ValidationError{Reason: DropMalformed, Field: "min_share"}
	}
	return ProviderConcentrationDetector{config: cfg}, nil
}

// Detect evaluates up to WindowSize newest dispatches and returns at most one finding.
func (d ProviderConcentrationDetector) Detect(input ProviderConcentrationInput) (*ProviderConcentrationEvidence, DetectorAbstention) {
	if d.config.WindowSize == 0 {
		return nil, AbstainInvalidConfig
	}
	if input.Truncated || len(input.Dispatches) > MaxDetectorEvents {
		return nil, AbstainTruncated
	}
	if len(input.Dispatches) < d.config.MinSamples {
		return nil, AbstainInsufficient
	}
	if reason := d.dispatchAbstention(input.Dispatches); reason != "" {
		return nil, reason
	}
	samples := min(len(input.Dispatches), d.config.WindowSize)
	label, count := d.topDispatchLabel(input.Dispatches[len(input.Dispatches)-samples:])
	share := float64(count) / float64(samples)
	if share < d.config.MinShare {
		return nil, ""
	}
	// Copy the label so a short substring cannot keep a larger producer buffer alive.
	return &ProviderConcentrationEvidence{
		Finding: Finding{Kind: KindProviderConcentration, Action: ActionFlag},
		Label:   DispatchLabel{Provider: strings.Clone(label.Provider), Model: strings.Clone(label.Model)},
		Count:   count, Samples: samples, Share: share,
	}, ""
}

var dispatchLabelPattern = regexp.MustCompile(`^[A-Za-z0-9._:/@-]+$`)

func validDispatchLabel(label string) bool {
	return len(label) <= MaxIDBytes && dispatchLabelPattern.MatchString(label)
}

func (d ProviderConcentrationDetector) dispatchAbstention(events []DispatchEvent) DetectorAbstention {
	var previous uint64
	for _, event := range events {
		if !validDispatchLabel(event.Label.Provider) {
			return AbstainInvalidEvent
		}
		if (d.config.GroupByModel || event.Label.Model != "") && !validDispatchLabel(event.Label.Model) {
			return AbstainInvalidEvent
		}
		if reason := sequenceAbstention(previous, event.Sequence); reason != "" {
			return reason
		}
		previous = event.Sequence
	}
	if sequenceHasGap(events[0].Sequence, previous, len(events)) {
		return AbstainTruncated
	}
	return ""
}

func (d ProviderConcentrationDetector) topDispatchLabel(window []DispatchEvent) (DispatchLabel, int) {
	counts := make(map[DispatchLabel]int, len(window))
	var top DispatchLabel
	var topCount int
	for _, event := range window {
		label := event.Label
		if !d.config.GroupByModel {
			label.Model = ""
		}
		counts[label]++
		count := counts[label]
		if count > topCount || (count == topCount && label.less(top)) {
			top, topCount = label, count
		}
	}
	return top, topCount
}

func (label DispatchLabel) less(other DispatchLabel) bool {
	if label.Provider != other.Provider {
		return label.Provider < other.Provider
	}
	return label.Model < other.Model
}
