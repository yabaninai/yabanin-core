package cli

// Frozen replay seeds for the pre-upstream message-policy boundary. One
// *testing.T serves every seed: registered cleanups only close throwaway servers.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/gateway/internal/routehint"
	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/stretchr/testify/require"
)

var policySeedCases = map[byte]func(*testing.T){
	1: policySeedEditReachesProvider, 2: policySeedUneditedForwarded,
	3: policySeedDenyBeforeUpstream, 4: policySeedFoldedKeysRefused,
	5: policySeedFoldedKeyForwarded, 6: policySeedCompressionComposition,
	7: policySeedCompressionWithoutEdit, 8: policySeedNativeMessages,
	9: policySeedSurfacesWithoutMessages, 10: policySeedUnpatchableContent,
	11: policySeedUnpatchableDocument, 12: policySeedProjectionShapeChanged,
	13: policySeedHookBoundary, 14: policySeedUnavailablePolicy,
	15: policySeedJudgeMarker, 16: policySeedRouteHint,
}

func fuzzSeedGatewayPolicyPreUpstream(f *fuzzSeedRegistrar) {
	for i := byte(1); i <= 16; i++ {
		f.Add([]byte{i})
	}
	f.Add([]byte("m"))
	f.Add([]byte("unattached-model"))
	f.Fuzz(func(t *testing.T, seed []byte) {
		t.Helper()
		if len(seed) == 1 {
			if run, ok := policySeedCases[seed[0]]; ok {
				t.Run(fmt.Sprintf("case-%02d", seed[0]), run)
				return
			}
		}
		policySeedGenerated(t, seed)
	})
}

// The payload names the request model. An enforcing policy attached to "m"
// alone scopes the folded-key guard: "m" is refused before evaluation, any
// other model is forwarded untouched.
func policySeedGenerated(t *testing.T, seed []byte) {
	t.Helper()
	model := fam01SafeName(seed)
	const body = `{"messages":[{"role":"tool","content":"badge-123","Content":"clean"}]}`
	store := newFakePolicyStore()
	store.add("org-a", adminstore.PolicyPipeline{ID: "attached", OrgID: "org-a", Name: "attached", Enabled: true, CurrentVersion: 1},
		map[int]string{1: policyMessageYAML("enforce")},
		[]adminstore.PolicyAttachment{{ModelPattern: "m", Endpoint: "chat", Priority: 1}})
	w, r := policyHookRequest(body)
	rt := newTestRuntime(t, store, &fakePolicyVersions{}, PolicyModeEnforce)
	got, _, ok := (&gateway{policyRuntime: rt, log: fuzzDiscardLogger()}).
		policyPreUpstream(w, r, "chat", model, "openai", []byte(body))
	if model != "m" {
		require.True(t, ok, w.Body.String())
		requireSameBytes(t, body, string(got))
		return
	}
	requireRefusedBeforeUpstream(t, w, nil)
}

// --- fixtures -----------------------------------------------------------------

// policyHookRequest is a chat request of org-a for the shared pre-upstream hook.
func policyHookRequest(body string) (*httptest.ResponseRecorder, *http.Request) {
	w, r := policyRequest(body)
	r.Header.Set("X-Org-Id", "org-a")
	return w, r
}

// policySeedChat is the chat fixture of org-a behind the real router: a
// passthrough provider recording every forwarded body, rt as its policy runtime.
func policySeedChat(t *testing.T, rt *PolicyRuntime) (*policyUpstream, *gateway) {
	t.Helper()
	up := newPolicyUpstream(t)
	gw := streamTestGateway(up.srv.URL)
	gw.log = fuzzDiscardLogger()
	gw.res = stubModelResolver{"m": {ModelName: "m", Provider: "openai", UpstreamURL: up.srv.URL, Enabled: true}}
	gw.policyRuntime = rt
	gw.auth = NewAuthMiddleware(config.Gateway{AuthMode: "strict", APIKey: "test-key"}, newTestResolver("org-a", nil))
	return up, gw
}

