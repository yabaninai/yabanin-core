package provider

import (
	"encoding/json"
	"errors"
	"math"
)

// tokenCount distinguishes an omitted member from an explicit zero. Null is
// invalid, even for an optional count; an omitted optional count is legal.
type tokenCount struct {
	value int64
	seen  bool
}

func (c *tokenCount) UnmarshalJSON(data []byte) error {
	var n *int64
	if err := json.Unmarshal(data, &n); err != nil {
		return err
	}
	if n == nil || *n < 0 {
		return errors.New("usage count must be a non-negative integer")
	}
	*c = tokenCount{value: *n, seen: true}
	return nil
}

type tokenSample struct {
	input, output, total, read, creation tokenCount
}

func (s tokenSample) fitsStorage() bool {
	// Totals are not persisted as request-log integers.
	return max(s.input.value, s.output.value, s.read.value, s.creation.value) <= math.MaxInt32
}

func (s tokenSample) usage() Usage {
	if !s.input.seen || !s.output.seen || !s.fitsStorage() {
		return Usage{Source: UsageSourceNone}
	}
	return Usage{
		PromptTokens: s.input.value, CompletionTokens: s.output.value, TotalTokens: s.total.value,
		CacheReadTokens: s.read.value, CacheCreationTokens: s.creation.value, Source: UsageSourceProvider,
	}
}

func (s tokenSample) foldedUsage() Usage {
	if !s.fitsStorage() {
		return Usage{Source: UsageSourceNone}
	}
	s.input.value += s.read.value + s.creation.value
	return s.usage()
}

func (s tokenSample) usageOnError() Usage {
	if s.empty() {
		return Usage{}
	}
	return withComputedTotal(s.usage())
}

func (s tokenSample) empty() bool { return s == (tokenSample{}) }

func (s *tokenSample) mergeSnapshot(next tokenSample, err error) {
	if next.input.seen && next.output.seen {
		*s = tokenSample{}
	}
	s.merge(next, err)
}

// merge keeps omitted fields from earlier fragments. A bad authoritative
// object clears the sample; only fresh valid counts can establish it again.
// Cache counters are cumulative within one request: a snapshot reporting zero
// must not erase a cache count already observed.
func (s *tokenSample) merge(next tokenSample, err error) {
	if err != nil || next.empty() || !next.fitsStorage() {
		*s = tokenSample{}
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
