package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

func fuzzSeedPolicyPositiveEditSeed(f *fuzzSeedRegistrar) {
	f.Add(byte(0), "before", "after", "leave this")
	f.Add(byte(1), "before", "after", "untouched")
	f.Add(byte(2), "same", "ignored", "unchanged")
	f.Add(byte(0), "quote\"\n", "世界\\", "<keep>")
	f.Add(byte(1), "", "new\x00text", "other")
	f.Add(byte(0), "same plain", "same plain", "plain untouched")
	f.Add(byte(1), "same compressed", "same compressed", "compressed untouched")
	f.Fuzz(func(t *testing.T, mode byte, original, edited, untouched string) {
		t.Helper()
		original = strings.ToValidUTF8(original, "\ufffd")
		edited = strings.ToValidUTF8(edited, "\ufffd")
		untouched = strings.ToValidUTF8(untouched, "\ufffd")
		if mode%3 == 2 {
			edited = original
		}

		quote := func(s string) string {
			b, err := json.Marshal(s)
			require.NoError(t, err)
			return string(b)
		}
		const plain = `{"model":"m","vendor":9007199254740993,"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function"}]},{"role":"user","content":%s},{"role":"user","content":%s}]}`
		const compressed = `{"model":"m","vendor":9007199254740993,"messages":[{"role":"assistant","content":null,"tool_calls":[]},{"role":"tool","tool_call_id":"call_2","content":[{"cache_control":{"type":"ephemeral","ttl":"1h"},"text":%s,"type":"text"}]},{"role":"user","content":%s}]}`
		template, role := plain, "user"
		if mode%3 == 1 {
			template, role = compressed, "tool"
		}
		body := fmt.Sprintf(template, quote(original), quote(untouched))
		want := fmt.Sprintf(template, quote(edited), quote(untouched))
		before := []pipeline.Message{{Role: "assistant"}, {Role: role, Content: original}, {Role: "user", Content: untouched}}
		after := []pipeline.Message{{Role: "assistant"}, {Role: role, Content: edited}, {Role: "user", Content: untouched}}
		got, err := mergePolicyMessageContent([]byte(body), before, after)
		require.NoError(t, err)
		require.JSONEq(t, want, string(got))
		require.True(t, hasExactVendorToken(got))
		if original == edited {
			require.Equal(t, body, string(got))
		}
	})
}

func hasExactVendorToken(body []byte) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return false
	}
	return bytes.Equal(fields["vendor"], []byte("9007199254740993"))
}

func TestPolicyPositiveEditRejectsDecimalVendorToken(t *testing.T) {
	const decimalVendor = `{"vendor":9007199254740993.0}`
	require.False(t, hasExactVendorToken([]byte(decimalVendor)))
}
