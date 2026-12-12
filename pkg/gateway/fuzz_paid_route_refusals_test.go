package cli

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/stretchr/testify/require"
)

// paidRefusalRoute is one buffered OpenAI-compat route: a body that passes
// its local validation and the bodies that omit the member the route
// requires.
type paidRefusalRoute struct {
	endpoint, model, valid string
	absentMember           [2]string
	wantAbsent             string
}

var paidRefusalRoutes = [...]paidRefusalRoute{
	{"rerank", "rr", `{"model":"m","query":"q","documents":["a","b"]}`,
		[2]string{`{"model":"m","query":"q"}`, `{"model":"m","query":"q","documents":null}`},
		"documents is required"},
	{"embeddings", "emb", `{"model":"m","input":"i"}`,
		[2]string{`{"model":"m"}`, `{"model":"m","input":null}`},
		"input is required"},
}

// fuzzSeedPaidRouteRefusals replays the refusals that stop the paid rerank
// and embeddings handlers before the upstream dial: a model registry that
// cannot be read, a model with no priced plan, an upstream client that
// cannot be initialised, and a body that omits the member the route
// requires. None leaves a durable admission row or reaches the upstream.
func fuzzSeedPaidRouteRefusals(f *fuzzSeedRegistrar) {
	for route := range paidRefusalRoutes {
		for posture := range uint8(4) {
			f.Add(uint8(route), posture)
		}
	}
	f.Fuzz(func(t *testing.T, route, posture uint8) {
		t.Helper()
		fuzzPaidRouteRefusal(t, paidRefusalRoutes[int(route)%len(paidRefusalRoutes)], posture)
	})
}

// fuzzPaidRouteRefusal runs one refusal posture of one route through the
// production router against a counted upstream.
func fuzzPaidRouteRefusal(t *testing.T, route paidRefusalRoute, posture uint8) {
	t.Helper()
	up, hits := g4JSONUpstream(t, http.StatusOK, `{}`)
	info := resolver.ModelInfo{ModelName: route.model, Provider: "openai", UpstreamURL: up.URL, Enabled: true}
	if posture%4 == 2 {
		info.UpstreamURL = g4BadURL
	}
	gw, store := g4Gateway(t, info)
	switch posture % 4 {
	case 0:
		gw.res = fuzzAncillaryErrResolver{}
	case 1:
		gw.admission = g4DenyAdmission()
	case 3:
		for _, absent := range route.absentMember {
			fuzzPaidRouteRefusalAbsentMember(t, gw, route, absent)
		}
	}
	if posture%4 != 3 {
		fuzzPaidRouteRefusalEnvelope(t, g4Serve(t, gw, "/v1/"+route.endpoint, route.valid), posture)
	}
	require.Zero(t, hits.Load(), "a refused %s request reached the upstream", route.endpoint)
	require.Empty(t, store.admitted, "a refused %s request left a durable admission row", route.endpoint)
}

// fuzzPaidRouteRefusalEnvelope checks the gateway's own refusal envelope of
// a request that was authenticated and then refused before its dispatch.
func fuzzPaidRouteRefusalEnvelope(t *testing.T, rec *httptest.ResponseRecorder, posture uint8) {
	t.Helper()
	switch posture % 4 {
	case 0:
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "model_registry_unavailable")
	case 1:
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "model_unpriced")
	default:
		require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		require.Equal(t, "failed to initialise upstream client", paidUnaryEnvelope(t, rec).Message, rec.Body.String())
	}
}

// fuzzPaidRouteRefusalAbsentMember checks the local-validation refusal of
// one body that omits the route's required member.
func fuzzPaidRouteRefusalAbsentMember(t *testing.T, gw *gateway, route paidRefusalRoute, body string) {
	t.Helper()
	rec := g4Serve(t, gw, "/v1/"+route.endpoint, body)
	require.Equal(t, http.StatusBadRequest, rec.Code, body)
	require.Equal(t, route.wantAbsent, paidUnaryEnvelope(t, rec).Message, body)
}
