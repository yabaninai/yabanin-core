package cli

import (
	"encoding/json"
	"testing"

	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

func fuzzSeedPolicyStrictWireObject(f *fuzzSeedRegistrar) {
	for _, input := range []string{"", "badge-123", "\"} , \"type\":\"other", "\u0000"} {
		f.Add(input, false)
		f.Add(input, true)
	}
	f.Fuzz(func(t *testing.T, input string, duplicate bool) {
		t.Helper()
		encoded, err := json.Marshal(input)
		require.NoError(t, err)
		raw := `{"type":` + string(encoded)
		if duplicate {
			raw += `,"type":"ephemeral"`
		}
		raw += `}`
		object, ok := strictWireObject(json.RawMessage(raw), []string{"type"})
		if duplicate {
			require.False(t, ok)
			require.Nil(t, object)
			return
		}
		require.True(t, ok)
		require.Len(t, object, 1)
		var got string
		require.NoError(t, json.Unmarshal(object["type"], &got))
		require.Equal(t, string([]rune(input)), got)
	})
}

func fuzzSeedPolicyStrictWireObjectRejectsMalformedInput(f *fuzzSeedRegistrar) {
	for scenario := range uint8(4) {
		f.Add(scenario, "text")
	}
	f.Fuzz(func(t *testing.T, scenario uint8, input string) {
		t.Helper()
		encoded, err := json.Marshal(input[:min(len(input), 256)])
		require.NoError(t, err)
		value := string(encoded)
		cases := [...]string{
			`[` + value + `]`,
			`{"type":` + value + `} {}`,
			`{"type":` + value + `, true:"unexpected"}`,
			`{"type":[` + value + `,]}`,
		}
		object, ok := strictWireObject(json.RawMessage(cases[int(scenario)%len(cases)]), []string{"type"})
		require.False(t, ok)
		require.Nil(t, object)
	})
}

func fuzzSeedPolicyCompressBlockRejectsInvalidHint(f *fuzzSeedRegistrar) {
	f.Add(false, "text")
	f.Add(true, "text")
	f.Fuzz(func(t *testing.T, wrongType bool, input string) {
		t.Helper()
		encoded, err := json.Marshal(input[:min(len(input), 256)])
		require.NoError(t, err)
		hint := `{}`
		if wrongType {
			hint = `{"type":"persistent"}`
		}
		block := `[{"type":"text","text":` + string(encoded) + `,"cache_control":` + hint + `}]`
		got, ok := compressTextBlock(json.RawMessage(block))
		require.False(t, ok)
		require.Nil(t, got)
	})
}

func TestPolicyWireHintValidation(t *testing.T) {
	for _, raw := range []string{
		`{"type":"ephemeral"}`, `{"type":"ephemeral","ttl":"5m"}`,
		`{"type":"ephemeral","ttl":"1h"}`,
	} {
		t.Run(raw, func(t *testing.T) {
			require.True(t, compressorCacheHintValid(json.RawMessage(raw)))
		})
	}
	for _, raw := range []string{
		`null`, `[]`, `{"type":"ephemeral","type":"ephemeral"}`,
		`{"type":"ephemeral","TTL":"5m"}`, `{"type":"ephemeral","ttl":"2h"}`,
		`{"type":"ephemeral","extra":true}`, `{"type":"ephemeral"} {}`, `{"type":`,
	} {
		t.Run(raw, func(t *testing.T) {
			require.False(t, compressorCacheHintValid(json.RawMessage(raw)))
		})
	}
}

func TestPolicyWireErrorSeedRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "ambiguous projection invalid JSON", body: `{"messages":`},
		{name: "ambiguous projection without messages", body: `{"other":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ambiguousProjection([]byte(tc.body))
			require.False(t, got)
		})
	}

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "missing closing brace", raw: `{"type":"ephemeral"`},
		{name: "malformed key", raw: `{"type" "ephemeral"}`},
		{name: "invalid key token", raw: `{"type":"ephemeral", true:"unexpected"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			object, ok := strictWireObject(json.RawMessage(tc.raw), []string{"type"})
			require.Nil(t, object)
			require.False(t, ok)
		})
	}
}

func fuzzSeedPolicyProjectionShape(f *fuzzSeedRegistrar) {
	f.Add(byte(0))
	f.Add(byte(1))
	f.Add(byte(2))
	f.Fuzz(func(t *testing.T, selector byte) {
		t.Helper()
		before := []pipeline.Message{{Role: "user", Content: "fixture"}}
		after := []pipeline.Message{{Role: "user", Content: "masked"}}
		want := "inconsistent message policy projection"
		switch selector % 3 {
		case 0:
			after = append(after, pipeline.Message{Role: "user", Content: "x"})
		case 1:
			after = nil
		case 2:
			after[0].Role = "assistant"
			want = "message no longer matches policy projection"
		}
		got, err := mergePolicyMessageContent([]byte(`{"messages":[{"role":"user","content":"fixture"}]}`), before, after)
		require.ErrorContains(t, err, want)
		require.Nil(t, got)
	})
}

func fuzzSeedPolicyMutatedWireRefusal(f *fuzzSeedRegistrar) {
	for i := byte(0); i < 5; i++ {
		f.Add(i)
	}
	f.Fuzz(func(t *testing.T, selector byte) {
		t.Helper()
		bodies := []string{
			`{"messages":[]}`,
			`not json`,
			`{"messages":[{"role":"user","content":"fixture"}],"Messages":[]}`,
			`{"messages":[{"role":"user","content":"fixture","Content":"clean"}]}`,
			`{"messages":[{"role":"assistant","content":"fixture"}]}`,
		}
		before := []pipeline.Message{{Role: "user", Content: "fixture"}}
		after := []pipeline.Message{{Role: "user", Content: "masked"}}
		got, err := mergePolicyMessageContent([]byte(bodies[int(selector)%len(bodies)]), before, after)
		require.Error(t, err)
		require.Nil(t, got)
	})
}