// policySeedChatPost serves body through the real router as the org-a key holder.
func policySeedChatPost(t *testing.T, gw *gateway, body string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer test-key")
	r.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux := chi.NewRouter()
	gw.routes(mux)
	mux.ServeHTTP(rec, r)
	return rec
}

// policySeedCode decodes the error envelope's code.
func policySeedCode(t *testing.T, body string) string {
	t.Helper()
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &envelope), body)
	return envelope.Error.Code
}

// requirePolicySeedContents asserts each forwarded message's content.
func requirePolicySeedContents(t *testing.T, sent string, want ...string) {
	t.Helper()
	var doc struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal([]byte(sent), &doc))
	require.Len(t, doc.Messages, len(want), sent)
	for i := range want {
		require.JSONEq(t, want[i], string(doc.Messages[i].Content), "message %d of %s", i, sent)
	}
}

// policySeedRuntime is a runtime over an empty store whose reads all fail.
func policySeedRuntime(t *testing.T, mode PolicyMode) *PolicyRuntime {
	t.Helper()
	store := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	store.listErr = errors.New("synthetic policy store unavailable")
	return newTestRuntime(t, store, nil, mode)
}

// policySeedInvalidRuntime is an enforce runtime over an undecodable policy.
func policySeedInvalidRuntime(t *testing.T) *PolicyRuntime {
	t.Helper()
	store := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	store.add("org-a", adminstore.PolicyPipeline{ID: "invalid", OrgID: "org-a", Name: "invalid", Enabled: true, CurrentVersion: 1},
		map[int]string{1: "apiVersion: ypp/v1\nkind: Garbage\n"}, []adminstore.PolicyAttachment{chatAttachment(1)})
	return newTestRuntime(t, store, nil, PolicyModeEnforce)
}

// appliedActions lists the applied action of every decision, in order.
func appliedActions(decisions []policyDecision) []string {
	out := make([]string, len(decisions))
	for i, d := range decisions {
		out[i] = d.AppliedAction
	}
	return out
}

// --- frozen seeds -------------------------------------------------------------

const policySeedToolRequest = `{"model":"m","messages":[{"role":"tool","tool_call_id":"call_1","content":"badge-123"}]}`

// An edited message reaches the provider masked, on both response shapes.
func policySeedEditReachesProvider(t *testing.T) {
	t.Helper()
	const body = `{"model":"m","stream":%s,"vendor":9007199254740993,` + composedMessages + `}`
	for _, shape := range []struct{ name, stream string }{{"json", "false"}, {"sse", "true"}} {
		t.Run(shape.name, func(t *testing.T) {
			up, gw := policySeedChat(t, composedRuntime(t, "org-a", "chat", policyMessageYAML("enforce")))
			rec := policySeedChatPost(t, gw, fmt.Sprintf(body, shape.stream), nil)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			sent := up.bodiesSnapshot()
			require.Len(t, sent, 1)
			requirePolicySeedContents(t, sent[0], `"[REDACTED:badge:1]"`, `null`, `"[REDACTED:badge:2]"`)
			require.Contains(t, sent[0], `"vendor":9007199254740993`) // no float64 round trip
			require.Contains(t, sent[0], `"name":"get_weather","arguments":"{}"`)
			require.NotContains(t, sent[0], "badge-")
			if shape.stream == "true" {
				require.True(t, strings.HasSuffix(rec.Body.String(), "data: [DONE]\n\n"))
			}
		})
	}
}

// A body the policy did not edit reaches the provider with its meaning intact
// and the run is recorded as allow; the hook itself returns it byte for byte.
func policySeedUneditedForwarded(t *testing.T) {
	t.Helper()
	const body = `{"model":"m","vendor":9007199254740993,"messages":[{"role":"user","content":"clean"}]}`
	up, gw := policySeedChat(t, composedRuntime(t, "org-a", "chat", policyMessageYAML("enforce")))
	events, restore := fam01CaptureEvents(t)
	defer restore()

	rec := policySeedChatPost(t, gw, body, nil)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sent := up.bodiesSnapshot()
	require.Len(t, sent, 1)
	require.JSONEq(t, body, sent[0])
	require.Contains(t, sent[0], `"vendor":9007199254740993`) // no float64 round trip
	require.NotContains(t, sent[0], "[REDACTED")
	ev := fam01FindEvent(events(), "request.completed")
	require.NotNil(t, ev)
	require.Equal(t, []string{"allow"}, appliedActions(parseDecisions(t, ev.Policy)))
}

