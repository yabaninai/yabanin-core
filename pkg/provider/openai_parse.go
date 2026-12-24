package provider

import (
	"encoding/json"
	"math"
)

// openAIParseUsage validates usage shared by OpenAI-compatible adapters and SSE.
func openAIParseUsage(respBody []byte) Usage {
	var resp struct {
		Usage *openAIUsage `json:"usage"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return Usage{Source: UsageSourceNone}
	}
	return resp.Usage.toUsage()
}

type openAIUsage struct {
	PromptTokens         *int32          `json:"prompt_tokens"`
	CompletionTokens     *int32          `json:"completion_tokens"`
	TotalTokens          int64           `json:"total_tokens"`
	PromptTokensDetails  json.RawMessage `json:"prompt_tokens_details"`
	PromptCacheHitTokens json.RawMessage `json:"prompt_cache_hit_tokens"`
}

func (u *openAIUsage) toUsage() Usage {
	if u == nil || !validTokenCount(u.PromptTokens) || !validTokenCount(u.CompletionTokens) || u.TotalTokens < 0 {
		return Usage{Source: UsageSourceNone}
	}
	read, creation := u.cacheCounts()
	return Usage{PromptTokens: int64(*u.PromptTokens), CompletionTokens: int64(*u.CompletionTokens),
		TotalTokens: u.TotalTokens, CacheReadTokens: read, CacheCreationTokens: creation, Source: UsageSourceProvider}
}

// Optional cache details must not turn validated base counts into missing usage.
func (u *openAIUsage) cacheCounts() (read, creation int64) {
	var details *struct {
		CachedTokens        json.RawMessage `json:"cached_tokens"`
		CacheCreationTokens json.RawMessage `json:"cache_creation_input_tokens"`
	}
	if err := json.Unmarshal(u.PromptTokensDetails, &details); err == nil && details != nil {
		return optionalTokenCount(details.CachedTokens), optionalTokenCount(details.CacheCreationTokens)
	}
	if len(u.PromptTokensDetails) != 0 && string(u.PromptTokensDetails) != "null" {
		return 0, 0
	}
	return optionalTokenCount(u.PromptCacheHitTokens), 0
}

func optionalTokenCount(raw json.RawMessage) int64 {
	var count int32
	if err := json.Unmarshal(raw, &count); err == nil && count >= 0 {
		return int64(count)
	}
	return 0
}

// Request logs store each input and output count as a PostgreSQL integer.
func validTokenCount(count *int32) bool {
	return count != nil && *count >= 0
}

func foldedTokenUsage(input, output, read, creation int32, total int64) Usage {
	prompt := int64(input) + int64(read) + int64(creation)
	if input < 0 || read < 0 || creation < 0 || prompt > math.MaxInt32 {
		return Usage{Source: UsageSourceNone}
	}
	return withTokenTotal(Usage{PromptTokens: prompt, CompletionTokens: int64(output), TotalTokens: total,
		CacheReadTokens: int64(read), CacheCreationTokens: int64(creation), Source: UsageSourceProvider})
}

func withTokenTotal(u Usage) Usage {
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return u
}

func translatedTokenUsage(u Usage) map[string]any {
	out := map[string]any{"prompt_tokens": u.PromptTokens, "completion_tokens": u.CompletionTokens, "total_tokens": u.TotalTokens}
	if u.CacheReadTokens > 0 || u.CacheCreationTokens > 0 {
		details := map[string]any{}
		if u.CacheReadTokens > 0 {
			details["cached_tokens"] = u.CacheReadTokens
		}
		if u.CacheCreationTokens > 0 {
			details["cache_creation_input_tokens"] = u.CacheCreationTokens
		}
		out["prompt_tokens_details"] = details
	}
	return out
}
