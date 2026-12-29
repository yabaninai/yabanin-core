// Package runtimesignal records bounded, advisory observations for one replica.
package runtimesignal

import (
	"regexp"
	"time"
)

// MaxIDBytes, MaxActionBytes, and MaxFindings bound producer data in one event.
const (
	MaxIDBytes     = 128
	MaxActionBytes = 64
	MaxFindings    = 16
)

// Kind identifies a built-in signal source. Values index fixed store buckets.
type Kind uint8

// KindAgentLoop and the other built-in kinds identify separate store buckets.
const (
	KindAgentLoop Kind = iota + 1
	KindContextInflation
	KindProviderConcentration
	KindRetryPressure
	KindRecursionPressure
	kindLimit
)

// Action preserves the producer's raw spelling, including unknown values.
type Action string

// ActionDeny through ActionAllow are the recognized advisory action spellings.
const (
	ActionDeny     Action = "deny"
	ActionThrottle Action = "throttle"
	ActionMask     Action = "mask"
	ActionFlag     Action = "flag"
	ActionAllow    Action = "allow"
)

// Rank orders advisory observations only; it is not a pipeline verdict. An
// unrecognized spelling shares the deny rank, so a producer can never loosen a
// composed verdict.
func (a Action) Rank() int {
	switch a {
	case ActionAllow:
		return 0
	case ActionFlag:
		return 1
	case ActionMask:
		return 2
	case ActionThrottle:
		return 3
	default:
		return 4
	}
}

// Scope contains optional opaque identifiers, never credentials or payloads.
type Scope struct {
	OrgID     string
	SessionID string
	AgentID   string
	TaskID    string
}

// Metadata uses a caller-supplied logical request key unique within the replica.
// An empty key means request identity is unavailable, so replays cannot coalesce.
type Metadata struct {
	ReplicaID  string
	RequestKey string
	ObservedAt time.Time
	Scope      Scope
}

// Finding pairs a signal kind with its raw action. A zero AgentLoop means no detector evidence was supplied.
type Finding struct {
	Kind      Kind
	Action    Action
	AgentLoop LoopEvidence
}

// Signal is one finding with its request and replica metadata.
type Signal struct {
	Metadata
	Finding
}

// ReplayIdentity is comparable without encoding or normalizing its fields.
type ReplayIdentity struct {
	ReplicaID  string
	Kind       Kind
	RequestKey string
	Action     Action
}

// ReplayIdentity returns a deduplication key only when the request key is known.
func (s Signal) ReplayIdentity() (ReplayIdentity, bool) {
	if s.RequestKey == "" {
		return ReplayIdentity{}, false
	}
	return ReplayIdentity{ReplicaID: s.ReplicaID, Kind: s.Kind, RequestKey: s.RequestKey, Action: s.Action}, true
}

// DropReason classifies validation failures without exposing rejected values.
type DropReason string

// DropMalformed and DropOversized distinguish invalid fields from size violations.
const (
	DropMalformed DropReason = "malformed"
	DropOversized DropReason = "oversized"
)

// ValidationError omits rejected values so diagnostics do not echo input.
type ValidationError struct {
	Reason DropReason
	Field  string
}

func (e *ValidationError) Error() string {
	return "runtime signal: " + string(e.Reason) + " " + e.Field
}

var identifierPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)

func validateMetadata(m Metadata) error {
	if m.ObservedAt.IsZero() {
		return &ValidationError{Reason: DropMalformed, Field: "observed_at"}
	}
	if m.ReplicaID == "" {
		return &ValidationError{Reason: DropMalformed, Field: "replica_id"}
	}
	for _, id := range [...]struct{ field, value string }{
		{"replica_id", m.ReplicaID}, {"request_key", m.RequestKey}, {"org_id", m.Scope.OrgID},
		{"session_id", m.Scope.SessionID}, {"agent_id", m.Scope.AgentID}, {"task_id", m.Scope.TaskID},
	} {
		if len(id.value) > MaxIDBytes {
			return &ValidationError{Reason: DropOversized, Field: id.field}
		}
		if id.value != "" && !identifierPattern.MatchString(id.value) {
			return &ValidationError{Reason: DropMalformed, Field: id.field}
		}
	}
	return nil
}

func validateFinding(f Finding) error {
	if f.Kind == 0 || f.Kind >= kindLimit {
		return &ValidationError{Reason: DropMalformed, Field: "kind"}
	}
	if len(f.Action) > MaxActionBytes {
		return &ValidationError{Reason: DropOversized, Field: "action"}
	}
	if f.AgentLoop != (LoopEvidence{}) && (f.Kind != KindAgentLoop || !f.AgentLoop.valid()) {
		return &ValidationError{Reason: DropMalformed, Field: "agent_loop_evidence"}
	}
	return nil
}

// Validate checks a signal's metadata and finding without retaining either.
func Validate(s Signal) error {
	if err := validateMetadata(s.Metadata); err != nil {
		return err
	}
	return validateFinding(s.Finding)
}

// Event carries producer findings, not request content or detector state.
type Event struct {
	Metadata
	Findings []Finding
}

// Step is pure: it maps a complete event to shadow observations or a typed drop.
func Step(e Event) ([]Signal, error) {
	if len(e.Findings) > MaxFindings {
		return nil, &ValidationError{Reason: DropOversized, Field: "findings"}
	}
	if err := validateMetadata(e.Metadata); err != nil {
		return nil, err
	}
	if len(e.Findings) == 0 {
		return nil, nil
	}
	signals := make([]Signal, len(e.Findings))
	for i, finding := range e.Findings {
		if err := validateFinding(finding); err != nil {
			return nil, err
		}
		signals[i] = Signal{Metadata: e.Metadata, Finding: finding}
	}
	return signals, nil
}
