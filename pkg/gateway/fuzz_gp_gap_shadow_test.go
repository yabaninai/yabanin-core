package cli

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/reireirei/yabanin/pkg/config"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/reireirei/yabanin/pkg/shadow"
	"github.com/reireirei/yabanin/pkg/upstream"
	"github.com/stretchr/testify/require"
)

func fuzzGpGapShadow(f *fuzzSeedRegistrar) {
	f.Helper()
	gpGapDispatch(f, gpGapShadowMalformedJob, gpGapShadowUnsupportedProvider, gpGapShadowPoolRefuses,
		gpGapShadowAdmissionRefuses, gpGapShadowTerminalWithheld, gpGapShadowMirrorsNonstream,
		gpGapShadowMirrorsStream, gpGapShadowSkipsStreamBody, gpGapShadowBadBufferedBody, gpGapShadowDisabled,
		gpGapShadowRegistryDown, gpGapShadowPolicyDenies)
}

func gpGapShadowMetrics(t *testing.T) {
	t.Helper()
	enabled, skipped, requests := shadow.Enabled, shadow.SkippedTotal, shadow.RequestsTotal
	latency, cost, exhausted := shadow.LatencySeconds, shadow.CostUSDTotal, shadow.BudgetExhaustedTotal
	t.Cleanup(func() {
		shadow.Enabled, shadow.SkippedTotal, shadow.RequestsTotal = enabled, skipped, requests
		shadow.LatencySeconds, shadow.CostUSDTotal, shadow.BudgetExhaustedTotal = latency, cost, exhausted
	})
	shadow.Enabled = prometheus.NewGauge(prometheus.GaugeOpts{Name: "gp_seed_shadow_enabled"})
	shadow.SkippedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gp_seed_shadow_skipped_total"}, []string{"reason"})
	shadow.RequestsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gp_seed_shadow_requests_total"}, []string{"result"})
	shadow.LatencySeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "gp_seed_shadow_latency_seconds"}, []string{"model"})
	shadow.CostUSDTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "gp_seed_shadow_cost_usd_total"}, []string{"model"})
	shadow.BudgetExhaustedTotal = prometheus.NewCounter(prometheus.CounterOpts{Name: "gp_seed_shadow_budget_exhausted_total"})
}

func gpGapShadowMalformedJob(t *testing.T, _ string) {
	t.Helper()
	gw := &gateway{cfg: config.Gateway{Shadow: config.Shadow{Model: "gpt-4o"}}}
	job := gw.buildShadowJob(t.Context(), []byte(`[1,2,3]`), "primary", "org", "team", "session", "req", g5DiscardLogger())
	require.JSONEq(t, `{"model":"gpt-4o","stream":false}`, string(job.Body))
}