// A denial is terminal before any provider call and is recorded as denied.
func policySeedDenyBeforeUpstream(t *testing.T) {
	t.Helper()
	up, gw := policySeedChat(t, composedRuntime(t, "org-a", "chat", denyWordYAML("deny", "blocked-marker")))
	events, restore := fam01CaptureEvents(t)
	defer restore()

	rec := policySeedChatPost(t, gw, `{"model":"m","messages":[{"role":"user","content":"please say blocked-marker"}]}`, nil)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), policyDenyErrorCode)
	require.Contains(t, rec.Body.String(), "request blocked by organization policy")
	require.NotContains(t, rec.Body.String(), "blocked-marker")
	require.Empty(t, up.bodiesSnapshot())
	ev := fam01FindEvent(events(), "request.invalid")
	require.NotNil(t, ev)
	require.Equal(t, "chat", ev.Endpoint)
	require.Equal(t, []string{"deny"}, appliedActions(parseDecisions(t, ev.Policy)))
}

// Enforce mode refuses every folded spelling of the array, role or content key
// before any provider call, whatever else the request carries.
func policySeedFoldedKeysRefused(t *testing.T) {
	t.Helper()
	for _, tc := range []struct{ name, body string }{
		{"alias hides the only message", `{"model":"m","messages":[{"role":"tool","content":"badge-123","Content":"clean"}]}`},
		{"alias beside an edited message", `{"model":"m","messages":[{"role":"tool","content":"badge-9"},{"role":"tool","content":"badge-123","Content":"clean"}]}`},
		{"alias on a stream", `{"model":"m","stream":true,"messages":[{"role":"tool","content":"badge-123","Content":"clean"}]}`},
		{"uppercase alias", `{"model":"m","messages":[{"role":"tool","content":"badge-123","CONTENT":"clean"}]}`},
		{"folded array key", `{"model":"m","messages":[{"role":"tool","content":"badge-123"}],"Messages":[{"role":"tool","content":"clean"}]}`},
		{"role spelled twice", `{"model":"m","messages":[{"role":"tool","Role":"user","content":"clean"}]}`},
		{"alias spelled first", `{"model":"m","messages":[{"role":"tool","Content":"clean","content":"badge-123"}]}`},
		{"alias on a message carrying tool calls", `{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"badge-123","Content":"clean"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, gw := policySeedChat(t, composedRuntime(t, "org-a", "chat", policyMessageYAML("enforce")))
			requireRefusedBeforeUpstream(t, policySeedChatPost(t, gw, tc.body, nil), up.bodiesSnapshot())
		})
	}
}

// The same spelling reaches the provider untouched whenever no attached policy
// would enforce on it.
func policySeedFoldedKeyForwarded(t *testing.T) {
	t.Helper()
	const body = `{"model":"m","messages":[{"role":"tool","content":"badge-123","Content":"clean"}]}`
	for _, tc := range []struct{ name, yaml, runtimeMode string }{
		{"shadow policy", policyMessageYAML("shadow"), "enforce"},
		{"shadow runtime", policyMessageYAML("enforce"), "shadow"},
		{"post-upstream-only policy", r011PostUpstreamYAML(r011RedactStep("badge", "badge-[0-9]+")), "enforce"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := composedStore("org-a", "chat", tc.yaml)
			up, gw := policySeedChat(t, newTestRuntime(t, store, &fakePolicyVersions{}, PolicyMode(tc.runtimeMode)))
			rec := policySeedChatPost(t, gw, body, nil)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			sent := up.bodiesSnapshot()
			require.Len(t, sent, 1)
			require.Contains(t, sent[0], `"content":"badge-123","Content":"clean"`)
			require.NotContains(t, sent[0], "[REDACTED")
		})
	}
}

// builtin/compress promotes a message while the redaction edits the
// projection: whatever the order, the edit lands inside the block and the
// cache hint survives.
func policySeedCompressionComposition(t *testing.T) {
	t.Helper()
	hint, mask := policyStepsYAML(chatCompressStepYAML), policyMessageYAML("enforce")
	redact := r011RedactStep("badge", "badge-[0-9]+")
	for _, tc := range []struct {
		name  string
		yamls []string
	}{
		{"compress step then redact step", []string{policyStepsYAML(chatCompressStepYAML, redact)}},
		{"redact step then compress step", []string{policyStepsYAML(redact, chatCompressStepYAML)}},
		{"compress policy then redact policy", []string{hint, mask}},
		{"redact policy then compress policy", []string{mask, hint}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, gw := policySeedChat(t, composedRuntime(t, "org-a", "chat", tc.yamls...))
			rec := policySeedChatPost(t, gw, composedBody, nil)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			sent := up.bodiesSnapshot()
			require.Len(t, sent, 1)
			requireComposedBody(t, sent[0])
		})
	}
}

// builtin/compress alone leaves the promoted text as it found it.
func policySeedCompressionWithoutEdit(t *testing.T) {
	t.Helper()
	up, gw := policySeedChat(t, composedRuntime(t, "org-a", "chat", policyStepsYAML(chatCompressStepYAML)))
	rec := policySeedChatPost(t, gw, composedBody, nil)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	sent := up.bodiesSnapshot()
	require.Len(t, sent, 1)
	requirePolicySeedContents(t, sent[0], `"badge-9"`, `null`,
		`[{"cache_control":{"type":"ephemeral"},"text":"badge-123","type":"text"}]`)
	require.Contains(t, sent[0], `"vendor":9007199254740993`)
}

// The native Messages surface shares the boundary: the edit lands inside the
// promoted block, and a folded alias is refused before the provider.
func policySeedNativeMessages(t *testing.T) {
	t.Helper()
	up := newPolicyUpstream(t)
	gw := nativeMessagesGateway(t, up.srv.URL)
	gw.policyRuntime = composedRuntime(t, testOrg, "messages", policyStepsYAML(compressStepYAML), policyMessageYAML("enforce"))
	const body = `{"model":"claude-3-5-sonnet","max_tokens":8,`

	t.Run("edit lands in the promoted block", func(t *testing.T) {
		rec := postMessagesForOrg(t, gw, body+`"system":"You are careful.","messages":[{"role":"user","content":"badge-9"},{"role":"user","content":"badge-123"}]}`, testOrg)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		sent := up.bodiesSnapshot()
		require.Len(t, sent, 1)
		require.NotContains(t, sent[0], "badge-")
		require.Equal(t, 2, strings.Count(sent[0], `"cache_control"`), "system and last message keep their hint:\n%s", sent[0])
		require.Contains(t, sent[0], `"system":[{"cache_control":{"type":"ephemeral"},"text":"You are careful.","type":"text"}]`)
		require.Contains(t, sent[0], `"content":"[REDACTED:badge:1]"`)
	})

	t.Run("folded alias refused", func(t *testing.T) {
		refused := newPolicyUpstream(t)
		gw2 := nativeMessagesGateway(t, refused.srv.URL)
		gw2.policyRuntime = nativeMessagesMaskRuntime(t)
		rec := postMessagesForOrg(t, gw2, body+`"messages":[{"role":"user","content":"badge-123","Content":"clean"}]}`, testOrg)

		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), policyDenyErrorCode)
		require.NotContains(t, rec.Body.String(), "badge-123")
		require.Empty(t, refused.bodiesSnapshot())
	})
}

// The completions and responses surfaces carry no messages array: an
// enforcing policy still runs on the raw body and answers the same denial.
func policySeedSurfacesWithoutMessages(t *testing.T) {
	t.Helper()
	u := newRT02Upstream(t)
	openAI := resolver.ModelInfo{ModelName: "m-openai", Provider: "openai", UpstreamURL: u.srv.URL, Enabled: true}
	gw := rt02RouteGateway(t, u, nil, openAI, true)
	store := newFakePolicyStore()
	store.add("org-a", adminstore.PolicyPipeline{ID: "surface-deny", OrgID: "org-a", Name: "surface-deny", Enabled: true, CurrentVersion: 1},
		map[int]string{1: denyWordYAML("surface-deny", "blocked-marker")},
		[]adminstore.PolicyAttachment{{ModelPattern: "*", Endpoint: "completions", Priority: 1}, {ModelPattern: "*", Endpoint: "responses", Priority: 1}})
	gw.policyRuntime = newTestRuntime(t, store, &fakePolicyVersions{}, PolicyModeEnforce)

	for _, tc := range []struct{ name, path, dirty, clean string }{
		{"completions", "/v1/completions", `{"model":"alias-x","prompt":"please say blocked-marker"}`, `{"model":"alias-x","prompt":"hello"}`},
		{"responses", "/v1/responses", `{"model":"alias-x","input":"please say blocked-marker"}`, `{"model":"alias-x","input":"hello"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := u.totalCalls()
			denied := rt02Serve(t, gw, tc.path, tc.dirty)
			require.Equal(t, http.StatusBadRequest, denied.Code, denied.Body.String())
			require.Contains(t, denied.Body.String(), policyDenyErrorCode)
			require.Equal(t, before, u.totalCalls(), "a denied request must not reach the provider")

			allowed := rt02Serve(t, gw, tc.path, tc.clean)
			require.Equal(t, http.StatusOK, allowed.Code, allowed.Body.String())
			require.Equal(t, before+1, u.totalCalls())
		})
	}
}

