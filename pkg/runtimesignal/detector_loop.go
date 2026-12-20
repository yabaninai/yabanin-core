package runtimesignal

import (
	"slices"
	"time"
)

const (
	// MaxLoopSteps caps both the input inspected and the scratch space used.
	MaxLoopSteps   = 256
	minLoopWindow  = time.Millisecond
	maxLoopWindow  = 5 * time.Minute
	maxLoopReorder = time.Second
)

// LoopConfig requires an explicit threshold and window. Zero ReorderWithin disallows backward timestamps.
type LoopConfig struct {
	Threshold     int
	Window        time.Duration
	ReorderWithin time.Duration
}

// StepOutcome classifies the result of a step attempt, regardless of whether it made progress.
type StepOutcome uint8

const (
	// StepSucceeded marks a step event whose outcome class is success.
	StepSucceeded StepOutcome = iota + 1
	// StepFailed marks a step event whose outcome class is failure.
	StepFailed
	// StepCanceled marks a step event canceled before completion.
	StepCanceled
)

// LoopStep identifies one attempt. Identity must be an opaque token, not raw arguments.
type LoopStep struct {
	Identity string
	At       time.Time
	Outcome  StepOutcome
}

// LoopStream contains arrival-ordered steps for one logical request or agent episode.
// RequestKey must identify that stream uniquely in the replica and be stable across replays.
type LoopStream struct {
	Metadata
	Steps     []LoopStep
	Truncated bool
}

// LoopReason distinguishes a hit, a completed evaluation below threshold, and abstention.
type LoopReason uint8

// Values: LoopThresholdReached and LoopBelowThreshold are completed evaluations;
// LoopEmptyStream, LoopTruncated, LoopTooManySteps, LoopMissingRequestKey,
// LoopInvalidStepIdentity, LoopMissingTimestamp, LoopOutOfOrder and
// LoopUnsupportedOutcome are abstentions.
const (
	// LoopThresholdReached is the reason emitted when identical steps repeat too often.
	LoopThresholdReached LoopReason = iota + 1
	// LoopBelowThreshold is emitted when repetition stays within the threshold.
	LoopBelowThreshold
	// LoopEmptyStream is emitted when no usable step event was supplied.
	LoopEmptyStream
	// LoopTruncated is emitted when the stream was cut before its end.
	LoopTruncated
	LoopTooManySteps
	LoopMissingRequestKey
	LoopInvalidStepIdentity
	LoopMissingTimestamp
	LoopOutOfOrder
	LoopUnsupportedOutcome
)

// LoopEvidence records the peak count for one identity without retaining the identity itself.
type LoopEvidence struct {
	Reason    LoopReason
	Count     int
	Threshold int
	Window    time.Duration
}

func (e LoopEvidence) valid() bool {
	return e.Reason == LoopThresholdReached && e.Threshold >= 2 && e.Count >= e.Threshold &&
		e.Count <= MaxLoopSteps && e.Window >= minLoopWindow && e.Window <= maxLoopWindow
}

// LoopResult carries an event for Step or Store.Observe; only LoopThresholdReached adds a finding.
type LoopResult struct {
	Reason LoopReason
	Event  Event
}

// DetectAgentLoop evaluates a complete stream without mutating it or consulting a clock.
func DetectAgentLoop(cfg LoopConfig, stream LoopStream) (LoopResult, error) {
	if err := cfg.validate(); err != nil {
		return LoopResult{}, err
	}
	if err := validateMetadata(stream.Metadata); err != nil {
		return LoopResult{}, err
	}
	result := LoopResult{Event: Event{Metadata: stream.Metadata}}
	switch {
	case stream.Truncated:
		result.Reason = LoopTruncated
	case len(stream.Steps) > MaxLoopSteps:
		result.Reason = LoopTooManySteps
	case stream.RequestKey == "":
		result.Reason = LoopMissingRequestKey
	case len(stream.Steps) == 0:
		result.Reason = LoopEmptyStream
	default:
		result.Reason, result.Event.Findings = detectLoopFinding(cfg, stream.Steps)
	}
	return result, nil
}

func (c LoopConfig) validate() error {
	switch {
	case c.Threshold < 2 || c.Threshold > MaxLoopSteps:
		return &ValidationError{Reason: DropMalformed, Field: "loop_threshold"}
	case c.Window < minLoopWindow || c.Window > maxLoopWindow:
		return &ValidationError{Reason: DropMalformed, Field: "loop_window"}
	case c.ReorderWithin < 0 || c.ReorderWithin > min(c.Window, maxLoopReorder):
		return &ValidationError{Reason: DropMalformed, Field: "loop_reorder_within"}
	}
	return nil
}

func detectLoopFinding(cfg LoopConfig, input []LoopStep) (LoopReason, []Finding) {
	steps := slices.Clone(input)
	if reason := normalizeLoopSteps(steps, cfg.ReorderWithin); reason != 0 {
		return reason, nil
	}
	slices.SortFunc(steps, func(a, b LoopStep) int { return a.At.Compare(b.At) })
	count := peakLoopCount(steps, cfg.Window)
	if count < cfg.Threshold {
		return LoopBelowThreshold, nil
	}
	return LoopThresholdReached, []Finding{{
		Kind: KindAgentLoop, Action: ActionFlag,
		AgentLoop: LoopEvidence{Reason: LoopThresholdReached, Count: count, Threshold: cfg.Threshold, Window: cfg.Window},
	}}
}

func normalizeLoopSteps(steps []LoopStep, tolerance time.Duration) LoopReason {
	latest := steps[0].At.Round(0)
	for i := range steps {
		step := &steps[i]
		switch {
		case len(step.Identity) > MaxIDBytes || !identifierPattern.MatchString(step.Identity):
			return LoopInvalidStepIdentity
		case step.At.IsZero():
			return LoopMissingTimestamp
		case step.Outcome < StepSucceeded || step.Outcome > StepCanceled:
			return LoopUnsupportedOutcome
		}
		// Compare producer wall times even when only some events came from a local monotonic clock.
		step.At = step.At.Round(0)
		if latest.Sub(step.At) > tolerance {
			return LoopOutOfOrder
		}
		if step.At.After(latest) {
			latest = step.At
		}
	}
	return 0
}

func peakLoopCount(steps []LoopStep, window time.Duration) int {
	counts := make(map[string]int)
	first, peak := 0, 0
	for _, step := range steps {
		for step.At.Sub(steps[first].At) > window {
			counts[steps[first].Identity]--
			first++
		}
		counts[step.Identity]++
		peak = max(peak, counts[step.Identity])
	}
	return peak
}