func gpGapShadowUnsupportedProvider(t *testing.T, _ string) {
	t.Helper()
	gw := &gateway{res: stubModelResolver{"shadow-model": {ModelName: "shadow-model", Provider: "unsupported", Enabled: true}}}
	gw.cfg.Shadow.Model = "shadow-model"
	job := gw.buildShadowJob(t.Context(), []byte(`{"model":"primary"}`), "primary", "org", "team", "session", "req", g5DiscardLogger())
	require.Equal(t, "unsupported", providerForModel(t.Context(), gw, "shadow-model"))
	require.Equal(t, provider.Usage{}, job.ParseUsage([]byte(`{"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)))
}

func gpGapShadowPoolRefuses(t *testing.T, _ string) {
	t.Helper()
	store := &fakeInvocationStore{}
	gw := &gateway{invocations: store, pool: upstream.NewPool(upstream.Options{})}
	t.Cleanup(gw.pool.Close)
	gw.cfg.Provider = "http://[::1]:namedport"
	gw.cfg.Shadow.Model = "gpt-4o"
	job := gw.buildShadowJob(t.Context(), []byte(`{"model":"primary"}`), "primary", "org", "team", "session", "req", g5DiscardLogger())
	response, err := job.Call(t.Context())
	require.ErrorContains(t, err, "shadow upstream client for openai")
	require.Nil(t, response)
	require.Empty(t, store.admitted)
}

func gpGapShadowAdmissionRefuses(t *testing.T, _ string) {
	t.Helper()
	up, hits := g4JSONUpstream(t, http.StatusOK, string(completeResp("gpt-4o")))
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	gw := &gateway{pool: upstream.NewPool(upstream.Options{})}
	t.Cleanup(gw.pool.Close)
	gw.cfg.Provider = up.URL
	gw.cfg.Shadow.Model = "gpt-4o"
	job := gw.buildShadowJob(t.Context(), []byte(`{"model":"primary"}`), "primary", "org", "team", "session", "req", logger)
	response, err := job.Call(t.Context())
	require.ErrorIs(t, err, ErrInvocationStoreUnavailable)
	require.ErrorContains(t, err, "no invocation store wired")
	require.Nil(t, response)
	require.Zero(t, hits.Load())
	require.Contains(t, logs.String(), "shadow admission unavailable")
}

func gpGapShadowTerminalWithheld(t *testing.T, text string) {
	t.Helper()
	gpGapShadowMetrics(t)
	url, arrivals := gpGapShadowUpstream(t)
	gw := shadowTestGateway(t, url, url)
	t.Cleanup(gw.pool.Close)
	store := &shadowAccountingFixture{fakeInvocationStore: fakeInvocationStore{factsErr: errors.New("storage unavailable")}}
	gw.invocations = store
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	events := gpGapShadowEvents(t, store)
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		job := gw.buildShadowJob(t.Context(), nonStreamBody("gpt-4o-mini", text), "gpt-4o-mini", "gp-org", "gp-team", "gp-session", "gp-req", logger)
		gw.shadow.Run(job)
	})
	require.Len(t, arrivals, 1)
	require.Len(t, store.admitted, 1)
	require.Equal(t, "shadow", store.admitted[0].Kind)
	require.Equal(t, 1, store.factsCalls)
	require.Empty(t, store.facts)
	require.Empty(t, events)
	require.Contains(t, logs.String(), "withholding event from consumer")
}

type gpGapShadowPublication struct {
	gpGapEvent          eventpub.Event
	gpGapCommittedFacts int
}

func gpGapShadowEvents(t *testing.T, store *shadowAccountingFixture) <-chan gpGapShadowPublication {
	t.Helper()
	events := make(chan gpGapShadowPublication, 2)
	t.Cleanup(observeEvent(func(ev *eventpub.Event) {
		if ev != nil && ev.RequestID == "gp-req" && ev.EventType == "request.shadow_completed" {
			store.mu.Lock()
			committed := len(store.facts)
			store.mu.Unlock()
			select {
			case events <- gpGapShadowPublication{*ev, committed}:
			default:
			}
		}
	}))
	return events
}

func gpGapShadowMirrorsNonstream(t *testing.T, text string) {
	t.Helper()
	gpGapShadowMirrors(t, text, false)
}

func gpGapShadowMirrorsStream(t *testing.T, text string) {
	t.Helper()
	gpGapShadowMirrors(t, text, true)
}

type gpGapShadowArrival struct {
	gpGapBody, gpGapAuth string
	gpGapReadErr         error
}

func gpGapShadowUpstream(t *testing.T) (string, <-chan gpGapShadowArrival) {
	t.Helper()
	arrivals := make(chan gpGapShadowArrival, 2)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		select {
		case arrivals <- gpGapShadowArrival{string(body), req.Header.Get("Authorization"), err}:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		// The synctest bubble joins the detached call and its transport goroutines.
		w.Header().Set("Connection", "close")
		if _, err := w.Write(completeResp("gpt-4o")); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(up.Close)
	return up.URL, arrivals
}

func gpGapShadowMirrors(t *testing.T, text string, stream bool) {
	t.Helper()
	gpGapShadowMetrics(t)
	url, arrivals := gpGapShadowUpstream(t)
	gw := shadowTestGateway(t, url, url)
	t.Cleanup(gw.pool.Close)
	store := &shadowAccountingFixture{}
	gw.invocations = store
	events := gpGapShadowEvents(t, store)
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		ctx := withPrincipal(t.Context(), principal{APIKeyID: "7", SessionKeyID: "9"})
		if stream {
			gw.maybeShadowStream(ctx, shadowStreamBody("gpt-4o-mini", text), "gpt-4o-mini", "gp-org", "gp-team", "gp-session", "gp-req")
			return
		}
		body := nonStreamBody("gpt-4o-mini", text)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		require.NoError(t, err)
		gw.maybeShadow(req, body, "gpt-4o-mini", "gp-org", "gp-team", "gp-session", "gp-req")
	})
	require.Len(t, arrivals, 1)
	arrival := <-arrivals
	require.NoError(t, arrival.gpGapReadErr)
	require.JSONEq(t, `{"model":"gpt-4o","stream":false,"messages":[{"role":"user","content":"`+text+`"}]}`, arrival.gpGapBody)
	require.Equal(t, "Bearer shadow-key", arrival.gpGapAuth)
	require.Len(t, events, 1)
	gpGapShadowCheckTerminal(t, store, <-events)
}

func gpGapShadowCheckTerminal(t *testing.T, store *shadowAccountingFixture, publication gpGapShadowPublication) {
	t.Helper()
	ev := publication.gpGapEvent
	require.Equal(t, 1, publication.gpGapCommittedFacts)
	require.Len(t, store.admitted, 1)
	require.Len(t, store.facts, 1)
	require.Equal(t, "shadow", store.admitted[0].Kind)
	require.Equal(t, store.admitted[0].InvocationID, store.facts[0].InvocationID)
	require.Equal(t, store.facts[0].InvocationID, ev.InvocationID)
	require.Equal(t, "10", store.facts[0].Fields["tokens_in"])
	require.Equal(t, "5", store.facts[0].Fields["tokens_out"])
	require.Equal(t, "gp-org", ev.OrgID)
	require.Equal(t, "gp-session", ev.SessionID)
	require.Equal(t, "7", ev.APIKeyID)
	require.Equal(t, "9", ev.SessionKeyID)
	require.Equal(t, "gpt-4o-mini", ev.ModelRequested)
	require.Equal(t, "gpt-4o", ev.ModelUsed)
	require.Equal(t, "shadow", ev.ABGroup)
	require.Equal(t, int64(10), ev.TokensIn)
	require.Equal(t, int64(5), ev.TokensOut)
	require.Positive(t, ev.EstimatedCostUSD)
}

func gpGapShadowSkipsStreamBody(t *testing.T, text string) {
	t.Helper()
	gpGapShadowAssertNoDispatch(t, shadowStreamBody("gpt-4o-mini", text))
}

func gpGapShadowBadBufferedBody(t *testing.T, _ string) {
	t.Helper()
	gpGapShadowAssertNoDispatch(t, []byte(`{"model":`))
}

func gpGapShadowAssertNoDispatch(t *testing.T, body []byte) {
	t.Helper()
	gpGapShadowMetrics(t)
	url, arrivals := gpGapShadowUpstream(t)
	gw := shadowTestGateway(t, url, url)
	t.Cleanup(gw.pool.Close)
	// If the body crossed the buffered hook, the next gate would count a skip.
	gw.shadow.SetEnabled(false)
	gpGapShadowCallBuffered(t, gw, body)
	require.Empty(t, arrivals)
	require.Zero(t, testutil.ToFloat64(shadow.SkippedTotal.WithLabelValues(shadow.SkipDisabled)))
}

func gpGapShadowDisabled(t *testing.T, text string) {
	t.Helper()
	gpGapShadowMetrics(t)
	url, arrivals := gpGapShadowUpstream(t)
	gw := shadowTestGateway(t, url, url)
	t.Cleanup(gw.pool.Close)
	gw.shadow.SetEnabled(false)
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		gw.maybeShadowStream(t.Context(), shadowStreamBody("gpt-4o-mini", text), "gpt-4o-mini", "gp-org", "gp-team", "gp-session", "gp-req")
	})
	require.Empty(t, arrivals)
	require.InDelta(t, 1, testutil.ToFloat64(shadow.SkippedTotal.WithLabelValues(shadow.SkipDisabled)), 1e-9)
}

func gpGapShadowRegistryDown(t *testing.T, text string) {
	t.Helper()
	gpGapShadowMetrics(t)
	url, arrivals := gpGapShadowUpstream(t)
	gw := shadowTestGateway(t, url, url)
	t.Cleanup(gw.pool.Close)
	gw.res = fuzzAncillaryErrResolver{}
	var logs bytes.Buffer
	gw.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	gpGapShadowCallBuffered(t, gw, nonStreamBody("gpt-4o-mini", text))
	require.Empty(t, arrivals)
	require.Contains(t, logs.String(), "shadow: target model resolution failed, skipping")
	require.Contains(t, logs.String(), "model=gpt-4o")
}

func gpGapShadowPolicyDenies(t *testing.T, text string) {
	t.Helper()
	gpGapShadowMetrics(t)
	url, arrivals := gpGapShadowUpstream(t)
	gw := rt03ShadowGateway(t, url, url)
	t.Cleanup(gw.pool.Close)
	gw.wl = &rt02Access{deny: map[string]bool{"gpt-4o": true}}
	gpGapShadowCallBuffered(t, gw, nonStreamBody("gpt-4o-mini", text))
	require.Empty(t, arrivals)
	require.InDelta(t, 1, testutil.ToFloat64(shadow.SkippedTotal.WithLabelValues(shadow.SkipPolicy)), 1e-9)
}

func gpGapShadowCallBuffered(t *testing.T, gw *gateway, body []byte) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		require.NoError(t, err)
		gw.maybeShadow(req, body, "gpt-4o-mini", "gp-org", "gp-team", "gp-session", "gp-req")
	})
}
