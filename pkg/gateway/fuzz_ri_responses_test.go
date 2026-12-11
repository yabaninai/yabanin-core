package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/stretchr/testify/require"
)

func fuzzRiGapResponses(f *fuzzSeedRegistrar) {
	riGapDispatch(f, riGapAliasDenied, riGapPoolMissing, riGapForeignHint, riGapHistoryDown, riGapBadUpstream,
		riGapStartDown, riGapDefaultProvider, riGapPolicyDenies, riGapSuccessWithheld, riGapProviderError,
		riGapShortSuccess, riGapShortError, riGapLostJSON, riGapLostStream)
}

func riGapAliasDenied(t *testing.T, text string) {
	t.Helper()
	u := newRT02Upstream(t)
	target := resolver.ModelInfo{ModelName: "alias-target", Provider: "openai", UpstreamURL: u.srv.URL, Alias: "alias-x", Enabled: true}
	gw := rt02RouteGateway(t, u, &rt02Access{deny: map[string]bool{"alias-target": true}}, target, true)
	rec := rt02Serve(t, gw, "/v1/responses", `{"model":"alias-x","input":"`+text+`"}`)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), "not allowed")
	require.Zero(t, u.totalCalls())
}

func riGapRefusedGateway(t *testing.T) (*gateway, *atomic.Int32) {
	t.Helper()
	u, hits := g4JSONUpstream(t, http.StatusOK, g6ResponsesSuccess)
	return g6NativeResponsesGateway(t, u.URL), hits
}

func riGapCheckRefusal(t *testing.T, gw *gateway, hits *atomic.Int32, code int, message string) {
	t.Helper()
	rec := postResponses(t, gw, nativeResponsesOutcomeBody(false))
	require.Equal(t, code, rec.Code)
	require.Contains(t, rec.Body.String(), message)
	require.Zero(t, hits.Load())
	require.Empty(t, g6FactsStore(gw).admitted)
}

func riGapPoolMissing(t *testing.T, _ string) {
	t.Helper()
	gw, hits := riGapRefusedGateway(t)
	gw.pool = nil
	riGapCheckRefusal(t, gw, hits, http.StatusBadGateway, "upstream is not configured")
}

func riGapForeignHint(t *testing.T, text string) {
	t.Helper()
	gw, hits := riGapRefusedGateway(t)
	rec := g6PostResponsesWithHint(t, gw, `{"model":"m","input":"`+text+`"}`, "meta")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "meta")
	require.Zero(t, hits.Load())
}

func riGapHistoryDown(t *testing.T, _ string) {
	t.Helper()
	gw, hits := riGapRefusedGateway(t)
	gw.admission = historyOnlyController(t, stubHistoryProbe{state: budget.HistoryStateWriteUnavailable}, budget.HistoryModeReject)
	riGapCheckRefusal(t, gw, hits, http.StatusServiceUnavailable, "history_unavailable")
}

func riGapBadUpstream(t *testing.T, _ string) {
	t.Helper()
	gw, hits := riGapRefusedGateway(t)
	gw.res = stubModelResolver{"m": {ModelName: "m", Provider: "openai", Enabled: true, UpstreamURL: g4BadURL}}
	riGapCheckRefusal(t, gw, hits, http.StatusBadGateway, "failed to initialise upstream client")
}

func riGapStartDown(t *testing.T, _ string) {
	t.Helper()
	gw, hits := riGapRefusedGateway(t)
	g6FactsStore(gw).admitErr = errG6Admit
	riGapCheckRefusal(t, gw, hits, http.StatusServiceUnavailable, "history_unavailable")
}

func riGapDefaultProvider(t *testing.T, text string) {
	t.Helper()
	var path atomic.Value
	body := `{"id":"` + text + `"}`
	u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path.Store(r.URL.Path)
		w.Header().Set("Content-Type", "")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(u.Close)
	gw := g6NativeResponsesGateway(t, u.URL)
	gw.res = &g7FlapResolver{
		first: resolver.ModelInfo{ModelName: "m", Provider: "openai", UpstreamURL: u.URL, Enabled: true},
		next:  resolver.ModelInfo{ModelName: "m", UpstreamURL: u.URL, Enabled: true},
	}
	rec := postResponses(t, gw, nativeResponsesOutcomeBody(false))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "/v1/responses", path.Load())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Equal(t, body, rec.Body.String())
}

