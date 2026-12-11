package cli

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	apierrors "github.com/reireirei/yabanin/pkg/errors"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/stretchr/testify/require"
)

func fuzzSbGapCandidates(f *fuzzSeedRegistrar) {
	sbGapDispatch(f, sbGapWhitelistFallback, sbGapWhitelistOutage, sbGapFallbackRegionDenied,
		sbGapFallbackPolicyOutage, sbGapRemapSuccess, sbGapRemapOutage, sbGapCodingDisabled)
}

func sbGapWhitelistFallback(t *testing.T, model string) {
	t.Helper()
	access := &rt02Access{deny: map[string]bool{model: true}}
	gw := &gateway{wl: access}
	// Without a canonical name the requested name must still be checked.
	res := gw.gateCandidate(t.Context(), candidateIdentity{APIKeyID: "key-a", TeamID: "team-a"}, model, resolver.ModelInfo{Provider: "openai"})
	require.Equal(t, gateDenied, res.Outcome)
	require.Equal(t, http.StatusForbidden, res.Status)
	require.Equal(t, apierrors.ErrorCodePermissionDenied, res.ErrType)
	keys, teams, models := access.seen()
	require.Equal(t, []string{"key-a"}, keys)
	require.Equal(t, []string{"team-a"}, teams)
	require.Equal(t, []string{model}, models)
}

func sbGapWhitelistOutage(t *testing.T, text string) {
	t.Helper()
	u := newRT02Upstream(t)
	access := &rt02Access{errFor: map[string]error{"target-a": errors.New("access store offline")}}
	gw := rt02RuleOverrideGateway(t, u, access)
	rec := rt02Post(t, gw, `{"model":"shared-model","messages":[{"role":"user","content":"`+text+`"}]}`, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Equal(t, "whitelist_check_unavailable", errorType(t, rec))
	require.Equal(t, "whitelist check temporarily unavailable", paidUnaryEnvelope(t, rec).Message)
	require.Zero(t, u.totalCalls())
}

func sbGapFallbackRegionDenied(t *testing.T, _ string) {
	t.Helper()
	primary, healthy := rt03Pair(t)
	gw := rt03Gateway(t, primary.srv.URL, stubModelResolver{
		"m1": {ModelName: "m1", Provider: "openai", UpstreamURL: primary.srv.URL, Enabled: true, FailoverModels: []string{"f1"}},
		"f1": {ModelName: "f1", Provider: "openai", UpstreamURL: healthy.srv.URL, Region: "US", Enabled: true},
	}, &rt02Access{})
	gw.residencyEnforcer = rt03Residency{denyModel: "f1"}
	rec := rt02Post(t, gw, rt03ChatBody, nil)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Equal(t, "residency_policy_violation", errorType(t, rec))
	require.Equal(t, 1, primary.totalCalls())
	require.Zero(t, healthy.totalCalls())
}

func sbGapFallbackPolicyOutage(t *testing.T, _ string) {
	t.Helper()
	primary, healthy := rt03Pair(t)
	gw := rt03Gateway(t, primary.srv.URL, stubModelResolver{
		"m1": {ModelName: "m1", Provider: "openai", UpstreamURL: primary.srv.URL, Enabled: true, FailoverModels: []string{"f1"}},
		"f1": {ModelName: "f1", Provider: "openai", UpstreamURL: healthy.srv.URL, Enabled: true},
	}, &rt02Access{errFor: map[string]error{"f1": errors.New("access store offline")}})
	rec := rt02Post(t, gw, rt03ChatBody, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Equal(t, "whitelist_check_unavailable", errorType(t, rec))
	require.Equal(t, 1, primary.totalCalls())
	require.Zero(t, healthy.totalCalls())
}

func sbGapRemapSuccess(t *testing.T, model string) {
	t.Helper()
	gw := streamTestGateway("http://unused.invalid")
	gw.res = stubModelResolver{model: {ModelName: model, Provider: "openai", Region: "SG", Enabled: true}}
	gw.residencyEnforcer = rt06RemapEnforcer{RemapTo: model}
	got, pol := gw.gateAttemptCandidate(t.Context(), candidateIdentity{OrgID: "org-a"}, "primary", resolver.ModelInfo{ModelName: "premium", Provider: "openai"})
	require.Nil(t, pol)
	require.Equal(t, model, got.ModelName)
	require.Equal(t, "SG", got.Region)
	require.True(t, got.Enabled)
}

func sbGapRemapOutage(t *testing.T, model string) {
	t.Helper()
	var logs bytes.Buffer
	gw := streamTestGateway("http://unused.invalid")
	gw.log = slog.New(slog.NewTextHandler(&logs, nil))
	db := &rt06ModelDB{rows: map[string][]any{"m1": rt06RegistryRow("m1", "openai", "GLOBAL", "http://unused.invalid")},
		errNames: map[string]error{model: errors.New("registry offline")}}
	gw.res = resolver.NewResolver(db, "fallback", time.Minute, gw.log)
	gw.residencyEnforcer = rt06RemapEnforcer{RemapTo: model}
	mi, err := gw.res.ResolveChecked(t.Context(), "m1")
	require.NoError(t, err)
	got, pol := gw.gateAttemptCandidate(t.Context(), candidateIdentity{OrgID: "org-a"}, "m1", mi)
	require.NotNil(t, pol)
	require.Equal(t, "m1", got.ModelName)
	require.Equal(t, http.StatusServiceUnavailable, pol.Status)
	require.Equal(t, "model_registry_unavailable", pol.ErrType)
	require.Contains(t, logs.String(), "candidate policy check unavailable, stopping before provider call")
}

func sbGapCodingDisabled(t *testing.T, _ string) {
	t.Helper()
	gw := streamTestGateway("http://unused.invalid")
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", nil)
	info := resolver.ModelInfo{ModelName: "glm-5.3", Provider: "zai-coding", Enabled: true}
	require.False(t, gw.enforceFinalCandidateGate(rec, req, candidateIdentity{OrgID: "org-a"}, "glm-5.3", info))
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), apierrors.CodeProviderNotAuthorized)
}
