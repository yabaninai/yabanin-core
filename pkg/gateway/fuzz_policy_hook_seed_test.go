package cli

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/gateway/internal/routehint"
	"github.com/stretchr/testify/require"
)

func hookReplayErrorCode(t *testing.T, body string) string {
	t.Helper()
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		t.Fatalf("decode hook refusal: %v; body=%s", err, body)
	}
	return envelope.Error.Code
}

func fuzzSeedPolicyHookSeedReplay(f *fuzzSeedRegistrar) {
	for seed := byte(1); seed <= 7; seed++ {
		f.Add([]byte{seed})
	}
	f.Fuzz(func(t *testing.T, seed []byte) {
		t.Helper()
		if len(seed) != 1 {
			t.Skip()
		}
		replay, ok := policyHookReplaySeeds[seed[0]]
		if !ok {
			t.Skip()
		}
		replay(t)
	})
}

var policyHookReplaySeeds = map[byte]func(*testing.T){
	1: replayColdStoreRefusal,
	2: replayInvalidConfigurationRefusal,
	3: replayColdJudgeRefusal,
	4: replayAllowedBodyWithoutOrg,
	5: replayPolicyDeny,
	6: replayRouteHint,
	7: replayWarmJudgeRefusal,
}

func replayColdStoreRefusal(t *testing.T) {
	t.Helper()
	const body = `{"model":"m","messages":[{"role":"user","content":"safe"}]}`
	store := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	store.listErr = errors.New("fixture store unavailable")
	rt := newTestRuntime(t, store, nil, PolicyModeEnforce)
	w, r := policyRequest(body)
	got, event, ok := testHookGateway(rt).policyPreUpstream(w, r, "chat", "m", "openai", []byte(body))
	if ok || w.Code != http.StatusServiceUnavailable || hookReplayErrorCode(t, w.Body.String()) != "policy_temporarily_unavailable" {
		t.Fatalf("cold refusal = ok:%v status:%d body:%s", ok, w.Code, w.Body.String())
	}
	if string(got) != body || event != "" || store.listCalls.Load() != 1 {
		t.Fatalf("cold outcome body=%q event=%q store_reads=%d", got, event, store.listCalls.Load())
	}
}

func replayInvalidConfigurationRefusal(t *testing.T) {
	t.Helper()
	const body = `{"model":"m","messages":[{"role":"user","content":"safe"}]}`
	store := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	store.add(testOrg, adminstore.PolicyPipeline{ID: "broken", OrgID: testOrg, Name: "broken", Enabled: true, CurrentVersion: 1},
		map[int]string{1: "apiVersion: ypp/v1\nkind: Garbage\n"}, []adminstore.PolicyAttachment{chatAttachment(1)})
	w, r := policyRequest(body)
	got, event, ok := testHookGateway(newTestRuntime(t, store, nil, PolicyModeEnforce)).policyPreUpstream(w, r, "chat", "m", "openai", []byte(body))
	if ok || w.Code != http.StatusServiceUnavailable || hookReplayErrorCode(t, w.Body.String()) != "policy_configuration_unavailable" {
		t.Fatalf("configuration refusal = ok:%v status:%d body:%s", ok, w.Code, w.Body.String())
	}
	if string(got) != body || event != "" || store.listCalls.Load() != 1 || strings.Contains(w.Body.String(), "kind: Garbage") {
		t.Fatalf("configuration outcome body=%q event=%q store_reads=%d response=%q", got, event, store.listCalls.Load(), w.Body.String())
	}
}

func replayColdJudgeRefusal(t *testing.T) {
	t.Helper()
	const body = `{"model":"m","messages":[{"role":"user","content":"safe"}]}`
	store := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	store.listErr = errors.New("fixture store unavailable")
	w, r := policyRequest(body)
	r.Header.Set("X-Yabanin-Judge", "seed-marker")
	rt := newTestRuntime(t, store, nil, PolicyModeEnforce)
	got, event, ok := testHookGateway(rt).policyPreUpstream(w, r, "chat", "m", "openai", []byte(body))
	if ok || w.Code != http.StatusServiceUnavailable || hookReplayErrorCode(t, w.Body.String()) != "policy_temporarily_unavailable" {
		t.Fatalf("cold judge refusal = ok:%v status:%d body:%s", ok, w.Code, w.Body.String())
	}
	if string(got) != body || event != "" || store.listCalls.Load() != 1 || strings.Contains(w.Body.String(), "seed-marker") {
		t.Fatalf("judge outcome body=%q event=%q store_reads=%d response=%q", got, event, store.listCalls.Load(), w.Body.String())
	}
}