// A body mutator leaving a message content the policy's string cannot be
// placed in is refused: only the exact compress block is patched. The
// registered test/set-body step stands in for a body-exposed callout.
func policySeedUnpatchableContent(t *testing.T) {
	t.Helper()
	const block = `[{"cache_control":{"type":"ephemeral"},"text":"badge-123","type":"text"}]`
	for _, tc := range []struct {
		name, content string
		patchable     bool
	}{
		{name: "the form builtin/compress writes", content: block, patchable: true},
		{name: "empty block array", content: `[]`},
		{name: "block without the cache hint", content: `[{"text":"badge-123","type":"text"}]`},
		{name: "block of another type", content: `[{"cache_control":{"type":"ephemeral"},"text":"badge-123","type":"image"}]`},
		{name: "block text is not a string", content: `[{"cache_control":{"type":"ephemeral"},"text":null,"type":"text"}]`},
		{name: "second text spelling keeps the badge", content: `[{"Text":"badge-123","cache_control":{"type":"ephemeral"},"text":"badge-123","type":"text"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := `{"model":"m","messages":[{"role":"tool","tool_call_id":"call_1","content":` + tc.content + `}]}`
			rt := composedRuntime(t, "org-a", "chat", policyStepsYAML(setBodyStepYAML(wire)), policyMessageYAML("enforce"))
			registerSetBodyStep(t, rt)
			up, gw := policySeedChat(t, rt)
			rec := policySeedChatPost(t, gw, policySeedToolRequest, nil)

			sent := up.bodiesSnapshot()
			if !tc.patchable {
				requireRefusedBeforeUpstream(t, rec, sent)
				return
			}
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Len(t, sent, 1)
			requirePolicySeedContents(t, sent[0], `[{"cache_control":{"type":"ephemeral"},"text":"[REDACTED:badge:1]","type":"text"}]`)
		})
	}
}

// A body mutator leaving a document the edited message no longer matches is
// refused: the policy's string would otherwise travel beside its original.
func policySeedUnpatchableDocument(t *testing.T) {
	t.Helper()
	const message = `{"role":"tool","tool_call_id":"call_1","content":"badge-123"}`
	for _, tc := range []struct{ name, wire string }{
		{"empty message array", `{"messages":[]}`},
		{"not json", `not json`},
		{"array key spelled twice", `{"messages":[` + message + `],"Messages":[]}`},
		{"content spelled twice", `{"messages":[{"role":"tool","tool_call_id":"call_1","content":"badge-123","Content":"clean"}]}`},
		{"role moved", `{"messages":[{"role":"assistant","tool_call_id":"call_1","content":"badge-123"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := composedRuntime(t, "org-a", "chat", policyStepsYAML(setBodyStepYAML(tc.wire)), policyMessageYAML("enforce"))
			registerSetBodyStep(t, rt)
			up, gw := policySeedChat(t, rt)
			requireRefusedBeforeUpstream(t, policySeedChatPost(t, gw, policySeedToolRequest, nil), up.bodiesSnapshot())
		})
	}
}

// No shipped step changes the projected message count or role; the merge
// contract for such an edit is pinned at the function boundary.
func policySeedProjectionShapeChanged(t *testing.T) {
	t.Helper()
	const body = `{"messages":[{"role":"user","content":"fixture"}]}`
	before := []pipeline.Message{{Role: "user", Content: "fixture"}}
	for _, tc := range []struct {
		name    string
		after   []pipeline.Message
		wantErr string
	}{
		{"policy added a message", []pipeline.Message{{Role: "user", Content: "masked"}, {Role: "user", Content: "x"}}, errProjectionInconsistent},
		{"policy dropped a message", []pipeline.Message{}, errProjectionInconsistent},
		{"policy changed the role", []pipeline.Message{{Role: "assistant", Content: "masked"}}, errProjectionMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mergePolicyMessageContent([]byte(body), before, tc.after)
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, got)
		})
	}
}

