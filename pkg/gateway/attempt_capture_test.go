package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/upstream"
	"github.com/stretchr/testify/require"
)

func assertRetryFallbackCapture(t *testing.T, raw string) {
	t.Helper()
	require.NotEmpty(t, raw, "terminal facts must carry the dispatched calls")
	var capture adminstore.AttemptCapture
	require.NoError(t, json.Unmarshal([]byte(raw), &capture))
	require.Equal(t, 3, capture.Dispatched)
	require.Len(t, capture.Records, 3)
	for i, row := range capture.Records {
		require.Equal(t, i+1, row.Ordinal)
		require.Equal(t, []int{1, 1, 2}[i], row.Hop)
		require.Equal(t, []int{1, 2, 1}[i], row.Pass)
		require.Equal(t, []string{n03p1t08Model, n03p1t08Model, "fallback"}[i], row.CandidateID)
		require.NotNil(t, row.Status)
		require.Equal(t, []int{503, 503, 200}[i], *row.Status)
		require.Equal(t, "executed", row.Outcome)
		require.Equal(t, []string{"upstream_error", "upstream_error", "completed"}[i], row.Termination)
	}
}

// attemptCaptureRecords decodes the attempt capture of one terminal fact.
func attemptCaptureRecords(t *testing.T, store *fakeInvocationStore) []adminstore.AttemptRecord {
	t.Helper()
	require.Len(t, store.facts, 1)
	var capture adminstore.AttemptCapture
	require.NoError(t, json.Unmarshal([]byte(store.facts[0].Fields["attempt_capture_v1"]), &capture))
	return capture.Records
}

func TestAttemptCaptureInvalidTargetStillServesJSON(t *testing.T) {
	u := newRT02Upstream(t)
	gw := rt02ChatGateway(t, u, &rt02Access{})
	gw.res = stubModelResolver{"m": {ModelName: "not a bounded identifier", Provider: "openai", UpstreamURL: u.srv.URL, Enabled: true}}
	store := &fakeInvocationStore{}
	gw.invocations = store
	rec := rt02Post(t, gw, `{"model":"m","messages":[{"role":"user","content":"hello"}]}`, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, 1, u.totalCalls())
	require.Len(t, store.facts, 1)
	require.JSONEq(t, `{"dispatched":1,"lifecycle_complete":false,"records":null}`, store.facts[0].Fields["attempt_capture_v1"])
}

func TestAttemptCaptureOverflowDoesNotLimitDispatch(t *testing.T) {
	ctx := withInvocationIdentity(t.Context(), newTestIdentity())
	target := resolver.ModelInfo{ModelName: "primary", Provider: "openai"}
	var count atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { count.Add(1); w.WriteHeader(200) }))
	defer upstream.Close()
	gw := streamTestGateway(upstream.URL)
	client, err := gw.pool.Get(upstream.URL, "openai")
	require.NoError(t, err)
	dispatch := observedCandidates(ctx, time.Now().Add(-time.Second), func(ctx context.Context, mi resolver.ModelInfo) (int, error) {
		for range 257 {
			call, p := observePass(ctx, mi)
			resp, err := client.Stream(call, []byte(`{"model":"primary"}`), "")
			if err != nil {
				return 0, err
			}
			_ = resp.Body.Close()
			p.finish(call, nil)
		}
		return 200, nil
	})
	_, err = dispatch(ctx, target)
	require.NoError(t, err)
	require.EqualValues(t, 257, count.Load())
	c := invocationIdentityFrom(ctx).attempts.snapshot()
	require.Equal(t, 257, c.Dispatched)
	require.False(t, c.LifecycleComplete)
	require.Len(t, c.Records, 256)
	for i, row := range c.Records {
		require.Equal(t, i+1, row.Ordinal)
	}
}

func TestAttemptCaptureCanceledHedgeKeepsDispatchOrder(t *testing.T) {
	assertCanceledHedgeKeepsDispatchOrder(t)
}

// assertCanceledHedgeKeepsDispatchOrder runs two competing observed stream
// passes over real upstreams and cancels the first as the hedge loser.
func assertCanceledHedgeKeepsDispatchOrder(t *testing.T) {
	t.Helper()
	canceled := make(chan struct{})
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(canceled)
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	defer b.Close()
	ctx := withInvocationIdentity(t.Context(), newTestIdentity())
	loser, cancel := context.WithCancelCause(ctx)
	defer cancel(context.Canceled)
	var first, second streamRun
	dispatch := observedCandidates(ctx, time.Now().Add(-time.Second), func(ctx context.Context, mi resolver.ModelInfo) (int, error) {
		r := &first
		if mi.ModelName == "b" {
			r = &second
		}
		client, err := streamTestGateway(mi.UpstreamURL).pool.Get(mi.UpstreamURL, "openai")
		if err != nil {
			return 0, err
		}
		ctx, p := observePass(ctx, mi)
		resp, err := openTestStream(ctx, client)
		res := r.openStreamPass(ctx, p, resp, err)
		if r.streamResp != resp {
			// A stream the run did not adopt has no other owner in this test.
			_ = resp.Body.Close()
		}
		return res.StatusCode, res.Err
	})
	_, err := dispatch(loser, resolver.ModelInfo{ModelName: "a", UpstreamURL: a.URL})
	require.NoError(t, err)
	defer first.streamResp.Body.Close()
	j := &invocationIdentityFrom(ctx).attempts
	open := j.snapshot()
	require.Len(t, open.Records, 1)
	require.Equal(t, 1, open.Records[0].Ordinal)
	require.False(t, open.LifecycleComplete)
	_, err = dispatch(ctx, resolver.ModelInfo{ModelName: "b", UpstreamURL: b.URL})
	require.NoError(t, err)
	require.NoError(t, second.streamResp.Body.Close())
	second.winningPass.finish(ctx, nil)
	cancel(errHedgeLost)
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("loser did not observe cancellation")
	}
	first.winningPass.finish(loser, context.Canceled)
	c := j.snapshot()
	require.True(t, c.LifecycleComplete)
	require.Len(t, c.Records, 2)
	require.Equal(t, "hedge_lost", c.Records[0].Termination)
	require.Equal(t, "executed", c.Records[0].Outcome)
	require.Equal(t, "completed", c.Records[1].Termination)
}

// openTestStream opens a real upstream stream; the caller owns the body.
func openTestStream(ctx context.Context, client *upstream.Client) (*http.Response, error) {
	return client.Stream(ctx, []byte(`{"model":"test"}`), "")
}
