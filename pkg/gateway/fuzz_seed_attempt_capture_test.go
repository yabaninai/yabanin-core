package cli

// The attempt capture seeds pin the record a stream attempt leaves for every
// way it can end around its dial.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/stretchr/testify/require"
)

func fuzzSeedStreamAttemptCapture(seedStreamF *fuzzSeedRegistrar) {
	seedStreamDispatch(seedStreamF, seedStreamCaptureInvalidTarget, seedStreamCaptureNotSent,
		seedStreamCaptureDeadline, seedStreamCaptureClientCancel, seedStreamCaptureHedgeLost,
		seedStreamCapturePolicyDenied)
}

func seedStreamCaptureInvalidTarget(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamUp := seedStreamAnswer(t, seedStreamFrame(seedStreamText)+seedStreamDone)
	seedStreamGW := streamTestGateway(seedStreamUp.srv.URL)
	seedStreamCtx, seedStreamStore := seedStreamAdmitted(t, seedStreamGW, t.Context())
	// A target label the capture cannot record still serves the stream.
	seedStreamTarget := resolver.ModelInfo{ModelName: "not a bounded identifier", Provider: "openai", UpstreamURL: seedStreamUp.srv.URL, Enabled: true}
	seedStreamWire := seedStreamResponse(seedStreamCtx, seedStreamGW, seedStreamTarget, streamRequestBody)
	require.Equal(t, seedStreamFrame(seedStreamText)+seedStreamDone, seedStreamWire.Body.String())
	require.Equal(t, 1, seedStreamUp.totalCalls())
	require.Len(t, seedStreamStore.facts, 1)
	require.JSONEq(t, `{"dispatched":1,"lifecycle_complete":false,"records":null}`,
		seedStreamStore.facts[0].Fields["attempt_capture_v1"])
}

func seedStreamCaptureNotSent(t *testing.T, _ string) {
	t.Helper()
	seedStreamUp := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	seedStreamUp.Close()
	seedStreamGW := streamTestGateway(seedStreamUp.URL)
	seedStreamCtx, seedStreamStore := seedStreamAdmitted(t, seedStreamGW, t.Context())
	seedStreamWire := seedStreamResponse(seedStreamCtx, seedStreamGW, seedStreamInfo(seedStreamUp.URL, "openai"), streamRequestBody)
	seedStreamRequireError(t, seedStreamWire.Body.String(), "api_error", "upstream provider unavailable")
	seedStreamRows := attemptCaptureRecords(t, seedStreamStore)
	require.Len(t, seedStreamRows, 1)
	require.Equal(t, "not_executed", seedStreamRows[0].Outcome)
	require.True(t, seedStreamRows[0].NoSend)
	require.Nil(t, seedStreamRows[0].Status)
	require.Equal(t, "upstream_error", seedStreamRows[0].Termination)
	require.Equal(t, "transport", seedStreamRows[0].ErrorClass)
}

func seedStreamCaptureDeadline(t *testing.T, _ string) {
	t.Helper()
	seedStreamUp := seedStreamStalledDial(t)
	seedStreamGW := streamTestGateway(seedStreamUp.URL)
	seedStreamCtx, seedStreamCancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer seedStreamCancel()
	seedStreamCtx, seedStreamID := seedStreamAdmittedIdentity(t, seedStreamGW, seedStreamCtx)
	seedStreamResponse(seedStreamCtx, seedStreamGW, seedStreamInfo(seedStreamUp.URL, "openai"), streamRequestBody)
	// A deadline is an upstream timeout whether it fires before or after the dial left the gateway.
	seedStreamRows := seedStreamID.attempts.snapshot().Records
	require.Len(t, seedStreamRows, 1)
	require.Equal(t, "upstream_error", seedStreamRows[0].Termination)
	require.Equal(t, "timeout", seedStreamRows[0].ErrorClass)
}

func seedStreamCaptureClientCancel(t *testing.T, _ string) {
	t.Helper()
	seedStreamUp := seedStreamStalledDial(t)
	seedStreamGW := streamTestGateway(seedStreamUp.URL)
	seedStreamCtx, seedStreamCancel := context.WithCancel(t.Context())
	defer seedStreamCancel()
	seedStreamCtx, seedStreamID := seedStreamAdmittedIdentity(t, seedStreamGW, seedStreamCtx)
	seedStreamServed := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		seedStreamServed <- seedStreamResponse(seedStreamCtx, seedStreamGW, seedStreamInfo(seedStreamUp.URL, "openai"), streamRequestBody)
	}()
	seedStreamUp.waitHit(t)
	seedStreamCancel()
	require.NotNil(t, <-seedStreamServed)
	// The upstream was dialed but never answered, so the outcome stays unknown.
	seedStreamRows := seedStreamID.attempts.snapshot().Records
	require.Len(t, seedStreamRows, 1)
	require.Equal(t, "client_cancel", seedStreamRows[0].Termination)
	require.Equal(t, "canceled", seedStreamRows[0].ErrorClass)
	require.Equal(t, "unknown", seedStreamRows[0].Outcome)
	require.False(t, seedStreamRows[0].NoSend)
	require.Nil(t, seedStreamRows[0].Status)
}

// seedStreamAdmittedIdentity is seedStreamAdmitted for a dial that ends
// without terminal facts: the capture is read from the admitted identity.
func seedStreamAdmittedIdentity(t *testing.T, seedStreamGW *gateway, seedStreamCtx context.Context) (context.Context, *invocationIdentity) {
	t.Helper()
	seedStreamCtx, _ = seedStreamAdmitted(t, seedStreamGW, seedStreamCtx)
	return seedStreamCtx, invocationIdentityFrom(seedStreamCtx)
}

func seedStreamCaptureHedgeLost(t *testing.T, _ string) {
	t.Helper()
	assertCanceledHedgeKeepsDispatchOrder(t)
}

func seedStreamCapturePolicyDenied(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamUp, seedStreamGW := seedStreamPolicyDenialGateway(t, seedStreamText)
	// An untracked request owns no attempt record to end.
	seedStreamWire := seedStreamResponse(t.Context(), seedStreamGW, seedStreamInfo(seedStreamUp.srv.URL, "openai"), streamRequestBody)
	require.NotContains(t, seedStreamWire.Body.String(), seedStreamDenyPhrase)
	seedStreamRequireError(t, seedStreamWire.Body.String(), "api_error", "request blocked by organization policy")
}

// seedStreamDialStall is an upstream that reports every dial and never answers it.
type seedStreamDialStall struct {
	*httptest.Server
	hit chan struct{}
}

func seedStreamStalledDial(t *testing.T) *seedStreamDialStall {
	t.Helper()
	seedStreamStall := &seedStreamDialStall{hit: make(chan struct{}, 1)}
	seedStreamStall.Server = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, seedStreamReq *http.Request) {
		// Draining the body lets the server observe the gateway giving up.
		_, _ = io.Copy(io.Discard, seedStreamReq.Body)
		select {
		case seedStreamStall.hit <- struct{}{}:
		default:
		}
		<-seedStreamReq.Context().Done()
	}))
	t.Cleanup(seedStreamStall.Close)
	return seedStreamStall
}

func (seedStreamStall *seedStreamDialStall) waitHit(t *testing.T) {
	t.Helper()
	select {
	case <-seedStreamStall.hit:
	case <-time.After(3 * time.Second):
		t.Fatal("the gateway never dialed the stalled upstream")
	}
}
