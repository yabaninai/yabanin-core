package provider

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProviderUsageValidationJSON(t *testing.T) {
	for _, wire := range []struct {
		name, envelope, member, input, output, optional string
		adapter                                         Provider
	}{
		{"openai", `"choices":[{"message":{"content":"usage canary"}}]`, "usage", "prompt_tokens", "completion_tokens", "total_tokens", OpenAI{}},
		{"anthropic", `"content":[{"type":"text","text":"usage canary"}]`, "usage", "input_tokens", "output_tokens", "cache_read_input_tokens", Anthropic{}},
		{"bedrock", `"output":{"message":{"role":"assistant","content":[{"text":"usage canary"}]}}`, "usage", "inputTokens", "outputTokens", "cacheReadInputTokens", &Bedrock{}},
		{"vertex", `"candidates":[{"content":{"role":"model","parts":[{"text":"usage canary"}]},"finishReason":"STOP"}]`, "usageMetadata", "promptTokenCount", "candidatesTokenCount", "cachedContentTokenCount", &Vertex{}},
	} {
		t.Run(wire.name, func(t *testing.T) {
			check := func(t *testing.T, usageMember string, want Usage) {
				t.Helper()
				body := []byte("{" + wire.envelope + usageMember + "}")
				translated, err := wire.adapter.TranslateResponse(body)
				require.NoError(t, err)
				require.Contains(t, string(translated), `"content":"usage canary"`)
				// The native upstream wire is the metering observation: the
				// full classification, MeteringInvalid included, is read off
				// it.
				native := wire.adapter.ParseUsage(body)
				require.Equal(t, want, native, "%s", body)
				// The translated wire must measure identically; a
				// translation that drops an unusable member may only differ
				// on MeteringInvalid.
				translatedUsage := wire.adapter.ParseUsage(translated)
				native.MeteringInvalid = false
				translatedUsage.MeteringInvalid = false
				require.Equal(t, native, translatedUsage, "%s", translated)
			}
			none := Usage{Source: UsageSourceNone}
			// A present-but-unusable member is a metering defect, not
			// absence: the unmeasured usage carries MeteringInvalid so the
			// gateway can separate the two on its metric.
			invalid := Usage{Source: UsageSourceNone, MeteringInvalid: true}
			t.Run("absent", func(t *testing.T) { check(t, "", none) })
			for _, row := range []struct{ name, value string }{
				{"null object", `null`},
				{"wrong object type", `[]`},
				{"missing output", fmt.Sprintf(`{%q:2}`, wire.input)},
				{"missing input", fmt.Sprintf(`{%q:2}`, wire.output)},
				{"null count", fmt.Sprintf(`{%q:null,%q:2}`, wire.input, wire.output)},
				{"fractional", fmt.Sprintf(`{%q:0.5,%q:2}`, wire.input, wire.output)},
				{"decimal integer", fmt.Sprintf(`{%q:1.0,%q:2}`, wire.input, wire.output)},
				{"exponent integer", fmt.Sprintf(`{%q:1e3,%q:2}`, wire.input, wire.output)},
				{"oversize", fmt.Sprintf(`{%q:2147483648,%q:2}`, wire.input, wire.output)},
				{"beyond int64", fmt.Sprintf(`{%q:9223372036854775808,%q:2}`, wire.input, wire.output)},
				{"wrong count type", fmt.Sprintf(`{%q:"1",%q:2}`, wire.input, wire.output)},
				{"oversize optional", fmt.Sprintf(`{%q:3,%q:2,%q:9223372036854775808}`, wire.input, wire.output, wire.optional)},
			} {
				t.Run(row.name, func(t *testing.T) { check(t, fmt.Sprintf(`,%q:%s`, wire.member, row.value), invalid) })
			}
			// A negative count is a hostile numeric value, not a malformed
			// shape: non-streaming responses mirror it verbatim with the
			// provider source so the terminal accounting gate refuses the
			// completion (N03-P6-T07). Streaming keeps the lenient clearing
			// rule (TestProviderUsageValidationStream).
			t.Run("negative", func(t *testing.T) {
				total := int64(2) // withComputedTotal folds 3 + (-1) outside the OpenAI parser
				if wire.name == "openai" {
					total = 0 // openAIParseUsage reports only a wire-reported total
				}
				check(t, fmt.Sprintf(`,%q:{%q:3,%q:-1}`, wire.member, wire.input, wire.output),
					Usage{Source: UsageSourceProvider, PromptTokens: 3, CompletionTokens: -1, TotalTokens: total})
			})
			t.Run("explicit zero", func(t *testing.T) {
				check(t, fmt.Sprintf(`,%q:{%q:0,%q:0}`, wire.member, wire.input, wire.output), Usage{Source: UsageSourceProvider})
			})
		})
	}
}

