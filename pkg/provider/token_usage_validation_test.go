package provider

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTokenUsageValidation(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parse func([]byte) Usage
		shape string
	}{
		{"openai", openAIParseUsage, `{"usage":{"prompt_tokens":%s,"completion_tokens":7}}`},
		{"anthropic", Anthropic{}.ParseUsage, `{"usage":{"input_tokens":%s,"output_tokens":7}}`},
		{"bedrock", bedrockParseUsage, `{"usage":{"inputTokens":%s,"outputTokens":7}}`},
		{"vertex", (*Vertex)(nil).ParseUsage, `{"usageMetadata":{"promptTokenCount":%s,"candidatesTokenCount":7}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertTokenCountValidation(t, tc.parse, tc.shape)
		})
	}
}

func assertTokenCountValidation(t *testing.T, parse func([]byte) Usage, shape string) {
	t.Helper()
	for _, count := range []string{"1.5", "null", `"1"`, "-1", "2147483648"} {
		got := parse([]byte(fmt.Sprintf(shape, count)))
		require.Equal(t, Usage{Source: UsageSourceNone}, got, "input %s", count)
	}
	got := parse([]byte(fmt.Sprintf(shape, "0")))
	require.Equal(t, UsageSourceProvider, got.Source)
	require.Zero(t, got.PromptTokens)
	require.EqualValues(t, 7, got.CompletionTokens)
}

func TestTokenUsageValidationMissingCounts(t *testing.T) {
	for _, raw := range []string{
		`{"usage":{"completion_tokens":7}}`,
		`{"usage":{"prompt_tokens":0}}`,
	} {
		require.Equal(t, Usage{Source: UsageSourceNone}, openAIParseUsage([]byte(raw)))
	}
	got := openAIParseUsage([]byte(`{"usage":{"prompt_tokens":2147483647,"completion_tokens":2147483647,"total_tokens":4294967294}}`))
	require.Equal(t, UsageSourceProvider, got.Source)
	require.EqualValues(t, 4294967294, got.TotalTokens)
}

func TestTokenUsageValidationAnthropicStream(t *testing.T) {
	const start = `{"message":{"usage":{"input_tokens":10,"output_tokens":0}}}`
	tr := NewAnthropicStreamTranslator("claude")
	tr.SetEmitUsage(true)
	_, _, err := tr.Translate("message_start", start)
	require.NoError(t, err)
	_, _, err = tr.Translate("message_delta", `{"usage":{"output_tokens":1.5}}`)
	require.NoError(t, err)
	chunk, done, err := tr.Translate("message_stop", `{}`)
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, Usage{Source: UsageSourceNone}, tr.usage.toUsage())
	require.Equal(t, Usage{Source: UsageSourceNone}, openAIParseUsage([]byte(chunk)))
}