func replayWarmJudgeRefusal(t *testing.T) {
	t.Helper()
	const body = `{"model":"m","messages":[{"role":"user","content":"safe"}]}`
	const marker = "warm-judge-marker-seed"
	store := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	rt := newTestRuntime(t, store, nil, PolicyModeEnforce)
	events := captureEvents(t)
	gw := testHookGateway(rt)
	warmW, warmR := policyRequest(body)
	warmBody, warmEvent, warmOK := gw.policyPreUpstream(warmW, warmR, "chat", "m", "openai", []byte(body))
	require.True(t, warmOK)
	require.Equal(t, http.StatusOK, warmW.Code)
	if string(warmBody) != body {
		t.Fatalf("warm hook changed request bytes: got %q, want %q", warmBody, body)
	}
	require.Empty(t, warmEvent)
	require.EqualValues(t, 1, store.listCalls.Load())
	w, r := policyRequest(body)
	r.Header.Set("X-Yabanin-Judge", marker)
	got, event, ok := gw.policyPreUpstream(w, r, "chat", "m", "openai", []byte(body))
	require.False(t, ok)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Equal(t, "judge_reentry_unsupported", hookReplayErrorCode(t, w.Body.String()))
	if string(got) != body {
		t.Fatalf("judge refusal changed request bytes: got %q, want %q", got, body)
	}
	require.Empty(t, event)
	require.EqualValues(t, 1, store.listCalls.Load())
	require.Empty(t, events())
	require.NotContains(t, w.Body.String(), marker)
}

func replayAllowedBodyWithoutOrg(t *testing.T) {
	t.Helper()
	const body = ` {"model":"m","vendor":9007199254740993,"messages":[{"role":"user","content":"safe"}]} `
	store := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	w, r := policyRequest(body)
	r.Header.Del("X-Org-Id")
	got, event, ok := testHookGateway(newTestRuntime(t, store, nil, PolicyModeEnforce)).policyPreUpstream(w, r, "chat", "m", "openai", []byte(body))
	if !ok || w.Code != http.StatusOK || event != "" || string(got) != body || store.listCalls.Load() != 0 {
		t.Fatalf("unscoped allow = ok:%v status:%d event:%q body:%q store_reads:%d", ok, w.Code, event, got, store.listCalls.Load())
	}
}

func replayPolicyDeny(t *testing.T) {
	t.Helper()
	const body = `{"messages":[{"role":"user","content":"deny-seed-marker"}]}`
	store := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	store.add(testOrg, adminstore.PolicyPipeline{ID: "deny", OrgID: testOrg, Name: "deny", Enabled: true, CurrentVersion: 1},
		map[int]string{1: denyWordYAML("deny", "deny-seed-marker")}, []adminstore.PolicyAttachment{chatAttachment(1)})
	events := captureEvents(t)
	w, r := policyRequest(body)
	got, event, ok := testHookGateway(newTestRuntime(t, store, nil, PolicyModeEnforce)).policyPreUpstream(w, r, "chat", "m", "openai", []byte(body))
	if ok || w.Code != http.StatusBadRequest || hookReplayErrorCode(t, w.Body.String()) != policyDenyErrorCode {
		t.Fatalf("policy deny = ok:%v status:%d body:%s", ok, w.Code, w.Body.String())
	}
	if string(got) != body || store.listCalls.Load() != 1 || len(parseDecisions(t, event)) != 1 {
		t.Fatalf("deny outcome body=%q event=%q store_reads=%d", got, event, store.listCalls.Load())
	}
	decisions := parseDecisions(t, event)
	if decisions[0].Verdict != "deny" || len(events()) != 1 || events()[0].EventType != "request.invalid" {
		t.Fatalf("denial effects decisions=%+v events=%+v", decisions, events())
	}
}

func replayRouteHint(t *testing.T) {
	t.Helper()
	const body = `{"messages":[{"role":"user","content":"safe"}]}`
	store := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	store.add(testOrg, adminstore.PolicyPipeline{ID: "hint", OrgID: testOrg, Name: "hint", Enabled: true, CurrentVersion: 1},
		map[int]string{1: routeHintYAML("hint", "anthropic")}, []adminstore.PolicyAttachment{chatAttachment(1)})
	gw, primary := hintChainGateway(newTestRuntime(t, store, nil, PolicyModeEnforce), hintProviderResolver{providerByModel: map[string]string{"secondary": "anthropic", "tertiary": "meta"}})
	w, r := policyRequest(body)
	got, event, ok := gw.policyPreUpstream(w, r, "chat", "m", "openai", []byte(body))
	require.True(t, ok, w.Body.String())
	require.Equal(t, http.StatusOK, w.Code)
	if string(got) != body {
		t.Fatalf("route hint changed request bytes: got %q, want %q", got, body)
	}
	require.Equal(t, "anthropic", routehint.HintFrom(r.Context()))
	require.EqualValues(t, 1, store.listCalls.Load())
	decisions := parseDecisions(t, event)
	require.Len(t, decisions, 1)
	require.Len(t, decisions[0].Findings, 1)
	require.Equal(t, routehint.FindingCategory, decisions[0].Findings[0].Category)
	require.Equal(t, []string{"anthropic", "openai", "meta"}, providersOf(t, gw, r.Context(), primary))
}