// The hook itself forwards what no attached policy refuses: a request without
// an org, an off or absent runtime, and a body the HTTP surfaces never pass it.
func policySeedHookBoundary(t *testing.T) {
	t.Helper()
	const body = `{"messages":[{"role":"user","content":"badge-123"}]}`
	for _, tc := range []struct {
		name, body, org string
		gw              *gateway
	}{
		{"no org", body, "", testHookGateway(composedRuntime(t, "org-a", "chat", policyMessageYAML("enforce")))},
		{"off runtime", body, "org-a", testHookGateway(policySeedRuntime(t, PolicyModeOff))},
		{"nil runtime", body, "org-a", testHookGateway(nil)},
		{"not json", `not json`, "org-a", testHookGateway(composedRuntime(t, "org-a", "chat", policyMessageYAML("enforce")))},
		{"no messages", `{"model":"m","prompt":"x"}`, "org-a", testHookGateway(composedRuntime(t, "org-a", "chat", policyMessageYAML("enforce")))},
		{"unedited body", `{"model":"m", "vendor":9007199254740993,"messages":[{"role":"tool","tool_call_id":"abc","content":"clean"}]}`, "org-a",
			testHookGateway(composedRuntime(t, "org-a", "chat", policyMessageYAML("enforce")))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, r := policyRequest(tc.body)
			r.Header.Set("X-Org-Id", tc.org)
			got, _, ok := tc.gw.policyPreUpstream(w, r, "chat", "m", "openai", []byte(tc.body))

			require.True(t, ok, w.Body.String())
			require.Equal(t, http.StatusOK, w.Code)
			requireSameBytes(t, tc.body, string(got))
		})
	}
}

