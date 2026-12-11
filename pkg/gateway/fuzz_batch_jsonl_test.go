package cli

import (
	"fmt"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/batchstore"
	"github.com/stretchr/testify/require"
)

func fuzzSeedBatchJSONL(f *fuzzSeedRegistrar) {
	for scenario := range uint8(batchJSONLScenarioCount) {
		f.Add(scenario, uint64(42), uint8(2))
	}
	f.Fuzz(func(t *testing.T, scenario uint8, id uint64, leadingBlanks uint8) {
		t.Helper()
		customID := fmt.Sprintf("job-%d", id)
		body := fmt.Sprintf(`{"model":"m-%d","stream":false}`, id)
		valid := fmt.Sprintf(`{"custom_id":"%s","method":"post","url":" /v1/CHAT/COMPLETIONS ","body":%s}`, customID, body)
		blanks := int(leadingBlanks % 8)
		prefix := strings.Repeat(" \t\n", blanks)

		switch scenario % batchJSONLScenarioCount {
		case 0:
			lines, err := parseBatchJSONL([]byte(prefix + valid + "\n"))
			require.NoError(t, err)
			require.Len(t, lines, 1)
			require.Equal(t, customID, lines[0].CustomID)
			require.Equal(t, body, string(lines[0].RequestBody))
		case 1:
			lines, err := parseBatchJSONL([]byte(prefix))
			require.EqualError(t, err, "the batch file contains no request lines")
			require.Nil(t, lines)
		case 2:
			assertBatchJSONLCap(t, prefix)
		default:
			assertBatchJSONLRejection(t, scenario%batchJSONLScenarioCount-3, prefix, blanks+1)
		}
	})
}

const batchJSONLScenarioCount = 10

func assertBatchJSONLCap(t *testing.T, prefix string) {
	t.Helper()
	const lineCap = 1000
	var input strings.Builder
	input.WriteString(prefix)
	for i := range lineCap {
		input.WriteString(batchLine(i))
		input.WriteByte('\n')
	}
	lines, err := parseBatchJSONL([]byte(input.String()))
	require.NoError(t, err)
	require.Len(t, lines, lineCap)
	input.WriteString(batchLine(lineCap) + "\nnot JSON")
	lines, err = parseBatchJSONL([]byte(input.String()))
	require.ErrorIs(t, err, batchstore.ErrTooManyLines)
	require.Nil(t, lines)
}

func assertBatchJSONLRejection(t *testing.T, scenario uint8, prefix string, line int) {
	t.Helper()
	cases := [...]struct{ input, message string }{
		{`{`, "invalid JSON"},
		{`{"method":"POST","url":"/v1/chat/completions","body":{"model":"test"}}`, "custom_id is required"},
		{`{"custom_id":"c","method":"GET","url":"/v1/chat/completions","body":{"model":"test"}}`, "only POST requests are supported"},
		{`{"custom_id":"c","method":"POST","url":"/v1/embeddings","body":{"model":"test"}}`, "only /v1/chat/completions requests are supported"},
		{`{"custom_id":"c","method":"POST","url":"/v1/chat/completions","body":[]}`, "body must be a JSON object"},
		{`{"custom_id":"c","method":"POST","url":"/v1/chat/completions","body":{}}`, "body.model is required"},
		{`{"custom_id":"c","method":"POST","url":"/v1/chat/completions","body":{"model":"test","stream":true}}`, "streaming is not supported in batch requests"},
	}
	test := cases[scenario]
	lines, err := parseBatchJSONL([]byte(prefix + test.input))
	require.EqualError(t, err, fmt.Sprintf("line %d: %s", line, test.message))
	require.Nil(t, lines)
}
