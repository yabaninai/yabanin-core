package attemptmeta

import (
	"cmp"
	"errors"
	"regexp"
	"slices"
)

// MaxRequestAttempts is the number of dispatch ordinals one capture retains.
const MaxRequestAttempts = 256

var errAttemptMetadata = errors.New("invalid attempt metadata")
var attemptTarget = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

// AttemptRecord contains configured target names, not endpoint addresses or error messages.
// Ordinal is assigned at dispatch; clocks are offsets from the logical request's start.
type AttemptRecord struct {
	Ordinal        int    `json:"ordinal"`
	Hop            int    `json:"hop"`
	Pass           int    `json:"pass"`
	CandidateID    string `json:"candidate_id"`
	Provider       string `json:"provider"`
	ModelRequested string `json:"model_requested"`
	Outcome        string `json:"outcome"`
	NoSend         bool   `json:"no_send"`
	Status         *int   `json:"http_status"`
	Termination    string `json:"termination"`
	ErrorClass     string `json:"error_class"`
	StartMS        *int64 `json:"start_ms"`
	FirstByteMS    *int64 `json:"first_byte_ms"`
	EndMS          *int64 `json:"end_ms"`
}

// AttemptCapture is the bounded per-request record of dispatched attempts.
// Dispatched counts all dispatches, including those beyond the retention cap.
// Records contains only retained ordinals; an explicitly witnessed zero can be complete.
type AttemptCapture struct {
	Dispatched        int             `json:"dispatched"`
	LifecycleComplete bool            `json:"lifecycle_complete"`
	Records           []AttemptRecord `json:"records"`
}

// ValidTarget reports whether a dispatch target label is well formed.
func ValidTarget(name string) bool { return len(name) <= 128 && attemptTarget.MatchString(name) }

// Shape orders the retained records and reports the coverage class.
func (c AttemptCapture) Shape() ([]AttemptRecord, string, error) {
	if c.Dispatched < 0 || len(c.Records) > MaxRequestAttempts {
		return nil, "", errAttemptMetadata
	}
	rows := slices.Clone(c.Records)
	slices.SortFunc(rows, func(a, b AttemptRecord) int { return cmp.Compare(a.Ordinal, b.Ordinal) })
	complete := c.LifecycleComplete && len(rows) == c.Dispatched
	prev := 0
	for i := range rows {
		r := &rows[i]
		if r.Ordinal <= prev || !r.valid(min(c.Dispatched, MaxRequestAttempts)) {
			return nil, "", errAttemptMetadata
		}
		prev = r.Ordinal
		r.normalizeClocks()
		if r.EndMS == nil || r.Termination == "unknown" {
			complete = false
		}
	}
	if complete {
		return rows, "complete", nil
	}
	return rows, "partial", nil
}

func (r AttemptRecord) valid(maxOrdinal int) bool {
	if r.Ordinal > maxOrdinal || r.Hop < 1 || r.Pass < 1 || !attemptTarget.MatchString(r.CandidateID) || !attemptTarget.MatchString(r.Provider) || !attemptTarget.MatchString(r.ModelRequested) {
		return false
	}
	if !slices.Contains([]string{"unknown", "completed", "client_cancel", "upstream_error", "idle_timeout", "policy_denied", "hedge_lost"}, r.Termination) {
		return false
	}
	if !slices.Contains([]string{"", "transport", "upstream", "timeout", "canceled", "policy", "retry_suppressed_executed_outcome", "retry_suppressed_unknown_outcome"}, r.ErrorClass) {
		return false
	}
	return r.validOutcome()
}

func (r AttemptRecord) validOutcome() bool {
	if !slices.Contains([]string{"executed", "unknown", "not_executed"}, r.Outcome) || r.NoSend != (r.Outcome == "not_executed") {
		return false
	}
	return r.Status == nil || (r.Outcome == "executed" && *r.Status >= 100 && *r.Status <= 599)
}

func (r *AttemptRecord) normalizeClocks() {
	for _, p := range []**int64{&r.StartMS, &r.EndMS, &r.FirstByteMS} {
		if *p != nil && **p <= 0 {
			*p = nil
		}
	}
	if later(r.StartMS, r.EndMS) || later(r.StartMS, r.FirstByteMS) || later(r.FirstByteMS, r.EndMS) {
		r.StartMS, r.EndMS, r.FirstByteMS = nil, nil, nil
	}
}

func later(a, b *int64) bool { return a != nil && b != nil && *a > *b }