func TestProviderUsageValidationStream(t *testing.T) {
	for _, wire := range []struct {
		name, input, output, cache string
		frames                     func(*testing.T, string, string) []byte
	}{
		{"openai", "prompt_tokens", "completion_tokens", "prompt_cache_hit_tokens", openAIUsageFrames},
		{"anthropic", "input_tokens", "output_tokens", "cache_read_input_tokens", anthropicUsageFrames},
		{"bedrock", "inputTokens", "outputTokens", "cacheReadInputTokens", bedrockUsageFrames},
		{"vertex", "promptTokenCount", "candidatesTokenCount", "cachedContentTokenCount", vertexUsageFrames},
	} {
		t.Run(wire.name, func(t *testing.T) {
			full := fmt.Sprintf(`{%q:5,%q:2}`, wire.input, wire.output)
			input := fmt.Sprintf(`{%q:5}`, wire.input)
			output := fmt.Sprintf(`{%q:2}`, wire.output)
			for _, row := range []struct {
				name, first, last string
				wantIn, wantOut   int64
				measured          bool
			}{
				{"missing", "", "", 0, 0, false},
				{"missing output", "", input, 0, 0, false},
				{"split", input, output, 5, 2, true},
				{"explicit zero", "", fmt.Sprintf(`{%q:0,%q:0}`, wire.input, wire.output), 0, 0, true},
				{"ordinary frame preserves", full, "", 5, 2, true},
				{"last snapshot wins", full, fmt.Sprintf(`{%q:7,%q:3}`, wire.input, wire.output), 7, 3, true},
				{"partial zero replaces", input, fmt.Sprintf(`{%q:0,%q:0}`, wire.input, wire.output), 0, 0, true},
				{"partial last wins", input, fmt.Sprintf(`{%q:3,%q:1}`, wire.input, wire.output), 3, 1, true},
				{"empty object clears", full, `{}`, 0, 0, false},
				{"null clears", full, `null`, 0, 0, false},
				{"wrong object clears", full, `[]`, 0, 0, false},
				{"null count clears", full, fmt.Sprintf(`{%q:null}`, wire.output), 0, 0, false},
				{"fraction clears", full, fmt.Sprintf(`{%q:0.5}`, wire.output), 0, 0, false},
				{"negative", "", fmt.Sprintf(`{%q:5,%q:-1}`, wire.input, wire.output), 0, 0, false},
				{"oversize", "", fmt.Sprintf(`{%q:2147483648,%q:2}`, wire.input, wire.output), 0, 0, false},
				{"wrong type", "", fmt.Sprintf(`{%q:5,%q:"2"}`, wire.input, wire.output), 0, 0, false},
				{"oversize cache", "", fmt.Sprintf(`{%q:5,%q:2,%q:2147483648}`, wire.input, wire.output, wire.cache), 0, 0, false},
			} {
				if wire.name == "bedrock" && row.first == full {
					continue // Converse ends at the first complete metadata event.
				}
				t.Run(row.name, func(t *testing.T) {
					frames := wire.frames(t, row.first, row.last)
					h := NewStreamHandlerWithOptions(wire.name, "test", StreamOptions{RequestBytes: 16})
					got, out, err := h3HandleStream(t, h, frames)
					require.NoError(t, err)
					require.Contains(t, out.String(), `"content":"canary"`)
					require.Contains(t, out.String(), "data: [DONE]\n\n")
					memberSent := row.first != "" || row.last != ""
					checkStreamTokenSource(t, wire.name, got, row.measured, memberSent, row.wantIn, row.wantOut)
					if !row.measured && wire.name != "openai" {
						require.NotContains(t, out.String(), `"prompt_tokens"`)
					}
				})
			}
		})
	}
}

