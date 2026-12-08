package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

// policyMessageYAML is an org chat policy whose only step redacts badges.
func policyMessageYAML(mode string) string {
	return "apiVersion: ypp/v1\nkind: Policy\nname: mask\nmode: " + mode + "\nhooks: [pre_upstream]\nsteps:\n" + r011RedactStep("badge", "badge-[0-9]+")
}

// runPolicyPreUpstream runs the shared pre-upstream hook for org-a, the org
// r011Runtime configures.
func runPolicyPreUpstream(t *testing.T, rt *PolicyRuntime, body string) (*httptest.ResponseRecorder, []byte, string, bool) {
	t.Helper()
	w, r := policyRequest(body)
	r.Header.Set("X-Org-Id", "org-a")
	got, event, ok := testHookGateway(rt).policyPreUpstream(w, r, "chat", "m", "openai", []byte(body))
	return w, got, event, ok
}

// requireSameBytes asserts byte identity, which JSON equality cannot prove.
func requireSameBytes(t *testing.T, want, got string) {
	t.Helper()
	if want != got {
		t.Fatalf("bytes differ\n want %s\n  got %s", want, got)
	}
}

func TestPolicyPreUpstreamMessageRedaction(t *testing.T) {
	const body = `{"model":"m", "vendor":9007199254740993,"messages":[{"role":"assistant","content":null,"tool_calls":[]},{"role":"tool","tool_call_id":"abc","content":"badge-123"}]}`
	for _, mode := range []string{"enforce", "shadow"} {
		t.Run(mode, func(t *testing.T) {
			_, rt := r011Runtime(t, &fakePolicyVersions{}, policyMessageYAML(mode))
			w, req := policyRequest(body)
			req.Header.Set("X-Org-Id", "org-a")
			got, event, ok := testHookGateway(rt).policyPreUpstream(w, req, "chat", "m", "openai", []byte(body))
			require.True(t, ok)
			require.NotEmpty(t, parseDecisions(t, event))
			if mode == "shadow" {
				requireSameBytes(t, body, string(got))
				return
			}
			require.JSONEq(t, strings.Replace(body, "badge-123", "[REDACTED:badge:1]", 1), string(got))
			require.Contains(t, string(got), `9007199254740993`) // no float64 round trip
		})
	}
}

func TestPolicyMessageMergeRejectsConflictingBody(t *testing.T) {
	const original = `{"messages":[{"role":"user","content":"fixture"}]}`
	before := pipelineMessages([]byte(original))
	after := pipelineMessages([]byte(original))
	after[0].Content = "masked"
	for _, body := range []string{
		`{"messages":[]}`,
		strings.Replace(original, `"fixture"`, `[{"type":"text","text":"fixture"}]`, 1),
		strings.Replace(original, `"user"`, `"tool"`, 1),
		strings.Replace(original, `"messages":`, `"Messages":[],"messages":`, 1),
		strings.Replace(original, `"content":`, `"Content":"fixture","content":`, 1),
	} {
		got, err := mergePolicyMessageContent([]byte(body), before, after)
		require.Error(t, err)
		require.Nil(t, got)
	}
}

func TestCompressTextBlockRequiresCompressorCacheHint(t *testing.T) {
	tests := []struct {
		name  string
		hint  string
		valid bool
	}{
		{name: "null", hint: `null`},
		{name: "string", hint: `"ephemeral"`},
		{name: "number", hint: `1`},
		{name: "array", hint: `[]`},
		{name: "empty object", hint: `{}`},
		{name: "missing type", hint: `{"ttl":"1h"}`},
		{name: "unsupported type", hint: `{"type":"1h-fixed"}`},
		{name: "invalid ttl type", hint: `{"type":"ephemeral","ttl":1}`},
		{name: "unsupported ttl", hint: `{"type":"ephemeral","ttl":"10m"}`},
		{name: "hint with extra member", hint: `{"type":"ephemeral","note":"x"}`},
		{name: "hint with aliased key", hint: `{"type":"ephemeral","Type":"ephemeral"}`},
		{name: "hint with repeated key", hint: `{"type":"ephemeral","type":"ephemeral"}`},
		{name: "valid default hint", hint: `{"type":"ephemeral"}`, valid: true},
		{name: "valid short ttl hint", hint: `{"type":"ephemeral","ttl":"5m"}`, valid: true},
		{name: "valid ttl hint", hint: `{"type":"ephemeral","ttl":"1h"}`, valid: true},
		{name: "valid whitespace and reordered hint", hint: `{ "ttl" : "5m" , "type" : "ephemeral" }`, valid: true},
		{name: "malformed JSON", hint: `{"type":`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := json.RawMessage(`{"cache_control":` + tt.hint + `,"text":"fixture","type":"text"}`)
			got, ok := compressTextBlock(json.RawMessage(`[` + string(block) + `]`))
			require.Equal(t, tt.valid, ok)
			if tt.valid {
				require.NotNil(t, got)
				require.JSONEq(t, `"fixture"`, string(got["text"]))
			} else {
				require.Nil(t, got)
			}
		})
	}
}

