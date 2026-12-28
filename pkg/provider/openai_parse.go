package provider

import (
	"encoding/json"
	"errors"
)

type usageEnvelope struct {
	Usage json.RawMessage `json:"usage"`
}

type chatCachePolicy uint8

const (
	strictChatCache chatCachePolicy = iota
	legacyChatCache
)

func openAIParseUsage(body []byte) Usage {
	var envelope usageEnvelope
	if json.Unmarshal(body, &envelope) != nil {
		// A body that does not decode at all is an unmeasurable metering
		// observation, not evidence the endpoint omits usage.
		return Usage{Source: UsageSourceNone, MeteringInvalid: true}
	}
	// OpenAI-compatible JSON bodies have historically priced valid primary
	// counts without granting cache credit for malformed cache details.
	s, err := decodeChatUsage(envelope.Usage, legacyChatCache)
	if err != nil {
		return Usage{Source: UsageSourceNone, MeteringInvalid: len(envelope.Usage) > 0}
	}
	return s.usage()
}

func withDefaultChatTotal(raw json.RawMessage) Usage {
	s, err := decodeOpenAIUsage(raw)
	if err != nil {
		return Usage{Source: UsageSourceNone, MeteringInvalid: len(raw) > 0}
	}
	u := s.usage()
	if !s.total.seen {
		u = withComputedTotal(u)
	}
	return u
}

func parseChatTokenUsage(raw json.RawMessage) Usage {
	s, err := decodeOpenAIUsage(raw)
	if err != nil {
		return Usage{Source: UsageSourceNone, MeteringInvalid: len(raw) > 0}
	}
	return s.usage()
}

func decodeOpenAIUsage(raw json.RawMessage) (tokenSample, error) {
	return decodeChatUsage(raw, strictChatCache)
}

func decodeChatUsage(raw json.RawMessage, cachePolicy chatCachePolicy) (tokenSample, error) {
	var u struct {
		Input      tokenCount      `json:"prompt_tokens"`
		Output     tokenCount      `json:"completion_tokens"`
		Total      tokenCount      `json:"total_tokens"`
		Details    json.RawMessage `json:"prompt_tokens_details"`
		LegacyRead json.RawMessage `json:"prompt_cache_hit_tokens"`
	}
	if err := json.Unmarshal(raw, &u); err != nil {
		// A malformed member was still present: invalid, not absent.
		return tokenSample{memberSeen: len(raw) > 0}, err
	}
	s := tokenSample{input: u.Input, output: u.Output, total: u.Total, memberSeen: len(raw) > 0}
	var err error
	s.read, s.creation, err = decodeChatCache(u.Details, u.LegacyRead)
	// A wrong-typed optional cache detail must not void valid primary counts:
	// non-streaming bodies are priced from the measured fields with no cache
	// credit, whatever wrong type the detail carries.
	var typeErr *json.UnmarshalTypeError
	if cachePolicy == legacyChatCache && errors.As(err, &typeErr) {
		return s, nil
	}
	return s, err
}

func decodeChatCache(details, legacy json.RawMessage) (read, creation tokenCount, err error) {
	// An explicit details object takes precedence over the legacy DeepSeek count.
	if len(details) != 0 && string(details) != "null" {
		var d struct {
			Read     tokenCount `json:"cached_tokens"`
			Creation tokenCount `json:"cache_creation_input_tokens"`
		}
		if err = json.Unmarshal(details, &d); err != nil {
			return tokenCount{}, tokenCount{}, err
		}
		return d.Read, d.Creation, nil
	}
	if len(legacy) != 0 {
		err = json.Unmarshal(legacy, &read)
	}
	return read, creation, err
}

func parseOpenAIChunkUsage(line []byte, sample *tokenSample, acceptSnapshot bool) {
	if !startsWith(line, "data: ") || isDoneDataLine(line) {
		return
	}
	var chunk usageEnvelope
	if json.Unmarshal(line[len("data: "):], &chunk) == nil && len(chunk.Usage) != 0 {
		next, err := decodeOpenAIUsage(chunk.Usage)
		// Compact usage-only chunks cannot establish a measurement, but bad
		// metering still invalidates a previously reported sample.
		if acceptSnapshot || badMetering(next, err) {
			sample.mergeSnapshot(next, err)
		}
	}
}