// TestStreamUsageSnapshotDropsStaleCache pins the documented snapshot rule
// (docs/providers.md): on a complete-snapshot wire (OpenAI-compatible,
// Vertex) a later update that re-reports both primary counts is authoritative
// for the cache counters too, so a cache count observed before the snapshot
// cannot survive an update that omits it.
func TestStreamUsageSnapshotDropsStaleCache(t *testing.T) {
	for _, wire := range []struct {
		name, input, output, cache string
		frames                     func(*testing.T, string, string) []byte
	}{
		{"openai", "prompt_tokens", "completion_tokens", "prompt_cache_hit_tokens", openAIUsageFrames},
		{"vertex", "promptTokenCount", "candidatesTokenCount", "cachedContentTokenCount", vertexUsageFrames},
	} {
		t.Run(wire.name, func(t *testing.T) {
			first := fmt.Sprintf(`{%q:5,%q:2,%q:4}`, wire.input, wire.output, wire.cache)
			last := fmt.Sprintf(`{%q:7,%q:3}`, wire.input, wire.output)
			usage, out, err := h3HandleStream(t, NewStreamHandler(wire.name, "test"), wire.frames(t, first, last))
			require.NoError(t, err)
			require.Contains(t, out.String(), `"content":"canary"`)
			require.Contains(t, out.String(), "data: [DONE]\n\n")
			require.Equal(t, UsageSourceProvider, usage.Source)
			require.Equal(t, int64(7), usage.PromptTokens, "the complete snapshot re-reports every primary count")
			require.Equal(t, int64(3), usage.CompletionTokens)
			require.Equal(t, int64(0), usage.CacheReadTokens,
				"a complete snapshot is authoritative for the cache counters too: the cache read observed before the snapshot must not survive it")
		})
	}
}

// TestAnthropicStreamUsageCacheSurvivesZeroDelta pins the shared
// translated/native accumulator: message_start carries input and cache
// counts, message_delta carries the final output count and may repeat cache
// counts as explicit zeros. A cumulative cache count cannot legitimately
// drop to zero within one request, so the zero must not erase the observed
// cache reads.
func TestAnthropicStreamUsageCacheSurvivesZeroDelta(t *testing.T) {
	const start = `{"type":"message_start","message":{"id":"x","usage":` +
		`{"input_tokens":100,"output_tokens":1,"cache_read_input_tokens":50,"cache_creation_input_tokens":10}}}`
	const delta = `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":` +
		`{"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}`

	tr := NewAnthropicStreamTranslator("test")
	tr.SetEmitUsage(true)
	for _, ev := range []struct{ kind, data string }{
		{"message_start", start},
		{"message_delta", delta},
	} {
		_, _, err := tr.Translate(ev.kind, ev.data)
		require.NoError(t, err)
	}
	stop, done, err := tr.Translate("message_stop", "{}")
	require.NoError(t, err)
	require.True(t, done)
	require.JSONEq(t, `{"id":"chatcmpl-x","object":"chat.completion.chunk","model":"test","choices":[],"usage":`+
		`{"prompt_tokens":160,"completion_tokens":20,"total_tokens":180,`+
		`"prompt_tokens_details":{"cached_tokens":50}}}`, stop)

	var native AnthropicStreamUsage
	native.NoteEvent("message_start", start)
	native.NoteEvent("message_delta", delta)
	require.Equal(t, Usage{
		PromptTokens: 160, CompletionTokens: 20, TotalTokens: 180,
		CacheReadTokens: 50, CacheCreationTokens: 10, Source: UsageSourceProvider,
	}, native.Usage())
}