func TestCompressTextBlockRequiresExactOuterKeys(t *testing.T) {
	for _, tc := range []struct {
		name, block string
		valid       bool
	}{
		{name: "emitted keys", block: `{"cache_control":{"type":"ephemeral"},"text":"fixture","type":"text"}`, valid: true},
		{name: "reordered with whitespace", block: `{ "type" : "text" , "text" : "fixture" , "cache_control" : { "type" : "ephemeral" } }`, valid: true},
		{name: "extra key", block: `{"cache_control":{"type":"ephemeral"},"text":"fixture","type":"text","note":null}`},
		{name: "aliased key", block: `{"cache_control":{"type":"ephemeral"},"Text":"fixture","text":"fixture","type":"text"}`},
		{name: "repeated key", block: `{"cache_control":{"type":"ephemeral"},"text":"fixture","text":"fixture","type":"text"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ok := compressTextBlock(json.RawMessage("[" + tc.block + "]"))
			require.Equal(t, tc.valid, ok)
		})
	}
}

// Only the edited strings change in meaning: every other message keeps its
// fields, including a null content, tool calls and numbers beyond float64.
// Re-encoding escapes characters such as "<", so untouched values are compared after decoding.
func TestPolicyMessageMergePatchesOnlyEditedMessages(t *testing.T) {
	const assistant = `{"role":"assistant","content":null,"index":9007199254740993,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}`
	const user = `{"role":"user","content":"clean <text> & \"quotes\""}`
	const body = `{"model":"m","vendor":9007199254740993,"metadata":{"note":"<keep>"},` +
		`"messages":[` + assistant + `,{"role":"tool","tool_call_id":"call_1","content":"badge-123"},` + user + `,{"role":"user","content":"badge-9"}]}`
	const quoted = "quote\" backslash\\ <b>&</b>\nline 😀 \u2028end"
	before := pipelineMessages([]byte(body))
	after := append([]pipeline.Message(nil), before...)
	after[1].Content = "[REDACTED:badge:1]"
	after[3].Content = quoted

	got, err := mergePolicyMessageContent([]byte(body), before, after)

	require.NoError(t, err)
	require.Len(t, before, 4)
	var doc struct {
		Vendor   json.Number `json:"vendor"`
		Metadata struct {
			Note string `json:"note"`
		} `json:"metadata"`
		Messages []struct {
			Role       string          `json:"role"`
			Content    *string         `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  json.RawMessage `json:"tool_calls"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(got, &doc))
	require.Equal(t, "9007199254740993", doc.Vendor.String())
	require.Equal(t, "<keep>", doc.Metadata.Note)
	require.Len(t, doc.Messages, 4)
	require.Nil(t, doc.Messages[0].Content, "an untouched null content stays null")
	require.JSONEq(t, `[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]`, string(doc.Messages[0].ToolCalls))
	require.Equal(t, "call_1", doc.Messages[1].ToolCallID)
	require.Equal(t, "[REDACTED:badge:1]", *doc.Messages[1].Content)
	require.Equal(t, "clean <text> & \"quotes\"", *doc.Messages[2].Content)
	require.Equal(t, quoted, *doc.Messages[3].Content)
	require.Contains(t, string(got), assistant, "an untouched message is carried as is")
	require.NotContains(t, string(got), "badge-")
}

func TestPolicyMessageMergeReplacesWithEmptyString(t *testing.T) {
	const body = `{"messages":[{"role":"user","content":"badge-123"}]}`
	before := pipelineMessages([]byte(body))
	after := []pipeline.Message{{Role: "user"}}

	got, err := mergePolicyMessageContent([]byte(body), before, after)

	require.NoError(t, err)
	require.JSONEq(t, `{"messages":[{"role":"user","content":""}]}`, string(got))
}

// builtin/compress promotes a string content to a cache-hinted text block in
// the body alone. An edit of that message lands in the block text; the hint
// and every other field survive.
func TestPolicyMessageMergeEditsCompressedMessage(t *testing.T) {
	const body = `{"model":"m","vendor":9007199254740993,"messages":[{"role":"user","content":"badge-9"},{"role":"tool","tool_call_id":"call_1","content":[{"cache_control":{"type":"ephemeral","ttl":"1h"},"text":"badge-123","type":"text"}]}]}`
	before := []pipeline.Message{{Role: "user", Content: "badge-9"}, {Role: "tool", Content: "badge-123"}}
	for _, tc := range []struct {
		name  string
		after []pipeline.Message
		want  string
	}{
		{name: "beside an edited string",
			after: []pipeline.Message{{Role: "user", Content: "[REDACTED:badge:1]"}, {Role: "tool", Content: "[REDACTED:badge:2]"}},
			want:  `{"model":"m","vendor":9007199254740993,"messages":[{"role":"user","content":"[REDACTED:badge:1]"},{"role":"tool","tool_call_id":"call_1","content":[{"cache_control":{"type":"ephemeral","ttl":"1h"},"text":"[REDACTED:badge:2]","type":"text"}]}]}`},
		{name: "alone",
			after: []pipeline.Message{before[0], {Role: "tool", Content: "[REDACTED:badge:1]"}},
			want:  `{"model":"m","vendor":9007199254740993,"messages":[{"role":"user","content":"badge-9"},{"role":"tool","tool_call_id":"call_1","content":[{"cache_control":{"type":"ephemeral","ttl":"1h"},"text":"[REDACTED:badge:1]","type":"text"}]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mergePolicyMessageContent([]byte(body), before, tc.after)

			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(got))
			require.Contains(t, string(got), `"vendor":9007199254740993`) // no float64 round trip
		})
	}
}

// A policy that changed no message leaves the body alone, whatever its shape.
func TestPolicyMessageMergeLeavesBodyAloneWithoutEdits(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","messages":[{"role":"tool","content":"clean"}]}`,
		`not json`,
	} {
		before := pipelineMessages([]byte(body))
		got, err := mergePolicyMessageContent([]byte(body), before, before)
		require.NoError(t, err)
		requireSameBytes(t, body, string(got))
	}
}

const (
	errProjectionInconsistent = "inconsistent message policy projection"
	errProjectionMismatch     = "message no longer matches policy projection"
)