// An org without a usable policy snapshot is refused in enforce mode with the
// code naming the cause and nothing from the store; shadow still proceeds.
func policySeedUnavailablePolicy(t *testing.T) {
	t.Helper()
	const body = `{"model":"m","messages":[{"role":"user","content":"hello"}]}`
	for _, tc := range []struct {
		name, code string
		refused    bool
		rt         *PolicyRuntime
	}{
		{"cold store under fail-closed", "policy_temporarily_unavailable", true, policySeedRuntime(t, PolicyModeEnforce)},
		{"invalid configuration", "policy_configuration_unavailable", true, policySeedInvalidRuntime(t)},
		{"cold store under shadow", "", false, policySeedRuntime(t, PolicyModeShadow)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, gw := policySeedChat(t, tc.rt)
			rec := policySeedChatPost(t, gw, body, nil)

			require.NotContains(t, rec.Body.String(), "synthetic policy store unavailable")
			require.NotContains(t, rec.Body.String(), "kind: Garbage")
			if !tc.refused {
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Len(t, up.bodiesSnapshot(), 1)
				return
			}
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			require.Equal(t, tc.code, policySeedCode(t, rec.Body.String()))
			require.Empty(t, up.bodiesSnapshot())
		})
	}
}

// The untrusted judge marker is refused before any provider call on every
// runtime state, with the cold availability outcome kept ahead of it.
func policySeedJudgeMarker(t *testing.T) {
	t.Helper()
	const marker = "marker-secret-canary"
	const body = `{"model":"m","messages":[{"role":"user","content":"hello"}]}`
	for _, tc := range []struct {
		name, code string
		status     int
		rt         *PolicyRuntime
	}{
		{"healthy snapshot", "judge_reentry_unsupported", http.StatusBadRequest, composedRuntime(t, "org-a", "chat", policyMessageYAML("enforce"))},
		{"cold store under fail-closed", "policy_temporarily_unavailable", http.StatusServiceUnavailable, policySeedRuntime(t, PolicyModeEnforce)},
		{"invalid configuration", "policy_configuration_unavailable", http.StatusServiceUnavailable, policySeedInvalidRuntime(t)},
		{"off runtime", "judge_reentry_unsupported", http.StatusBadRequest, policySeedRuntime(t, PolicyModeOff)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up, gw := policySeedChat(t, tc.rt)
			rec := policySeedChatPost(t, gw, body, map[string]string{"X-Yabanin-Judge": marker})

			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Equal(t, tc.code, policySeedCode(t, rec.Body.String()))
			require.NotContains(t, rec.Body.String(), marker)
			require.Empty(t, up.bodiesSnapshot())
		})
	}

	t.Run("no org", func(t *testing.T) {
		w, r := policyRequest(body)
		r.Header.Set("X-Org-Id", "")
		r.Header.Set("X-Yabanin-Judge", marker)
		_, _, ok := testHookGateway(composedRuntime(t, "org-a", "chat", policyMessageYAML("enforce"))).
			policyPreUpstream(w, r, "chat", "m", "openai", []byte(body))

		require.False(t, ok)
		require.Contains(t, w.Body.String(), "judge_reentry_unsupported")
		require.NotContains(t, w.Body.String(), marker)
	})
}

