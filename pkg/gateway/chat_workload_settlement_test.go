package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/labels"
	"github.com/reireirei/yabanin/pkg/requestid"
)

func TestChatWorkloadSettlementSharedParent(t *testing.T) {
	up := newRT03Upstream(t, nil)
	gw := goldenChatGateway(t, up.srv.URL)
	capture := captureAll(t)
	inherited := labels.Set{"owner": "finance"}
	parent := withLabels(t.Context(), labels.Result{Labels: inherited})

	cases := []struct {
		session string
		headers map[string]string
		want    map[string]string
	}{
		{
			"explicit",
			map[string]string{"X-Agent-Id": "reporter", "X-Yabanin-Workload": "quarterly"},
			map[string]string{"owner": "finance", "workload": "quarterly"},
		},
		{
			"team",
			map[string]string{"X-Team-Id": "tax", "X-Yabanin-Task": "returns"},
			map[string]string{"owner": "finance", "workload": "team:tax.task:returns"},
		},
		{
			"batch",
			map[string]string{"X-Yabanin-Task": "batch-2"},
			map[string]string{"owner": "finance", "workload": "task:batch-2"},
		},
		{"unattributed", nil, map[string]string{"owner": "finance"}},
	}
	for _, tc := range cases {
		r := httptest.NewRequestWithContext(parent, http.MethodPost, "/v1/chat/completions", strings.NewReader(goldenChatBody))
		r.Header.Set("X-Org-Id", testOrg)
		r.Header.Set("X-Session-Id", tc.session)
		for name, value := range tc.headers {
			r.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		gw.chatCompletions(rec, r)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "ok-from-gpt-4o")
	}
	require.Equal(t, len(cases), up.totalCalls())
	require.Equal(t, labels.Set{"owner": "finance"}, inherited)
	events := capture.all()
	require.Len(t, events, len(cases))
	for i, tc := range cases {
		require.Equal(t, "request.completed", events[i].EventType)
		require.NotEmpty(t, events[i].InvocationID)
		require.Equal(t, tc.session, events[i].SessionID)
		require.Equal(t, tc.want, events[i].Labels)
	}
}

func TestChatWorkloadSettlementUnattributed(t *testing.T) {
	up := newRT03Upstream(t, nil)
	gw := goldenChatGateway(t, up.srv.URL)
	capture := captureAll(t)
	ctx := withLabels(t.Context(), labels.Result{})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(goldenChatBody))
	r.Header.Set("X-Org-Id", testOrg)
	rec := httptest.NewRecorder()
	gw.chatCompletions(rec, r)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, up.totalCalls())
	events := capture.all()
	require.Len(t, events, 1)
	require.Equal(t, "request.completed", events[0].EventType)
	require.Equal(t, map[string]string{}, events[0].Labels)
}

func TestChatWorkloadSettlementStreamJudge(t *testing.T) {
	ledger := presetWorkloadLedger(t, 1_000_000)
	// A messages document in the prefix gives the input judge a real turn to inspect.
	up := seedStreamAnswer(t, seedStreamFrame(goldenChatBody)+seedStreamDone)
	gw := goldenChatGateway(t, up.srv.URL)
	const verdict = `{"choices":[{"message":{"content":"{\"findings\":[]}"}}],` +
		`"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`
	judgeUp := &judgeHopUpstream{t: t, status: http.StatusOK, body: verdict}
	client, _ := newJudgeHopClient(t, judgeUp, nil)
	store := newFakePolicyStore()
	doc := strings.NewReplacer(
		"pre_upstream", "stream_prefix",
		"$(sovereign-classifier)", "gpt-4o-mini",
	).Replace(orgJudgeYAML("inspect", "org:inspect@active"))
	store.add(testOrg, adminstore.PolicyPipeline{
		ID: "inspect", OrgID: testOrg, Name: "inspect", Enabled: true, CurrentVersion: 1,
	}, map[int]string{1: doc}, []adminstore.PolicyAttachment{chatAttachment(1)})
	studio := newFakePromptStudio()
	studio.setPrompt(testOrg, "inspect@active", "Inspect {{ .Input }}")
	gw.policyRuntime = wiredRuntime(t, store, &fakePolicyVersions{}, studio, client)
	capture := captureAll(t)

	const episode = "workload-stream-judge"
	releaseHopEpisodes(t, episode)
	ctx := requestid.NewContext(t.Context(), requestid.ID(episode))
	ctx = withLabels(ctx, labels.Result{Labels: labels.Set{"owner": "finance"}})
	body := string(streamBody(t, "gpt-4o", "return a chat document"))
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("X-Org-Id", testOrg)
	r.Header.Set("X-Agent-Id", "reporter")
	rec := httptest.NewRecorder()
	gw.chatCompletions(rec, r)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "golden-chat")
	require.Contains(t, rec.Body.String(), "data: [DONE]")
	require.Equal(t, 1, up.totalCalls())
	require.Equal(t, int64(1), judgeUp.hits.Load())
	events := capture.all()
	require.Len(t, events, 2)
	require.Equal(t, "policy_judge", events[0].Endpoint)
	require.Empty(t, events[0].Error)
	require.Positive(t, events[0].EstimatedCostUSD)
	require.Equal(t, map[string]string{"owner": "finance"}, events[0].Labels)
	require.Zero(t, ledger.Spent(testOrg, "agent:reporter"))
	require.NotEqual(t, events[0].InvocationID, events[1].InvocationID)
	require.Equal(t, "chat.completions", events[1].Endpoint)
	require.Equal(t, "request.completed", events[1].EventType)
	require.Equal(t, map[string]string{
		"owner": "finance", "workload": "agent:reporter",
		"trace_completeness": `{"v":1,"c":"unknown"}`,
	}, events[1].Labels)
}