func checkStreamTokenSource(t *testing.T, name string, got Usage, measured bool, memberSent bool, input, output int64) {
	t.Helper()
	if measured {
		require.Equal(t, UsageSourceProvider, got.Source)
		require.Equal(t, input, got.PromptTokens)
		require.Equal(t, output, got.CompletionTokens)
	} else if name == "openai" {
		require.Equal(t, Usage{PromptTokens: 4, CompletionTokens: 2, TotalTokens: 6, Source: UsageSourceEstimated}, got)
	} else {
		// A sent member that leaves the sample unmeasured is a metering
		// defect (MeteringInvalid); silence on the wire is absence.
		require.Equal(t, Usage{Source: UsageSourceNone, MeteringInvalid: memberSent}, got)
	}
}

func usageMember(key, raw string) string {
	if raw == "" {
		return ""
	}
	return fmt.Sprintf(`,%q:%s`, key, raw)
}

func openAIUsageFrames(_ *testing.T, first, last string) []byte {
	return []byte(`data: {"choices":[{"delta":{"content":"canary"}}]` + usageMember("usage", first) + "}\n\n" +
		`data: {"choices":[]` + usageMember("usage", last) + "}\n\ndata: [DONE]\n\n")
}

func anthropicUsageFrames(_ *testing.T, first, last string) []byte {
	return []byte("event: message_start\ndata: " + `{"message":{"id":"x"` + usageMember("usage", first) + "}}\n\n" +
		"event: content_block_delta\ndata: " + `{"index":0,"delta":{"type":"text_delta","text":"canary"}}` + "\n\n" +
		"event: message_delta\ndata: " + `{"delta":{"stop_reason":"end_turn"}` + usageMember("usage", last) + "}\n\n" +
		"event: message_stop\ndata: {}\n\n")
}

func bedrockUsageFrames(t *testing.T, first, last string) []byte {
	t.Helper()
	events := []h3BedrockEvent{
		{eventType: "contentBlockDelta", payload: `{"contentBlockIndex":0,"delta":{"text":"canary"}}`},
		{eventType: "messageStop", payload: `{"stopReason":"end_turn"}`},
	}
	if first != "" {
		events = append(events, h3BedrockEvent{eventType: "metadata", payload: `{"usage":` + first + `}`})
	}
	return h3BedrockFrames(t, append(events, h3BedrockEvent{eventType: "metadata", payload: `{"metrics":{}` + usageMember("usage", last) + `}`}))
}

func vertexUsageFrames(_ *testing.T, first, last string) []byte {
	return []byte(`data: {"candidates":[{"content":{"parts":[{"text":"canary"}]}}]` + usageMember("usageMetadata", first) + "}\n\n" +
		`data: {"candidates":[{"finishReason":"STOP"}]` + usageMember("usageMetadata", last) + "}\n\n")
}

func TestOpenAIUsageValidationCompactMalformedFinal(t *testing.T) {
	const frames = `data: {"choices":[{"delta":{"content":"canary"}}],"usage":{"prompt_tokens":8,"completion_tokens":6}}` + "\n\n" +
		`data:{"choices":[],"usage":{"prompt_tokens":0.5,"completion_tokens":2}}` + "\n\ndata: [DONE]\n\n"
	h := NewStreamHandlerWithOptions("openai", "test", StreamOptions{RequestBytes: 16, SuppressUsageOnlyChunk: true})
	usage, out, err := h3HandleStream(t, h, []byte(frames))
	require.NoError(t, err)
	require.Equal(t, frames, out.String())
	// The openai wire: unmeasured falls back to the byte estimate, which
	// discards the invalid/absent distinction upstream of the Usage.
	checkStreamTokenSource(t, "openai", usage, false, false, 0, 0)
}