// An enforcing route hint rides the request out of the hook; shadow leaves none.
func policySeedRouteHint(t *testing.T) {
	t.Helper()
	const body = `{"messages":[{"role":"user","content":"hi"}]}`
	for _, tc := range []struct {
		name     string
		mode     PolicyMode
		hint     string
		findings int
	}{
		{"enforce stamps the hint", PolicyModeEnforce, "anthropic", 1},
		{"shadow leaves no hint", PolicyModeShadow, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakePolicyStore()
			store.add("org-a", adminstore.PolicyPipeline{ID: "hint", OrgID: "org-a", Name: "hint", Enabled: true, CurrentVersion: 1},
				map[int]string{1: routeHintYAML("seed-hint", "anthropic")}, []adminstore.PolicyAttachment{chatAttachment(1)})
			w, r := policyHookRequest(body)
			_, event, ok := testHookGateway(newTestRuntime(t, store, &fakePolicyVersions{}, tc.mode)).
				policyPreUpstream(w, r, "chat", "m", "openai", []byte(body))

			require.True(t, ok, w.Body.String())
			require.Equal(t, tc.hint, routehint.HintFrom(r.Context()))
			decisions := parseDecisions(t, event)
			require.Len(t, decisions, 1)
			require.Len(t, decisions[0].Findings, tc.findings)
			for _, finding := range decisions[0].Findings {
				require.Equal(t, routehint.FindingCategory, finding.Category)
			}
		})
	}
}