func riGapPolicyDenies(t *testing.T, text string) {
	t.Helper()
	body := strings.Replace(g6ResponsesSuccess, "hello", "privateword "+text, 1)
	u, hits := g4JSONUpstream(t, http.StatusOK, body)
	gw := g6NativeResponsesGateway(t, u.URL)
	s := newFakePolicyStore()
	s.add("org-test", adminstore.PolicyPipeline{ID: "deny", Name: "deny", OrgID: "org-test", Enabled: true, CurrentVersion: 1},
		map[int]string{1: n03p6t09PostDenyYAML("deny-private", "privateword")}, []adminstore.PolicyAttachment{g6ResponsesAttachment("responses")})
	gw.policyRuntime = newTestRuntime(t, s, &fakePolicyVersions{}, PolicyModeEnforce)
	g6FactsStore(gw).factsErr = errG6Facts
	rec := postResponses(t, gw, nativeResponsesOutcomeBody(false))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "response blocked by organization policy")
	require.NotContains(t, rec.Body.String(), "privateword")
	require.EqualValues(t, 1, hits.Load())
	require.Equal(t, 1, g6FactsStore(gw).factsCalls)
	require.Empty(t, g6FactsStore(gw).facts)
}

func riGapSuccessWithheld(t *testing.T, text string) {
	t.Helper()
	u, hits := g4JSONUpstream(t, http.StatusOK, strings.Replace(g6ResponsesSuccess, "hello", text, 1))
	gw := g6NativeResponsesGateway(t, u.URL)
	g6FactsStore(gw).factsErr = errG6Facts
	rec := postResponses(t, gw, nativeResponsesOutcomeBody(false))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Contains(t, rec.Body.String(), "accounting_commit_failed")
	require.NotContains(t, rec.Body.String(), text)
	require.EqualValues(t, 1, hits.Load())
	require.Equal(t, 1, g6FactsStore(gw).factsCalls)
}

func riGapProviderError(t *testing.T, text string) {
	t.Helper()
	body := `{"error":{"message":"` + text + `"}}`
	u, hits := g4JSONUpstream(t, http.StatusTooManyRequests, body)
	gw := g6NativeResponsesGateway(t, u.URL)
	g6FactsStore(gw).factsErr = errG6Facts
	rec := postResponses(t, gw, nativeResponsesOutcomeBody(false))
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.JSONEq(t, body, rec.Body.String())
	require.EqualValues(t, 1, hits.Load())
	require.Equal(t, 1, g6FactsStore(gw).factsCalls)
}

func riGapShortSuccess(t *testing.T, text string) {
	t.Helper()
	riGapShortBody(t, http.StatusOK, `{"id":"`+text+`"}`)
}

func riGapShortError(t *testing.T, text string) {
	t.Helper()
	riGapShortBody(t, http.StatusUnprocessableEntity, `{"error":"`+text+`"}`)
}

func riGapShortBody(t *testing.T, status int, body string) {
	t.Helper()
	var fixture bodyBoundsFixture
	u := newBodyBoundsServer(t, fixture.serveShortRead(t, status, []byte(body), len(body)-3))
	s, capture := &fakeInvocationStore{}, &bodyBoundsEvents{}
	gw := bodyBoundsResponsesGateway(t, u.URL, s, capture)
	rec := postResponses(t, gw, nativeResponsesOutcomeBody(false))
	assertRefusalNotPayable(t, rec, s, capture, &fixture, "failed to read upstream response")
}

func riGapLostJSON(t *testing.T, _ string) {
	t.Helper()
	riGapLostReply(t, false)
}

func riGapLostStream(t *testing.T, _ string) {
	t.Helper()
	riGapLostReply(t, true)
}

func riGapLostReply(t *testing.T, stream bool) {
	t.Helper()
	var arrivals atomic.Int32
	u := httptest.NewServer(closeAfterNativeRequest(t, &arrivals))
	t.Cleanup(u.Close)
	s, capture := &fakeInvocationStore{}, &bodyBoundsEvents{}
	rec := postNativeOutcome(t, "responses", stream, u.URL, s, capture)
	assertNativeGatewayError(t, rec, "false")
	assertNativeAdmissionOnly(t, s, capture)
	require.EqualValues(t, 1, arrivals.Load())
}