// TestProviderUsageValidationHostileFold pins the non-streaming overflow
// rule on the wires that fold the cumulative cache counters into the input
// count: a cache count whose sum with the input count exceeds the signed
// 64-bit input range wraps negative and is mirrored verbatim (source stays
// provider) so the terminal accounting gate refuses the completion
// (N03-P6-T07). Wires without a cache fold keep the stored-range leniency
// for positive counts: no fold, no wrap, an unmeasured sample.
func TestProviderUsageValidationHostileFold(t *testing.T) {
	var maxRead int64 = math.MaxInt64
	wrapped := maxRead + 1000 // wraps: the mirrored input total
	want := Usage{
		PromptTokens: wrapped, CompletionTokens: 50, TotalTokens: wrapped + 50,
		CacheReadTokens: math.MaxInt64, Source: UsageSourceProvider,
	}
	t.Run("anthropic", func(t *testing.T) {
		body := []byte(`{"content":[{"type":"text","text":"usage canary"}],"usage":` +
			`{"input_tokens":1000,"output_tokens":50,"cache_read_input_tokens":9223372036854775807}}`)
		translated, err := Anthropic{}.TranslateResponse(body)
		require.NoError(t, err)
		for _, payload := range [][]byte{body, translated} {
			require.Equal(t, want, Anthropic{}.ParseUsage(payload), "%s", payload)
		}
	})
	t.Run("bedrock", func(t *testing.T) {
		body := []byte(`{"output":{"message":{"role":"assistant","content":[{"text":"usage canary"}]}},"usage":` +
			`{"inputTokens":1000,"outputTokens":50,"cacheReadInputTokens":9223372036854775807}}`)
		translated, err := (&Bedrock{}).TranslateResponse(body)
		require.NoError(t, err)
		for _, payload := range [][]byte{body, translated} {
			require.Equal(t, want, (&Bedrock{}).ParseUsage(payload), "%s", payload)
		}
	})
	t.Run("no fold keeps stored-range leniency", func(t *testing.T) {
		u := openAIParseUsage([]byte(`{"id":"x","usage":{"prompt_tokens":1000,"completion_tokens":50,` +
			`"total_tokens":1050,"prompt_tokens_details":{"cached_tokens":9223372036854775807}}}`))
		require.Equal(t, Usage{Source: UsageSourceNone, MeteringInvalid: true}, u,
			"without a cache fold there is no wrap: a positive count beyond the stored columns is unmeasured (and metered-but-invalid), not hostile")
	})
}

// TestUnmeasuredUsageSplitSeparatesInvalidFromAbsent pins the classification
// gateway_upstream_usage_unmeasured_total consumes: a usage member the
// upstream sent but that cannot price the request is MeteringInvalid, while
// silence on the wire is plain absence. The flag is sticky across the stream
// clearing rules and rides the error-exit usage too.
func TestUnmeasuredUsageSplitSeparatesInvalidFromAbsent(t *testing.T) {
	none := Usage{Source: UsageSourceNone}
	invalid := Usage{Source: UsageSourceNone, MeteringInvalid: true}
	t.Run("non-stream member states", func(t *testing.T) {
		for _, tc := range []struct {
			name, body string
			want       Usage
		}{
			{"absent member", `{"choices":[{"message":{"content":"x"}}]}`, none},
			{"null member", `{"choices":[],"usage":null}`, invalid},
			{"empty object", `{"choices":[],"usage":{}}`, invalid},
			{"malformed member", `{"choices":[],"usage":{"prompt_tokens":"x"}}`, invalid},
			{"measured", `{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2}}`,
				Usage{Source: UsageSourceProvider, PromptTokens: 3, CompletionTokens: 2}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				require.Equal(t, tc.want, openAIParseUsage([]byte(tc.body)))
			})
		}
	})
	t.Run("stream flag survives a hostile clear", func(t *testing.T) {
		var s tokenSample
		s.merge(decodeOpenAIUsage([]byte(`{"prompt_tokens":5,"completion_tokens":2}`)))
		s.merge(decodeOpenAIUsage([]byte(`{"prompt_tokens":-1,"completion_tokens":2}`)))
		got := s.usage()
		require.Equal(t, UsageSourceNone, got.Source)
		require.True(t, got.MeteringInvalid, "usage was seen; the cleared sample is a metering defect, not absence")
		s.merge(decodeOpenAIUsage([]byte(`{"prompt_tokens":7,"completion_tokens":3}`)))
		require.Equal(t, UsageSourceProvider, s.usage().Source, "fresh valid counts re-establish the measurement")
	})
	t.Run("error exit carries the split", func(t *testing.T) {
		var s tokenSample
		require.Equal(t, none, s.usageOnError(), "no member ever seen is absence")
		s.merge(decodeOpenAIUsage([]byte(`{}`)))
		require.Equal(t, invalid, s.usageOnError(), "an empty member is invalid history")
	})
}
