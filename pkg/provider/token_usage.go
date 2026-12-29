package provider

import (
	"encoding/json"
	"errors"
	"math"
)

// tokenCount distinguishes an omitted member from an explicit zero. Null is
// invalid, even for an optional count; an omitted optional count is legal.
// A negative integer decodes with its value preserved: hostility is a
// property of the numeric value, classified by the sample, not a malformed
// JSON shape.
type tokenCount struct {
	value int64
	seen  bool
}

func (c *tokenCount) UnmarshalJSON(data []byte) error {
	var n *int64
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	if n == nil {
		return errors.New("usage count must be an integer, not null")
	}
	*c = tokenCount{value: *n, seen: true}
	return nil
}

// tokenSample is the running metering state of one request. memberSeen is
// sticky history: a usage member arrived at least once, even if a later bad
// update cleared the counts. It survives every clearing rule and is ignored
// by empty(), so an empty object still clears the sample.
type tokenSample struct {
	input, output, total, read, creation tokenCount
	memberSeen                           bool
}

func (s tokenSample) fitsStorage() bool {
	// Totals are not persisted as request-log integers.
	return max(s.input.value, s.output.value, s.read.value, s.creation.value) <= math.MaxInt32
}

// hostileCounts reports negative persisted counts. Hostility is a property
// of the numeric value: non-streaming responses mirror such values verbatim
// (source stays provider) so the terminal accounting gate refuses the
// completion, while stream updates only invalidate the running sample.
func (s tokenSample) hostileCounts() bool {
	return s.input.value < 0 || s.output.value < 0 || s.read.value < 0 || s.creation.value < 0
}

// negativeTotal reports a negative wire total. Totals are not persisted and
// never reach the bill, so a negative total only makes the sample
// unavailable instead of classifying the response hostile.
func (s tokenSample) negativeTotal() bool {
	return s.total.seen && s.total.value < 0
}

// badMetering reports an update the gateway cannot trust: a decode error, an
// empty object, a negative wire total, hostile numeric values, or any
// persisted count beyond the request-log columns.
func badMetering(next tokenSample, err error) bool {
	return err != nil || next.empty() || next.negativeTotal() || next.hostileCounts() || !next.fitsStorage()
}

func (s tokenSample) usage() Usage {
	// Hostile numeric values are never demoted to absent usage: mirroring
	// them verbatim lets the terminal accounting gate refuse the response.
	if s.hostileCounts() {
		return s.claimedUsage()
	}
	if !s.input.seen || !s.output.seen || s.negativeTotal() || !s.fitsStorage() {
		return Usage{Source: UsageSourceNone, MeteringInvalid: s.memberSeen}
	}
	return s.claimedUsage()
}

// claimedUsage reports the decoded counts exactly as they arrived.
func (s tokenSample) claimedUsage() Usage {
	return Usage{
		PromptTokens: s.input.value, CompletionTokens: s.output.value, TotalTokens: s.total.value,
		CacheReadTokens: s.read.value, CacheCreationTokens: s.creation.value, Source: UsageSourceProvider,
	}
}

// foldedUsage folds the cumulative cache counters into the input count with
// plain int64 arithmetic: a sum that exceeds the input range wraps negative
// and is mirrored verbatim as hostile, never clamped into a bill.
func (s tokenSample) foldedUsage() Usage {
	s.input.value += s.read.value + s.creation.value
	return s.usage()
}

// usageOnError reports the usage observed when an error ends the stream.
// An empty sample is not collapsed to a zero-valued Usage: an explicit
// "none" source keeps error exits on the same unmeasured-usage contract as
// streams that end cleanly without usage, so consumers never see an empty
// provenance string.
func (s tokenSample) usageOnError() Usage {
	if s.empty() {
		return Usage{Source: UsageSourceNone, MeteringInvalid: s.memberSeen}
	}
	return withComputedTotal(s.usage())
}

func (s tokenSample) empty() bool {
	// memberSeen is history, not a count: an empty usage object must still
	// count as bad metering, so it must not make the sample non-empty.
	s.memberSeen = false
	return s == (tokenSample{})
}

func (s *tokenSample) mergeSnapshot(next tokenSample, err error) {
	if next.input.seen && next.output.seen {
		*s = tokenSample{memberSeen: s.memberSeen}
	}
	s.merge(next, err)
}

// merge keeps omitted fields from earlier fragments. A bad authoritative
// object clears the sample; only fresh valid counts can establish it again.
// Hostile numeric values count as bad metering: a stream never bills or
// relays a negative count, it only loses the measurement. Cache counters
// are cumulative within one request: a snapshot reporting zero must not
// erase a cache count already observed.
func (s *tokenSample) merge(next tokenSample, err error) {
	if next.memberSeen {
		s.memberSeen = true
	}
	if badMetering(next, err) {
		*s = tokenSample{memberSeen: s.memberSeen}
		return
	}
	for _, pair := range []struct {
		dst        *tokenCount
		src        tokenCount
		cumulative bool
	}{
		{&s.input, next.input, false}, {&s.output, next.output, false}, {&s.total, next.total, false},
		{&s.read, next.read, true}, {&s.creation, next.creation, true},
	} {
		if pair.src.seen && (!pair.cumulative || pair.src.value != 0) {
			*pair.dst = pair.src
		}
	}
}

func withComputedTotal(u Usage) Usage {
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return u
}

func chatTokenUsage(u Usage) map[string]any {
	out := map[string]any{
		"prompt_tokens": u.PromptTokens, "completion_tokens": u.CompletionTokens, "total_tokens": u.TotalTokens,
	}
	details := map[string]any{}
	if u.CacheReadTokens > 0 {
		details["cached_tokens"] = u.CacheReadTokens
	}
	if u.CacheCreationTokens > 0 {
		details["cache_creation_input_tokens"] = u.CacheCreationTokens
	}
	if len(details) > 0 {
		out["prompt_tokens_details"] = details
	}
	return out
}

func addChatTokenUsage(envelope map[string]any, u Usage) {
	if u.Source == UsageSourceProvider {
		envelope["usage"] = chatTokenUsage(u)
	}
}
