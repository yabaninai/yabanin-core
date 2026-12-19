package runtimesignal

import "math"

// ContextInflationConfig sets the number of estimates and the inclusive last-to-first ratio.
type ContextInflationConfig struct {
	Steps    int
	MinRatio float64
}

// ContextStep carries a positive token estimate and a positive, session-local sequence.
type ContextStep struct {
	Sequence  uint64
	OrgID     string
	SessionID string
	Tokens    uint32
}

// ContextInflationInput contains contiguous steps for one logical session on one replica.
// Truncated marks missing data, not intentional removal of steps older than the window.
type ContextInflationInput struct {
	Steps     []ContextStep
	Truncated bool
}

// ContextInflationEvidence pairs a shadow finding with its window measurements.
type ContextInflationEvidence struct {
	Finding
	Steps       int
	FirstTokens uint32
	LastTokens  uint32
	Ratio       float64
}

// ContextInflationDetector does not retain observations between calls.
type ContextInflationDetector struct {
	config ContextInflationConfig
}

// NewContextInflationDetector validates and copies the detector settings.
func NewContextInflationDetector(cfg ContextInflationConfig) (ContextInflationDetector, error) {
	if cfg.Steps < 2 || cfg.Steps > MaxDetectorEvents {
		return ContextInflationDetector{}, &ValidationError{Reason: DropMalformed, Field: "steps"}
	}
	if !(cfg.MinRatio > 1) || math.IsInf(cfg.MinRatio, 1) {
		return ContextInflationDetector{}, &ValidationError{Reason: DropMalformed, Field: "min_ratio"}
	}
	return ContextInflationDetector{config: cfg}, nil
}

// Detect evaluates strictly growing estimates in the newest configured steps.
func (d ContextInflationDetector) Detect(input ContextInflationInput) (*ContextInflationEvidence, DetectorAbstention) {
	if d.config.Steps == 0 {
		return nil, AbstainInvalidConfig
	}
	if input.Truncated || len(input.Steps) > MaxDetectorEvents {
		return nil, AbstainTruncated
	}
	if len(input.Steps) < d.config.Steps {
		return nil, AbstainInsufficient
	}
	if reason := contextStepsAbstention(input.Steps); reason != "" {
		return nil, reason
	}
	window := input.Steps[len(input.Steps)-d.config.Steps:]
	for i := 1; i < len(window); i++ {
		if window[i].Tokens <= window[i-1].Tokens {
			return nil, ""
		}
	}
	first, last := window[0].Tokens, window[len(window)-1].Tokens
	ratio := float64(last) / float64(first)
	if ratio < d.config.MinRatio {
		return nil, ""
	}
	return &ContextInflationEvidence{
		Finding: Finding{Kind: KindContextInflation, Action: ActionFlag},
		Steps:   len(window), FirstTokens: first, LastTokens: last, Ratio: ratio,
	}, ""
}

func contextStepsAbstention(steps []ContextStep) DetectorAbstention {
	first := steps[0]
	if !validDetectorID(first.SessionID) || (first.OrgID != "" && !validDetectorID(first.OrgID)) {
		return AbstainInvalidEvent
	}
	var previous uint64
	for _, step := range steps {
		if step.Tokens == 0 || step.OrgID != first.OrgID || step.SessionID != first.SessionID {
			return AbstainInvalidEvent
		}
		if reason := sequenceAbstention(previous, step.Sequence); reason != "" {
			return reason
		}
		previous = step.Sequence
	}
	if sequenceHasGap(first.Sequence, previous, len(steps)) {
		return AbstainTruncated
	}
	return ""
}