// Each row is a wire body that no longer shows what the policy edited from.
// before and after default to one user message edited from "fixture".
func TestPolicyMessageMergeRejectsMismatchedBody(t *testing.T) {
	oneBefore := []pipeline.Message{{Role: "user", Content: "fixture"}}
	oneAfter := []pipeline.Message{{Role: "user", Content: "masked"}}
	twoAfter := []pipeline.Message{{Role: "user", Content: "masked"}, {Role: "user", Content: "x"}}
	cases := []struct {
		name, body, wantErr string
		before, after       []pipeline.Message
	}{
		{name: "not json", body: `not json`, wantErr: errProjectionInconsistent},
		{name: "truncated", body: `{"messages":[{"role":"user","content":"fixture"`, wantErr: errProjectionInconsistent},
		{name: "empty body", body: ``, wantErr: errProjectionInconsistent},
		{name: "null document", body: `null`, wantErr: errProjectionInconsistent},
		{name: "array document", body: `[{"role":"user","content":"fixture"}]`, wantErr: errProjectionInconsistent},
		{name: "no messages", body: `{"model":"m"}`, wantErr: errProjectionInconsistent},
		{name: "null messages", body: `{"messages":null}`, wantErr: errProjectionInconsistent},
		{name: "messages not an array", body: `{"messages":{"role":"user","content":"fixture"}}`, wantErr: errProjectionInconsistent},
		{name: "folded messages key", body: `{"Messages":[{"role":"user","content":"fixture"}]}`, wantErr: errProjectionInconsistent},
		{name: "extra wire message", body: `{"messages":[{"role":"user","content":"fixture"},{"role":"user","content":"more"}]}`, wantErr: errProjectionInconsistent},
		{name: "policy added a message", body: `{"messages":[{"role":"user","content":"fixture"}]}`, wantErr: errProjectionInconsistent,
			before: oneBefore, after: twoAfter},
		{name: "policy dropped a message", body: `{"messages":[{"role":"user","content":"fixture"}]}`, wantErr: errProjectionInconsistent,
			before: oneBefore, after: []pipeline.Message{}},
		{name: "message not an object", body: `{"messages":["fixture"]}`, wantErr: errProjectionMismatch},
		{name: "null message", body: `{"messages":[null]}`, wantErr: errProjectionMismatch},
		{name: "content null", body: `{"messages":[{"role":"user","content":null}]}`, wantErr: errProjectionMismatch},
		{name: "content null stays null", body: `{"messages":[{"role":"assistant","content":null,"tool_calls":[]}]}`, wantErr: errProjectionMismatch,
			before: []pipeline.Message{{Role: "assistant"}}, after: []pipeline.Message{{Role: "assistant", Content: "masked"}}},
		{name: "content parts", body: `{"messages":[{"role":"user","content":[{"type":"text","text":"fixture"}]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed text moved", body: `{"messages":[{"role":"user","content":[{"cache_control":{"type":"ephemeral"},"text":"other","type":"text"}]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed text null", body: `{"messages":[{"role":"user","content":[{"cache_control":{"type":"ephemeral"},"text":null,"type":"text"}]}]}`, wantErr: errProjectionMismatch,
			before: []pipeline.Message{{Role: "user"}}, after: []pipeline.Message{{Role: "user", Content: "masked"}}},
		{name: "compressed text is not a string", body: `{"messages":[{"role":"user","content":[{"cache_control":{"type":"ephemeral"},"text":5,"type":"text"}]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed block without the cache hint", body: `{"messages":[{"role":"user","content":[{"text":"fixture","type":"text"}]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed block with null cache hint", body: `{"messages":[{"role":"user","content":[{"cache_control":null,"text":"fixture","type":"text"}]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed block with scalar cache hint", body: `{"messages":[{"role":"user","content":[{"cache_control":"ephemeral","text":"fixture","type":"text"}]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed block with malformed cache hint", body: `{"messages":[{"role":"user","content":[{"cache_control":{"ttl":"1h"},"text":"fixture","type":"text"}]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed block trading the cache hint for another member", body: `{"messages":[{"role":"user","content":[{"note":null,"text":"fixture","type":"text"}]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed block of another type", body: `{"messages":[{"role":"user","content":[{"cache_control":{"type":"ephemeral"},"text":"fixture","type":"image"}]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed block with another member", body: `{"messages":[{"role":"user","content":[{"cache_control":{"type":"ephemeral"},"note":null,"text":"fixture","type":"text"}]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed text spelled twice", body: `{"messages":[{"role":"user","content":[{"Text":"fixture","cache_control":{"type":"ephemeral"},"text":"fixture","type":"text"}]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed block type spelled twice", body: `{"messages":[{"role":"user","content":[{"Type":"text","cache_control":{"type":"ephemeral"},"text":"fixture","type":"text"}]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed block beside another", body: `{"messages":[{"role":"user","content":[{"cache_control":{"type":"ephemeral"},"text":"fixture","type":"text"},null]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed block not an object", body: `{"messages":[{"role":"user","content":["fixture"]}]}`, wantErr: errProjectionMismatch},
		{name: "compressed block type is not a string", body: `{"messages":[{"role":"user","content":[{"cache_control":{"type":"ephemeral"},"text":"fixture","type":5}]}]}`, wantErr: errProjectionMismatch},
		{name: "empty block array", body: `{"messages":[{"role":"user","content":[]}]}`, wantErr: errProjectionMismatch},
		{name: "content number", body: `{"messages":[{"role":"user","content":5}]}`, wantErr: errProjectionMismatch},
		{name: "content moved", body: `{"messages":[{"role":"user","content":"other"}]}`, wantErr: errProjectionMismatch},
		{name: "role missing", body: `{"messages":[{"content":"fixture"}]}`, wantErr: errProjectionMismatch},
		{name: "role folded", body: `{"messages":[{"Role":"user","content":"fixture"}]}`, wantErr: errProjectionMismatch},
		{name: "policy changed the role", body: `{"messages":[{"role":"user","content":"fixture"}]}`, wantErr: errProjectionMismatch,
			after: []pipeline.Message{{Role: "assistant", Content: "masked"}}},
		{name: "content folded", body: `{"messages":[{"role":"user","Content":"fixture"}]}`, wantErr: errProjectionMismatch},
		{name: "compressed content spelled twice", body: `{"messages":[{"role":"user","Content":"fixture","content":[{"cache_control":{"type":"ephemeral"},"text":"fixture","type":"text"}]}]}`, wantErr: "ambiguous message content"},
		{name: "messages spelled twice", body: `{"Messages":[],"messages":[{"role":"user","content":"fixture"}]}`, wantErr: "ambiguous message array"},
		{name: "content spelled twice", body: `{"messages":[{"role":"user","Content":"fixture","content":"fixture"}]}`, wantErr: "ambiguous message content"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before, after := tc.before, tc.after
			if before == nil {
				before = oneBefore
			}
			if after == nil {
				after = oneAfter
			}
			got, err := mergePolicyMessageContent([]byte(tc.body), before, after)
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, got)
		})
	}
}

// The projection decoder folds key spellings; a body that no longer shows
// what the policy edited is refused instead of forwarded with the secret.
func TestPolicyPreUpstreamRefusesBodyItCannotPatch(t *testing.T) {
	_, rt := r011Runtime(t, &fakePolicyVersions{}, policyMessageYAML("enforce"))
	for _, tc := range []struct{ name, body string }{
		{"folded messages key", `{"Messages":[{"role":"tool","content":"badge-123"}]}`},
		{"messages spelled twice", `{"Messages":[],"messages":[{"role":"tool","content":"badge-123"}]}`},
		{"folded content key", `{"messages":[{"role":"tool","Content":"badge-123"}]}`},
		{"content spelled twice", `{"messages":[{"role":"tool","content":"badge-123","Content":"badge-123"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, got, _, ok := runPolicyPreUpstream(t, rt, tc.body)
			require.False(t, ok)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.Contains(t, w.Body.String(), "cannot apply message policy")
			require.Contains(t, w.Body.String(), policyDenyErrorCode)
			require.NotContains(t, w.Body.String(), "badge-123")
			require.Nil(t, got, "nothing may be forwarded")
		})
	}
}

// The scan behind the enforce-mode guard sees exactly what the projection
// decoder folds: the array key, and the role or content of a message in it.
// Shapes the decoder takes no message from are left alone.
func TestPolicyProjectionAmbiguity(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		ambiguous  bool
	}{
		{name: "folded array key", body: `{"Messages":[{"role":"user","content":"x"}]}`, ambiguous: true},
		{name: "array key spelled twice", body: `{"messages":[{"role":"user","content":"x"}],"Messages":[]}`, ambiguous: true},
		{name: "folded content key", body: `{"messages":[{"role":"user","Content":"x"}]}`, ambiguous: true},
		{name: "content spelled twice", body: `{"messages":[{"role":"user","content":"x","CONTENT":"y"}]}`, ambiguous: true},
		{name: "role spelled twice", body: `{"messages":[{"role":"user","Role":"assistant","content":"x"}]}`, ambiguous: true},
		{name: "array key folded outside ASCII", body: `{"meſſages":[{"role":"user","content":"x"}]}`, ambiguous: true},
		{name: "not json", body: `not json`},
		{name: "empty body", body: ``},
		{name: "array document", body: `[{"role":"user","content":"x"}]`},
		{name: "no messages", body: `{"model":"m","prompt":"x","input":"y"}`},
		{name: "null messages", body: `{"messages":null}`},
		{name: "content parts", body: `{"messages":[{"role":"user","content":[{"type":"text","text":"x"}]}]}`},
		{name: "messages not objects", body: `{"messages":["x",null,5]}`},
		{name: "unrelated key spelled twice", body: `{"messages":[{"role":"user","content":"x","Name":"a","name":"b"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.ambiguous, ambiguousProjection([]byte(tc.body)))
		})
	}
	// The row above is ambiguous because the decoder folds it too.
	require.Len(t, pipelineMessages([]byte(`{"meſſages":[{"role":"user","content":"x"}]}`)), 1)
}

// A body the policy did not edit is forwarded byte for byte, and the decision
// record's applied action says allow. Neither form of shadow — the policy's
// own mode and the runtime kill switch — may forward an edited body.
func TestPolicyPreUpstreamForwardsBodyItDidNotEdit(t *testing.T) {
	const clean = `{"model":"m", "vendor":9007199254740993,"messages":[{"role":"assistant","content":null,"tool_calls":[]},{"role":"tool","tool_call_id":"abc","content":"clean"}]}`
	const withBadge = `{"messages":[{"role":"tool","content":"badge-123"}]}`
	for _, tc := range []struct {
		name, policyMode, runtimeMode, body, wantEffective string
	}{
		{name: "enforce without a match", policyMode: "enforce", runtimeMode: "enforce", body: clean, wantEffective: "allow"},
		{name: "shadow policy with a match", policyMode: "shadow", runtimeMode: "enforce", body: withBadge, wantEffective: "flag"},
		{name: "shadow runtime with a match", policyMode: "enforce", runtimeMode: "shadow", body: withBadge, wantEffective: "flag"},
		{name: "policy off", policyMode: "enforce", runtimeMode: "off", body: withBadge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := r011Runtime(t, &fakePolicyVersions{}, policyMessageYAML(tc.policyMode))
			rt := newTestRuntime(t, store, &fakePolicyVersions{}, PolicyMode(tc.runtimeMode))

			_, got, event, ok := runPolicyPreUpstream(t, rt, tc.body)

			require.True(t, ok)
			requireSameBytes(t, tc.body, string(got))
			decisions := parseDecisions(t, event)
			if tc.runtimeMode == "off" {
				require.Empty(t, decisions)
				return
			}
			require.Len(t, decisions, 1)
			require.Equal(t, "allow", decisions[0].AppliedAction)
			require.Equal(t, tc.wantEffective, decisions[0].EffectiveAction)
		})
	}
}

// The folded alias is refused only for a policy that would enforce on the
// projection it blinds. Neither form of shadow forwards an edited body, and
// a request no enforcing policy is attached to is not the guard's business.
func TestPolicyPreUpstreamForwardsFoldedKeyWithoutEnforcement(t *testing.T) {
	const body = `{"messages":[{"role":"tool","content":"badge-123","Content":"clean"}]}`
	for _, tc := range []struct {
		name, yaml, runtimeMode string
	}{
		{name: "shadow policy", yaml: policyMessageYAML("shadow"), runtimeMode: "enforce"},
		{name: "shadow runtime", yaml: policyMessageYAML("enforce"), runtimeMode: "shadow"},
		{name: "post-upstream-only policy", yaml: r011PostUpstreamYAML(r011RedactStep("badge", "badge-[0-9]+")), runtimeMode: "enforce"},
		{name: "policy off", yaml: policyMessageYAML("enforce"), runtimeMode: "off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _ := r011Runtime(t, &fakePolicyVersions{}, tc.yaml)
			rt := newTestRuntime(t, store, &fakePolicyVersions{}, PolicyMode(tc.runtimeMode))

			_, got, _, ok := runPolicyPreUpstream(t, rt, body)

			require.True(t, ok)
			requireSameBytes(t, body, string(got))
		})
	}
}

// The decision record must describe the body actually forwarded: a mask is
// recorded only when the edit reached the body.
func TestPolicyPreUpstreamAppliedActionMatchesForwardedBody(t *testing.T) {
	const body = `{"messages":[{"role":"tool","content":"badge-123"}]}`
	for _, tc := range []struct {
		mode, wantApplied string
		wantMasked        bool
	}{
		{mode: "enforce", wantApplied: "mask", wantMasked: true},
		{mode: "shadow", wantApplied: "allow"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			_, rt := r011Runtime(t, &fakePolicyVersions{}, policyMessageYAML(tc.mode))

			_, got, event, ok := runPolicyPreUpstream(t, rt, body)

			require.True(t, ok)
			decisions := parseDecisions(t, event)
			require.Len(t, decisions, 1)
			require.Equal(t, tc.wantApplied, decisions[0].AppliedAction)
			require.Equal(t, tc.wantMasked, strings.Contains(string(got), "[REDACTED:badge:1]"))
			require.Equal(t, !tc.wantMasked, strings.Contains(string(got), "badge-123"))
		})
	}
}

// policyUpstream records every request body the gateway forwards.
type policyUpstream struct {
	*ccUpstream
	srv *httptest.Server
}

func newPolicyUpstream(t *testing.T) *policyUpstream {
	t.Helper()
	u := &policyUpstream{ccUpstream: &ccUpstream{}}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.bodies = append(u.bodies, string(raw))
		u.mu.Unlock()
		contentType, reply := upstreamReply(r.URL.Path, raw)
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// upstreamReply answers the chat shapes (JSON and SSE) and native Messages.
func upstreamReply(path string, body []byte) (contentType, reply string) {
	switch {
	case path == "/v1/messages":
		return "application/json", `{"id":"msg_1","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`
	case strings.Contains(string(body), `"stream":true`):
		return "text/event-stream", "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n" +
			"data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	default:
		return "application/json", `{"id":"cmpl","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	}
}

// assertForwardedContent checks the request the provider received: masked
// means the redaction replaced the badge, otherwise the badge is still there.
func assertForwardedContent(t *testing.T, sent string, masked bool) {
	t.Helper()
	require.Equal(t, masked, strings.Contains(sent, "[REDACTED:badge:1]"), "upstream request: %s", sent)
	require.Equal(t, !masked, strings.Contains(sent, "badge-123"), "upstream request: %s", sent)
	require.Contains(t, sent, `"tool_call_id":"call_1"`)
	require.Contains(t, sent, `"name":"get_weather"`)
	require.Contains(t, sent, `"vendor":9007199254740993`) // no float64 round trip
}

// The edit must reach the provider on both response shapes. Shadow mode and
// an unconfigured runtime are the controls that prove the capture shows what
// was really sent.
func TestPolicyMessageEditReachesChatUpstream(t *testing.T) {
	const body = `{"model":"m","stream":%s,"vendor":9007199254740993,"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"badge-123"}]}`
	for _, tc := range []struct {
		stream, mode string
		wantMasked   bool
	}{
		{stream: "false", mode: "enforce", wantMasked: true},
		{stream: "true", mode: "enforce", wantMasked: true},
		{stream: "false", mode: "shadow"},
		{stream: "true", mode: "shadow"},
		{stream: "false"},
	} {
		mode, name := tc.mode, tc.mode
		if mode == "" {
			name = "none"
		}
		t.Run("stream="+tc.stream+"/mode="+name, func(t *testing.T) {
			up := newPolicyUpstream(t)
			gw := streamTestGateway(up.srv.URL)
			if tc.mode != "" {
				_, rt := r011Runtime(t, &fakePolicyVersions{}, policyMessageYAML(mode))
				gw.policyRuntime = rt
			}

			rec := rt02Post(t, gw, fmt.Sprintf(body, tc.stream), nil)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			sent := up.bodiesSnapshot()
			require.Len(t, sent, 1)
			assertForwardedContent(t, sent[0], tc.wantMasked)
			if tc.stream == "true" {
				require.True(t, strings.HasSuffix(rec.Body.String(), "data: [DONE]\n\n"))
			}
		})
	}
}

// A body the hook cannot patch is terminal before any provider call.
func TestPolicyPreUpstreamRefusalStopsBeforeUpstream(t *testing.T) {
	up := newPolicyUpstream(t)
	gw := streamTestGateway(up.srv.URL)
	_, rt := r011Runtime(t, &fakePolicyVersions{}, policyMessageYAML("enforce"))
	gw.policyRuntime = rt

	rec := rt02Post(t, gw, `{"model":"m","messages":[{"role":"tool","content":"badge-123","Content":"badge-123"}]}`, nil)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "cannot apply message policy")
	require.Empty(t, up.bodiesSnapshot(), "a refused request must not reach the provider")
}

// The projection decoder folds a key spelling onto one field, the last one
// winning: with the canonical content first and a case-folded alias after
// it, the policy reads the alias value alone while a case-sensitive
// provider reads the secret. Enforce mode refuses such a body before any
// provider call, whether the policy saw nothing to edit or edited another
// message of it.
func TestPolicyPreUpstreamRefusesFoldedKeyBeforeUpstream(t *testing.T) {
	enforcing := []string{policyMessageYAML("enforce")}
	const alias = `"content":"badge-123","Content":"clean"`
	for _, tc := range []struct {
		name  string
		yamls []string
		body  string
	}{
		{name: "alias hides the only message", yamls: enforcing,
			body: `{"model":"m","messages":[{"role":"tool",` + alias + `}]}`},
		{name: "alias hides a message beside an edited one", yamls: enforcing,
			body: `{"model":"m","messages":[{"role":"tool","content":"badge-9"},{"role":"tool",` + alias + `}]}`},
		{name: "alias on a stream", yamls: enforcing,
			body: `{"model":"m","stream":true,"messages":[{"role":"tool",` + alias + `}]}`},
		{name: "uppercase alias", yamls: enforcing,
			body: `{"model":"m","messages":[{"role":"tool","content":"badge-123","CONTENT":"clean"}]}`},
		{name: "folded array hides the message", yamls: enforcing,
			body: `{"model":"m","messages":[{"role":"tool","content":"badge-123"}],"Messages":[{"role":"tool","content":"clean"}]}`},
		{name: "role spelled twice", yamls: enforcing,
			body: `{"model":"m","messages":[{"role":"tool","Role":"user","content":"clean"}]}`},
		{name: "alias spelled first", yamls: enforcing,
			body: `{"model":"m","messages":[{"role":"tool","Content":"clean","content":"badge-123"}]}`},
		{name: "enforcing policy beside a shadow one", yamls: []string{policyMessageYAML("shadow"), policyMessageYAML("enforce")},
			body: `{"model":"m","messages":[{"role":"tool",` + alias + `}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newPolicyUpstream(t)
			gw := streamTestGateway(up.srv.URL)
			_, rt := r011Runtime(t, &fakePolicyVersions{}, tc.yamls...)
			gw.policyRuntime = rt

			rec := rt02Post(t, gw, tc.body, nil)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "cannot apply message policy")
			require.Contains(t, rec.Body.String(), policyDenyErrorCode)
			require.NotContains(t, rec.Body.String(), "badge-")
			require.Empty(t, up.bodiesSnapshot(), "a refused request must not reach the provider")
		})
	}
}

// The same alias reaches the provider untouched whenever no policy would
// enforce on it. Shadow forwards the badge by contract; the capture is the
// control proving the refusals above stopped a real provider call.
func TestPolicyPreUpstreamForwardsFoldedKeyToUpstreamWithoutEnforcement(t *testing.T) {
	const body = `{"model":"m","messages":[{"role":"tool","content":"badge-123","Content":"clean"}]}`
	for _, tc := range []struct {
		name, yaml, runtimeMode string
	}{
		{name: "shadow policy", yaml: policyMessageYAML("shadow"), runtimeMode: "enforce"},
		{name: "shadow runtime", yaml: policyMessageYAML("enforce"), runtimeMode: "shadow"},
		{name: "post-upstream-only policy", yaml: r011PostUpstreamYAML(r011RedactStep("badge", "badge-[0-9]+")), runtimeMode: "enforce"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newPolicyUpstream(t)
			gw := streamTestGateway(up.srv.URL)
			store, _ := r011Runtime(t, &fakePolicyVersions{}, tc.yaml)
			gw.policyRuntime = newTestRuntime(t, store, &fakePolicyVersions{}, PolicyMode(tc.runtimeMode))

			rec := rt02Post(t, gw, body, nil)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			sent := up.bodiesSnapshot()
			require.Len(t, sent, 1)
			require.Contains(t, sent[0], `"content":"badge-123","Content":"clean"`)
			require.NotContains(t, sent[0], "[REDACTED")
		})
	}
}

// nativeMessagesMaskRuntime is an enforce-mode runtime whose only policy
// redacts badges on the native Messages surface, for the org that surface
// authenticates.
func nativeMessagesMaskRuntime(t *testing.T) *PolicyRuntime {
	t.Helper()
	store := newFakePolicyStore()
	store.add(testOrg, adminstore.PolicyPipeline{ID: "mask", OrgID: testOrg, Name: "mask", Enabled: true, CurrentVersion: 1},
		map[int]string{1: policyMessageYAML("enforce")}, []adminstore.PolicyAttachment{{ModelPattern: "*", Endpoint: "messages", Priority: 1}})
	return newTestRuntime(t, store, nil, PolicyModeEnforce)
}

// The native Messages surface shares the guard: the alias is refused before
// any provider call.
func TestPolicyFoldedKeyRefusalStopsBeforeNativeMessagesUpstream(t *testing.T) {
	up := newPolicyUpstream(t)
	gw := nativeMessagesGateway(t, up.srv.URL)
	gw.policyRuntime = nativeMessagesMaskRuntime(t)

	rec := postMessagesForOrg(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"badge-123","Content":"clean"}]}`, testOrg)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), policyDenyErrorCode)
	require.NotContains(t, rec.Body.String(), "badge-123")
	require.Empty(t, up.bodiesSnapshot(), "a refused request must not reach the provider")
}

// The native Messages surface shares the boundary: a string content it shows
// the policy is patched the same way. No runtime is the control.
func TestPolicyMessageEditReachesNativeMessagesUpstream(t *testing.T) {
	const body = `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"badge-123"}]}`
	for _, configured := range []bool{true, false} {
		t.Run(fmt.Sprintf("configured=%v", configured), func(t *testing.T) {
			up := newPolicyUpstream(t)
			gw := nativeMessagesGateway(t, up.srv.URL)
			if configured {
				gw.policyRuntime = nativeMessagesMaskRuntime(t)
			}

			rec := postMessagesForOrg(t, gw, body, testOrg)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			sent := up.bodiesSnapshot()
			require.Len(t, sent, 1)
			require.Equal(t, configured, strings.Contains(sent[0], "[REDACTED:badge:1]"), "upstream request: %s", sent[0])
			require.Equal(t, !configured, strings.Contains(sent[0], "badge-123"), "upstream request: %s", sent[0])
		})
	}
}

// --- builtin/compress composition --------------------------------------------

// compressStepYAML is builtin/compress with its defaults: both targets, and
// the providers it marks unless params name others.
const compressStepYAML = "  - id: hint\n    mutator: builtin/compress\n"

// chatCompressStepYAML is builtin/compress also marking "openai", the
// passthrough provider of the chat fixture.
const chatCompressStepYAML = compressStepYAML + "    params:\n      providers: [openai]\n"

// policyStepsYAML is an enforce pre-upstream policy running steps in order.
func policyStepsYAML(steps ...string) string {
	return "apiVersion: ypp/v1\nkind: Policy\nname: composed\nmode: enforce\nhooks: [pre_upstream]\nsteps:\n" + strings.Join(steps, "")
}

// composedStore is a store whose policies are yamls, each its own policy
// attached to endpoint at a rising priority, so an earlier one runs first.
func composedStore(orgID, endpoint string, yamls ...string) *fakePolicyStore {
	store := newFakePolicyStore()
	for i, y := range yamls {
		id := fmt.Sprintf("composed-%d", i)
		store.add(orgID, adminstore.PolicyPipeline{ID: id, OrgID: orgID, Name: id, Enabled: true, CurrentVersion: 1},
			map[int]string{1: y}, []adminstore.PolicyAttachment{{ModelPattern: "*", Endpoint: endpoint, Priority: 10 * (i + 1)}})
	}
	return store
}

// composedRuntime is an enforce runtime over composedStore.
func composedRuntime(t *testing.T, orgID, endpoint string, yamls ...string) *PolicyRuntime {
	t.Helper()
	return newTestRuntime(t, composedStore(orgID, endpoint, yamls...), &fakePolicyVersions{}, PolicyModeEnforce)
}

// runCompressedPreUpstream is runPolicyPreUpstream for a provider
// builtin/compress marks by default, requiring the request to proceed.
func runCompressedPreUpstream(t *testing.T, rt *PolicyRuntime, body string) ([]byte, string) {
	t.Helper()
	w, r := policyRequest(body)
	r.Header.Set("X-Org-Id", "org-a")
	got, event, ok := testHookGateway(rt).policyPreUpstream(w, r, "chat", "m", "anthropic", []byte(body))
	require.True(t, ok, "the hook refused: %s", w.Body.String())
	return got, event
}

// composedMessages carries one badge in the message builtin/compress
// promotes and one in an earlier message it leaves alone.
const composedMessages = `"messages":[{"role":"user","content":"badge-9"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"badge-123"}]`

const composedBody = `{"model":"m","vendor":9007199254740993,` + composedMessages + `}`

// requireComposedBody asserts the body a redaction composed with
// builtin/compress forwards: both badges masked, the promoted message still
// carrying its cache hint, the rest of the request kept.
func requireComposedBody(t *testing.T, got string) {
	t.Helper()
	require.NotContains(t, got, "badge-")
	require.Contains(t, got, `"name":"get_weather"`)
	require.Contains(t, got, `"tool_call_id":"call_1"`)
	require.Contains(t, got, `"vendor":9007199254740993`) // no float64 round trip
	var doc struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal([]byte(got), &doc))
	require.Len(t, doc.Messages, 3)
	require.JSONEq(t, `"[REDACTED:badge:1]"`, string(doc.Messages[0].Content))
	require.JSONEq(t, `null`, string(doc.Messages[1].Content))
	require.JSONEq(t, `[{"cache_control":{"type":"ephemeral"},"text":"[REDACTED:badge:2]","type":"text"}]`, string(doc.Messages[2].Content))
}

// requireRedactionApplied asserts the redact step's decision says mask: the
// edit reached the forwarded body.
func requireRedactionApplied(t *testing.T, event string) {
	t.Helper()
	var applied []string
	for _, d := range parseDecisions(t, event) {
		for _, s := range d.Steps {
			if s.Step == "redact" {
				applied = append(applied, d.AppliedAction)
			}
		}
	}
	require.Equal(t, []string{"mask"}, applied)
}

// builtin/compress promotes the last message of the body to a cache-hinted
// text block while the redaction edits the projection. Whatever the order,
// and whether the steps share a policy or not, the edit lands inside the
// block and is recorded as applied.
func TestPolicyPreUpstreamComposesRedactionWithCompression(t *testing.T) {
	hint, mask := policyStepsYAML(compressStepYAML), policyMessageYAML("enforce")
	redact := r011RedactStep("badge", "badge-[0-9]+")
	for _, tc := range []struct {
		name  string
		yamls []string
	}{
		{name: "compress step then redact step", yamls: []string{policyStepsYAML(compressStepYAML, redact)}},
		{name: "redact step then compress step", yamls: []string{policyStepsYAML(redact, compressStepYAML)}},
		{name: "compress policy then redact policy", yamls: []string{hint, mask}},
		{name: "redact policy then compress policy", yamls: []string{mask, hint}},
		{name: "compress policy on both sides of the redaction", yamls: []string{hint, mask, hint}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, event := runCompressedPreUpstream(t, composedRuntime(t, "org-a", "chat", tc.yamls...), composedBody)

			requireComposedBody(t, string(got))
			requireRedactionApplied(t, event)
		})
	}
}

// compressedChatGateway is the chat fixture for org-a: a passthrough
// provider named "openai", yamls as its policies, and the test body mutator
// registered.
func compressedChatGateway(t *testing.T, yamls ...string) (*policyUpstream, *gateway) {
	t.Helper()
	up := newPolicyUpstream(t)
	gw := streamTestGateway(up.srv.URL)
	gw.res = stubModelResolver{"m": {ModelName: "m", Provider: "openai", UpstreamURL: up.srv.URL, Enabled: true}}
	gw.policyRuntime = composedRuntime(t, "org-a", "chat", yamls...)
	registerSetBodyStep(t, gw.policyRuntime)
	return up, gw
}

// requireChatCapture checks the body the provider received under mode:
// enforce composes both edits; a shadow redaction leaves the badge beside
// the hint; with no policy there is neither.
func requireChatCapture(t *testing.T, sent, mode string) {
	t.Helper()
	switch mode {
	case "enforce":
		requireComposedBody(t, sent)
	case "shadow":
		require.Contains(t, sent, `"cache_control":{"type":"ephemeral"}`)
		require.Contains(t, sent, "badge-123")
		require.NotContains(t, sent, "[REDACTED")
	default:
		require.NotContains(t, sent, "cache_control")
		require.Contains(t, sent, "badge-123")
	}
}

// The composed body reaches the provider on both response shapes. A shadow
// redaction forwards the badge beside the hint, and an org without policy
// forwards neither: the controls proving the capture shows what was sent.
func TestPolicyComposedEditReachesChatUpstream(t *testing.T) {
	for _, tc := range []struct {
		stream, mode string
	}{
		{stream: "false", mode: "enforce"},
		{stream: "true", mode: "enforce"},
		{stream: "false", mode: "shadow"},
		{stream: "true", mode: "shadow"},
		{stream: "false"},
	} {
		mode, name := tc.mode, tc.mode
		if mode == "" {
			name = "none"
		}
		t.Run("stream="+tc.stream+"/mode="+name, func(t *testing.T) {
			var yamls []string
			if mode != "" {
				yamls = []string{policyStepsYAML(chatCompressStepYAML), policyMessageYAML(mode)}
			}
			up, gw := compressedChatGateway(t, yamls...)

			rec := rt02Post(t, gw, `{"model":"m","stream":`+tc.stream+`,"vendor":9007199254740993,`+composedMessages+`}`, nil)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			sent := up.bodiesSnapshot()
			require.Len(t, sent, 1)
			requireChatCapture(t, sent[0], mode)
			if tc.stream == "true" {
				require.True(t, strings.HasSuffix(rec.Body.String(), "data: [DONE]\n\n"))
			}
		})
	}
}

// The native Messages surface hands the provider builtin/compress marks by
// default the body as the policy left it: the system hint, and the promoted
// last message carrying the masked text.
func TestPolicyComposedEditReachesNativeMessagesUpstream(t *testing.T) {
	up := newPolicyUpstream(t)
	gw := nativeMessagesGateway(t, up.srv.URL)
	gw.policyRuntime = composedRuntime(t, testOrg, "messages", policyStepsYAML(compressStepYAML), policyMessageYAML("enforce"))

	rec := postMessagesForOrg(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"system":"You are careful.","messages":[{"role":"user","content":"badge-9"},{"role":"user","content":"badge-123"}]}`, testOrg)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sent := up.bodiesSnapshot()
	require.Len(t, sent, 1)
	require.NotContains(t, sent[0], "badge-")
	require.Equal(t, 2, strings.Count(sent[0], `"cache_control"`), "system and last message keep their hint:\n%s", sent[0])
	require.Contains(t, sent[0], `"system":[{"cache_control":{"type":"ephemeral"},"text":"You are careful.","type":"text"}]`)
	require.Contains(t, sent[0], `"content":"[REDACTED:badge:1]"`)
	require.Contains(t, sent[0], `"content":[{"cache_control":{"type":"ephemeral"},"text":"[REDACTED:badge:2]","type":"text"}]`)
}

// On the chat route translated for an Anthropic provider the composed body
// keeps both edits: the per-part hint builtin/compress wrote and the masked
// text inside it. A shadow redaction is the control.
func TestPolicyComposedEditSurvivesChatTranslation(t *testing.T) {
	for _, mode := range []string{"enforce", "shadow"} {
		t.Run(mode, func(t *testing.T) {
			u := newR103Upstream(t, false)
			store := composedStore(testOrg, "chat", policyStepsYAML(compressStepYAML), policyMessageYAML(mode))
			gw, _ := r103ChatGateway(t, u, store)

			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions",
				strings.NewReader(`{"model":"r103-claude","messages":[{"role":"system","content":"You are careful."},{"role":"user","content":"badge-123"}]}`))
			r.Header.Set("X-Org-Id", testOrg)
			rec := httptest.NewRecorder()
			gw.chatCompletions(rec, r)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			up := string(u.bodyFor("/v1/messages"))
			require.Equal(t, mode == "enforce", strings.Contains(up, "[REDACTED:badge:1]"), "upstream request: %s", up)
			require.Equal(t, mode != "enforce", strings.Contains(up, "badge-123"), "upstream request: %s", up)
			require.Equal(t, 1, strings.Count(up, `"cache_control"`), "the promoted message keeps its hint:\n%s", up)
		})
	}
}

// requireRefusedBeforeUpstream asserts what a body the policy cannot safely
// patch owes: 400 with the policy code, no badge echoed, nothing sent to the
// provider.
func requireRefusedBeforeUpstream(t *testing.T, rec *httptest.ResponseRecorder, sent []string) {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "cannot apply message policy")
	require.Contains(t, rec.Body.String(), policyDenyErrorCode)
	require.NotContains(t, rec.Body.String(), "badge-")
	require.Empty(t, sent, "a refused request must not reach the provider")
}

// With builtin/compress attached, a folded key is still refused before any
// provider call, whichever policy runs first.
func TestPolicyPreUpstreamRefusesFoldedKeyWithCompression(t *testing.T) {
	const alias = `"content":"badge-123","Content":"clean"`
	hint, mask := policyStepsYAML(chatCompressStepYAML), policyMessageYAML("enforce")
	for _, tc := range []struct {
		name  string
		yamls []string
		body  string
	}{
		{name: "alias on the promoted message, compress first", yamls: []string{hint, mask},
			body: `{"model":"m","messages":[{"role":"tool",` + alias + `}]}`},
		{name: "alias on the promoted message, redact first", yamls: []string{mask, hint},
			body: `{"model":"m","messages":[{"role":"tool",` + alias + `}]}`},
		{name: "folded array key, compress first", yamls: []string{hint, mask},
			body: `{"model":"m","messages":[{"role":"tool","content":"badge-123"}],"Messages":[{"role":"tool","content":"clean"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, gw := compressedChatGateway(t, tc.yamls...)

			rec := rt02Post(t, gw, tc.body, nil)

			requireRefusedBeforeUpstream(t, rec, up.bodiesSnapshot())
		})
	}
}

// setBodyStep stands in for a free-form body mutator, such as a body-exposed
// callout (whose egress guard cannot reach the loopback provider of these
// tests): it replaces the request body with its body param.
type setBodyStep struct {
	pipeline.MutatorBase
	body string
}

func (*setBodyStep) Name() string { return "test/set-body" }

func (s *setBodyStep) Run(_ context.Context, _ *pipeline.Pipeline, in *pipeline.Payload, _ *pipeline.Result) error {
	in.Body = []byte(s.body)
	return nil
}

// registerSetBodyStep installs test/set-body on the runtime's engine.
func registerSetBodyStep(t *testing.T, rt *PolicyRuntime) {
	t.Helper()
	require.NoError(t, rt.engine.Steps().Register("test/set-body", func(params map[string]any) (pipeline.Step, error) {
		body, _ := params["body"].(string)
		return &setBodyStep{body: body}, nil
	}))
}

// setBodyStepYAML is the test/set-body step leaving body on the wire.
func setBodyStepYAML(body string) string {
	return "  - id: set\n    mutator: test/set-body\n    params:\n      body: '" + body + "'\n"
}

// A body mutator leaving a block the policy's string cannot be placed in is
// refused before any provider call: a second text spelling would carry the
// badge past the patched one, a moved text is not what the policy edited
// from, and a block without the hint is not the form builtin/compress
// writes. That exact form is the control: the same mutator's body is
// patched and forwarded.
func TestPolicyPreUpstreamRefusesUnpatchableCompressedBody(t *testing.T) {
	const block = `[{"cache_control":{"type":"ephemeral"},"text":"badge-123","type":"text"}]`
	for _, tc := range []struct {
		name, content string
		patchable     bool
	}{
		{name: "the form builtin/compress writes", content: block, patchable: true},
		{name: "extra block member", content: strings.Replace(block, `"cache_control"`, `"note":null,"cache_control"`, 1)},
		{name: "aliased block member", content: strings.Replace(block, `"cache_control"`, `"Text":"badge-123","cache_control"`, 1)},
		{name: "repeated block member", content: strings.Replace(block, `"cache_control"`, `"text":"badge-123","cache_control"`, 1)},
		{name: "repeated nested hint member", content: strings.Replace(block, `"type":"ephemeral"`, `"type":"ephemeral","type":"ephemeral"`, 1)},
		{name: "extra nested hint member", content: strings.Replace(block, `"type":"ephemeral"`, `"type":"ephemeral","note":"x"`, 1)},
		{name: "aliased nested hint member", content: strings.Replace(block, `"type":"ephemeral"`, `"type":"ephemeral","Type":"ephemeral"`, 1)},
		{name: "second text spelling keeps the badge", content: strings.Replace(block, `"cache_control"`, `"Text":"badge-123","cache_control"`, 1)},
		{name: "block text is not what the policy saw", content: strings.Replace(block, `"badge-123"`, `"other-123"`, 1)},
		{name: "block without the cache hint", content: `[{"text":"badge-123","type":"text"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := `{"model":"m","messages":[{"role":"tool","tool_call_id":"call_1","content":` + tc.content + `}]}`
			up, gw := compressedChatGateway(t, policyStepsYAML(setBodyStepYAML(wire)), policyMessageYAML("enforce"))

			rec := rt02Post(t, gw, `{"model":"m","messages":[{"role":"tool","tool_call_id":"call_1","content":"badge-123"}]}`, nil)

			sent := up.bodiesSnapshot()
			if tc.patchable {
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Len(t, sent, 1)
				require.Contains(t, sent[0], `"cache_control":{"type":"ephemeral"}`)
				require.Contains(t, sent[0], `[REDACTED:badge:1]`)
				require.NotContains(t, sent[0], "badge-")
				return
			}
			requireRefusedBeforeUpstream(t, rec, sent)
		})
	}
}
