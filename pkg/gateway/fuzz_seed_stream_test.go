package cli

// The streaming oracles distinguish bytes delivered to the client, the
// completion retained for replay, and the durable terminal outcome.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/cache"
	"github.com/reireirei/yabanin/pkg/circuit"
	"github.com/reireirei/yabanin/pkg/evalgate"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/retry"
	"github.com/reireirei/yabanin/pkg/upstream"
	"github.com/stretchr/testify/require"
)

const (
	seedStreamDone = "data: [DONE]\n\n"
	seedStreamURL  = "http://unused.invalid"
)

type seedStreamPosture func(*testing.T, string)

func seedStreamDispatch(seedStreamF *fuzzSeedRegistrar, seedStreamPostures ...seedStreamPosture) {
	seedStreamF.Helper()
	for seedStreamIndex := range seedStreamPostures {
		seedStreamF.Add(byte(seedStreamIndex), []byte("garden"))
	}
	seedStreamF.Fuzz(func(t *testing.T, seedStreamSel byte, seedStreamPayload []byte) {
		t.Helper()
		seedStreamText := "note-" + hex.EncodeToString(seedStreamPayload[:min(len(seedStreamPayload), 64)])
		seedStreamPostures[int(seedStreamSel)%len(seedStreamPostures)](t, seedStreamText)
	})
}

func fuzzSeedStreamCache(seedStreamF *fuzzSeedRegistrar) {
	seedStreamDispatch(seedStreamF, seedStreamCacheStore, seedStreamCacheRoleOnly,
		seedStreamCacheNoContent, seedStreamCacheNoFrames, seedStreamCacheDisabled, seedStreamCacheOverflow,
		seedStreamAggregateLimit, seedStreamReplayFull, seedStreamReplayBrokenJSON, seedStreamReplayNoChoices,
		seedStreamReplayMissingFinish, seedStreamReplayBadTools)
}

func fuzzSeedStreamTerminal(seedStreamF *fuzzSeedRegistrar) {
	seedStreamDispatch(seedStreamF, seedStreamCaptureBudget, seedStreamTerminalRelease,
		seedStreamTerminalOrdinary, seedStreamTerminalPartial, seedStreamTerminalMissingWatch,
		seedStreamTerminalShortWrite, seedStreamTerminalFailedPrefix, seedStreamErrorFlushPanic,
		seedStreamMapNoError, seedStreamMapStatus, seedStreamMapTransport,
		seedStreamDrainAfterDone, seedStreamDrainFactsFailure, seedStreamDrainIdle,
		seedStreamDrainCanceled, seedStreamSuccessFactsFailure, seedStreamEvalgateEligible,
		seedStreamEvalgateIneligible)
}

func fuzzSeedStreamRelay(seedStreamF *fuzzSeedRegistrar) {
	seedStreamDispatch(seedStreamF, seedStreamNonFlusher, seedStreamGuardDenied,
		seedStreamGlobalCircuit, seedStreamAllEndpointsOpen, seedStreamFallback,
		seedStreamFallbackDenied, seedStreamRawNoFallback, seedStreamAdapterTools,
		seedStreamAdapterImage, seedStreamAdapterTranslation, seedStreamCredentialsUnavailable,
		seedStreamCanceledDial, seedStreamPoolRefusal, seedStreamUnknownOutcome, seedStreamUnknownNoStatus,
		seedStreamConnectFactsFailure, seedStreamRetrySuccess, seedStreamRetryZeroStatus,
		seedStreamPolicyDenied, seedStreamPolicyDeniedFactsFailure, seedStreamPolicyFinal,
		seedStreamPolicyMalformed, seedStreamPolicyInterrupted, seedStreamToolGate, seedStreamNoRoutingDecision)
}

func seedStreamCacheGateway(seedStreamURL string) (*gateway, *rt05Cache) {
	seedStreamGW := streamTestGateway(seedStreamURL)
	seedStreamBackend := newRT05Cache()
	seedStreamGW.cache = seedStreamBackend
	seedStreamGW.cfg.CacheStreamEnabled = true
	return seedStreamGW, seedStreamBackend
}

func seedStreamCacheStore(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamUp := streamCacheUpstream(t, "{broken", seedStreamCacheDelta(seedStreamText),
		`{"choices":[{"index":2,"delta":{"tool_calls":[{"index":3,"function":{"arguments":"7}"}}]},"finish_reason":"tool_calls"},{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":5,"total_tokens":16}}`,
		`{"choices":[],"usage":{}}`)
	seedStreamGW, seedStreamBackend := seedStreamCacheGateway(seedStreamUp.URL)
	seedStreamRec := streamCachePost(t, seedStreamGW, streamRequestBody)
	require.Equal(t, http.StatusOK, seedStreamRec.Code)
	require.Contains(t, seedStreamRec.Body.String(), seedStreamText)
	require.Eventually(t, func() bool { return seedStreamBackend.writeCount() == 1 }, time.Second, time.Millisecond)
	require.Equal(t, "m1", seedStreamBackend.lastWrite().Model)
	seedStreamHit, seedStreamErr := seedStreamBackend.LookupWithResult(t.Context(),
		rt05WarmRI(seedStreamGW, "org-a", "m1"), []byte(streamRequestBody))
	require.NoError(t, seedStreamErr)
	require.NotNil(t, seedStreamHit)
	require.JSONEq(t, `{"object":"chat.completion","id":"seed-cache","model":"m1","created":12,`+
		`"choices":[{"index":0,"message":{"role":"assistant","content":"`+seedStreamText+`","reasoning_content":"consider"},"finish_reason":"stop"},`+
		`{"index":2,"message":{"role":"assistant","content":"","tool_calls":[{"id":"call-x","type":"function","function":{"name":"lookup","arguments":"{\"n\":7}"}}]},"finish_reason":"tool_calls"}],`+
		`"usage":{"prompt_tokens":11,"completion_tokens":5,"total_tokens":16}}`, string(seedStreamHit.Data))
}

func seedStreamCacheDelta(seedStreamText string) string {
	return `{"id":"seed-cache","model":"m1","created":12,"choices":[` +
		`{"index":2,"delta":{"tool_calls":[{"index":3,"id":"call-x","function":{"name":"lookup","arguments":"{\"n\":"}}]}},` +
		`{"index":0,"delta":{"content":"` + seedStreamText + `","reasoning_content":"consider"}}]}`
}

func seedStreamCacheRoleOnly(t *testing.T, _ string) {
	t.Helper()
	seedStreamCheckCacheMiss(t, `{"choices":[{"index":0,"delta":{"role":"assistant"}}]}`)
}

func seedStreamCacheNoContent(t *testing.T, _ string) {
	t.Helper()
	seedStreamCheckCacheMiss(t, `{not JSON`)
}

func seedStreamCheckCacheMiss(t *testing.T, seedStreamFrame string) {
	t.Helper()
	seedStreamGW, seedStreamBackend := seedStreamCacheGateway(seedStreamURL)
	seedStreamRun, seedStreamWire := seedStreamCacheRun(seedStreamGW, 1024)
	seedStreamData := "data: " + seedStreamFrame + "\n\n"
	seedStreamWrite(t, seedStreamRun.rec, seedStreamData)
	seedStreamWrite(t, seedStreamRun.rec, seedStreamDone)
	seedStreamRequireNoCacheWrite(t, seedStreamRun, seedStreamBackend)
	require.Equal(t, seedStreamData+seedStreamDone, seedStreamWire.Body.String())
}

func seedStreamRequireNoCacheWrite(t *testing.T, seedStreamRun *streamRun, seedStreamBackend *rt05Cache) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		seedStreamRun.writeStreamCacheAsync(provider.Usage{})
	})
	require.Zero(t, seedStreamBackend.writeCount())
}

func seedStreamCacheNoFrames(t *testing.T, _ string) {
	t.Helper()
	seedStreamGW, seedStreamBackend := seedStreamCacheGateway(seedStreamURL)
	seedStreamRun, seedStreamWire := seedStreamCacheRun(seedStreamGW, 256)
	seedStreamRequireNoCacheWrite(t, seedStreamRun, seedStreamBackend)
	require.Empty(t, seedStreamWire.Body.String())
}

func seedStreamCacheDisabled(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamGW, seedStreamBackend := seedStreamCacheGateway(seedStreamURL)
	seedStreamRun, seedStreamWire := seedStreamCacheRun(seedStreamGW, 1024)
	seedStreamFrame := "data: " + seedStreamCacheDelta(seedStreamText) + "\n\n"
	seedStreamWrite(t, seedStreamRun.rec, seedStreamFrame)
	seedStreamGW.cfg.CacheStreamEnabled = false
	seedStreamRequireNoCacheWrite(t, seedStreamRun, seedStreamBackend)
	require.Equal(t, seedStreamFrame, seedStreamWire.Body.String())
}

func seedStreamCacheOverflow(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamGW, seedStreamBackend := seedStreamCacheGateway(seedStreamURL)
	seedStreamRun, seedStreamWire := seedStreamCacheRun(seedStreamGW, 256)
	seedStreamFrame := "data: " + streamChunkFrame("seed-cap", "visible") + "\n\n"
	seedStreamOverflow := "data: " + streamChunkFrame("seed-cap", strings.Repeat(seedStreamText, 64)) + "\n\n"
	seedStreamWrite(t, seedStreamRun.rec, seedStreamFrame)
	seedStreamWrite(t, seedStreamRun.rec, seedStreamOverflow)
	seedStreamRequireNoCacheWrite(t, seedStreamRun, seedStreamBackend)
	require.Equal(t, seedStreamFrame+seedStreamOverflow, seedStreamWire.Body.String())
}

func seedStreamCacheRun(seedStreamGW *gateway, seedStreamCap int) (*streamRun, *httptest.ResponseRecorder) {
	seedStreamWire := httptest.NewRecorder()
	return &streamRun{gw: seedStreamGW, rec: cache.NewRecordingWriterCapped(seedStreamWire, seedStreamCap, 10),
		orgID: "org-a", body: []byte(streamRequestBody), finalInfo: resolver.ModelInfo{ModelName: "m1"}}, seedStreamWire
}

func seedStreamAggregateLimit(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamAcc := streamCompletionAcc{budget: len(seedStreamText)}
	seedStreamAddChunk(t, &seedStreamAcc, `{"choices":[{"index":0,"delta":{"content":"`+seedStreamText+`"}}]}`)
	seedStreamAddChunk(t, &seedStreamAcc, `{"choices":[{"index":0,"delta":{"reasoning_content":{"wrong":"type"}}},{"index":2,"delta":{"content":"over","tool_calls":[{"index":1,"id":"not-retained","function":{"arguments":"a"}}]}}]}`)
	require.True(t, seedStreamAcc.truncated)
	seedStreamJSON, seedStreamErr := json.Marshal(seedStreamAcc.document())
	require.NoError(t, seedStreamErr)
	require.JSONEq(t, `{"object":"chat.completion","choices":[`+
		`{"index":0,"message":{"role":"assistant","content":"`+seedStreamText+`"}},`+
		`{"index":2,"message":{"role":"assistant","content":""}}]}`, string(seedStreamJSON))
}

func seedStreamAddChunk(t *testing.T, seedStreamAcc *streamCompletionAcc, seedStreamJSON string) {
	t.Helper()
	var seedStreamChunk streamCacheChunk
	require.NoError(t, json.Unmarshal([]byte(seedStreamJSON), &seedStreamChunk))
	seedStreamAcc.add(seedStreamChunk)
}

func seedStreamReplayFull(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamFrames, seedStreamErr := sseReplayFrames([]byte(`{"choices":[` +
		`{"index":4,"message":{"content":"` + seedStreamText + `","reasoning_content":"working","refusal":"cannot browse"},"finish_reason":"stop"},` +
		`{"index":7,"message":{"role":"assistant","tool_calls":[{"id":"a","function":{"name":"lookup"}},{"index":9,"id":"b"}]},"finish_reason":"tool_calls"}],` +
		`"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`))
	require.NoError(t, seedStreamErr)
	seedStreamEvents := strings.Split(string(seedStreamFrames), "\n\n")
	require.Len(t, seedStreamEvents, 6)
	seedStreamCreated := seedStreamReplayCreated(t, seedStreamEvents[0])
	seedStreamCheckReplayFrame(t, seedStreamEvents[0], seedStreamCreated, `{"index":4,"delta":{"role":"assistant","content":"`+seedStreamText+`","reasoning_content":"working","refusal":"cannot browse"},"finish_reason":null}`, "")
	seedStreamCheckReplayFrame(t, seedStreamEvents[1], seedStreamCreated, `{"index":4,"delta":{},"finish_reason":"stop"}`, "")
	seedStreamCheckReplayFrame(t, seedStreamEvents[2], seedStreamCreated, `{"index":7,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"a","function":{"name":"lookup"}},{"index":9,"id":"b"}]},"finish_reason":null}`, "")
	seedStreamCheckReplayFrame(t, seedStreamEvents[3], seedStreamCreated, `{"index":7,"delta":{},"finish_reason":"tool_calls"}`, `,"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}`)
	require.Equal(t, "data: [DONE]", seedStreamEvents[4])
	require.Empty(t, seedStreamEvents[5])
}

func seedStreamReplayCreated(t *testing.T, seedStreamLine string) json.RawMessage {
	t.Helper()
	var seedStreamObject map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(seedStreamLine, "data: ")), &seedStreamObject))
	var seedStreamEpoch int64
	require.NoError(t, json.Unmarshal(seedStreamObject["created"], &seedStreamEpoch))
	require.Positive(t, seedStreamEpoch)
	return seedStreamObject["created"]
}

func seedStreamCheckReplayFrame(t *testing.T, seedStreamLine string, seedStreamCreated json.RawMessage, seedStreamChoice, seedStreamUsage string) {
	t.Helper()
	require.True(t, strings.HasPrefix(seedStreamLine, "data: "))
	require.JSONEq(t, `{"id":"cache-replay","model":"cache-replay","object":"chat.completion.chunk",`+
		`"created":`+string(seedStreamCreated)+`,"choices":[`+seedStreamChoice+`]`+seedStreamUsage+`}`, strings.TrimPrefix(seedStreamLine, "data: "))
}

func seedStreamReplayBrokenJSON(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamRejectReplay(t, `{"choices":[`+seedStreamText, "not a chat.completion document")
}

func seedStreamReplayNoChoices(t *testing.T, _ string) {
	t.Helper()
	seedStreamRejectReplay(t, `{"choices":[]}`, "no choices")
}

func seedStreamReplayMissingFinish(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamFrames, seedStreamErr := sseReplayFrames([]byte(`{"choices":[{"message":{"content":"` + seedStreamText + `"}}]}`))
	require.ErrorIs(t, seedStreamErr, errTruncatedCachedCompletion)
	require.Empty(t, seedStreamFrames)
}

func seedStreamReplayBadTools(t *testing.T, _ string) {
	t.Helper()
	seedStreamRejectReplay(t, `{"choices":[{"finish_reason":"stop","message":{"content":"ready"}},{"finish_reason":"tool_calls","message":{"tool_calls":{"bad":true}}}]}`, "tool_calls is not a tool call array")
}

func seedStreamRejectReplay(t *testing.T, seedStreamDoc, seedStreamReason string) {
	t.Helper()
	seedStreamFrames, seedStreamErr := sseReplayFrames([]byte(seedStreamDoc))
	require.ErrorContains(t, seedStreamErr, seedStreamReason)
	require.Empty(t, seedStreamFrames, "an invalid cache entry must not commit even the earlier choices")
}

func seedStreamWrite(t *testing.T, seedStreamWriter io.Writer, seedStreamBytes string) {
	t.Helper()
	seedStreamN, seedStreamErr := io.WriteString(seedStreamWriter, seedStreamBytes)
	require.NoError(t, seedStreamErr)
	require.Equal(t, len(seedStreamBytes), seedStreamN)
}

func seedStreamCaptureBudget(t *testing.T, seedStreamText string) {
	t.Helper()
	var seedStreamCapture boundedBuffer
	require.Empty(t, seedStreamCapture.String())
	seedStreamMs, seedStreamSeen := seedStreamCapture.firstTokenMs(time.Now())
	require.False(t, seedStreamSeen)
	require.Zero(t, seedStreamMs)
	seedStreamPayload := strings.Repeat(seedStreamText, (16<<10)/len(seedStreamText)+1)
	seedStreamWrite(t, &seedStreamCapture, seedStreamPayload)
	seedStreamWrite(t, &seedStreamCapture, "not retained")
	require.Equal(t, seedStreamPayload[:16<<10], seedStreamCapture.String())
	seedStreamMs, seedStreamSeen = seedStreamCapture.firstTokenMs(time.Now().Add(time.Second))
	require.True(t, seedStreamSeen)
	require.Zero(t, seedStreamMs, "a later start cannot produce a negative metric")
}

func seedStreamTerminalRelease(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamWire := httptest.NewRecorder()
	seedStreamWatch := newSSETerminalWatch(seedStreamWire)
	seedStreamWatch.armDoneHold()
	seedStreamWrite(t, seedStreamWatch, "")
	seedStreamPrefix := ": " + seedStreamText + "\r\n\r\n"
	seedStreamWrite(t, seedStreamWatch, seedStreamPrefix+"data:[DO")
	seedStreamWrite(t, seedStreamWatch, "NE]\r\n\r\n"+seedStreamDone+"late bytes")
	require.True(t, seedStreamWatch.doneHoldPending())
	require.False(t, seedStreamWatch.sawDone())
	require.Equal(t, seedStreamPrefix, seedStreamWire.Body.String())
	seedStreamWatch.releaseDoneHold()
	seedStreamWatch.releaseDoneHold()
	require.Equal(t, seedStreamPrefix+"data:[DONE]\r\n\r\n", seedStreamWire.Body.String())
	require.True(t, seedStreamWatch.sawDone())
	require.True(t, seedStreamWire.Flushed)
}

func seedStreamTerminalOrdinary(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamWire := httptest.NewRecorder()
	seedStreamWatch := newSSETerminalWatch(seedStreamWire)
	seedStreamWatch.armDoneHold()
	seedStreamWrite(t, seedStreamWatch, "data: ")
	seedStreamWrite(t, seedStreamWatch, seedStreamText+"\n")
	require.Equal(t, "data: "+seedStreamText+"\n", seedStreamWire.Body.String())
	seedStreamWatch.releaseDoneHold()
	require.False(t, seedStreamWatch.sawDone())
}

func seedStreamTerminalPartial(t *testing.T, _ string) {
	t.Helper()
	seedStreamWire := httptest.NewRecorder()
	seedStreamWatch := newSSETerminalWatch(seedStreamWire)
	seedStreamWatch.armDoneHold()
	seedStreamWrite(t, seedStreamWatch, "data: [DON")
	require.Empty(t, seedStreamWire.Body.String())
	seedStreamWatch.releaseDoneHold()
	require.False(t, seedStreamWatch.sawDone())
	require.Equal(t, "data: [DON", seedStreamWire.Body.String())
	require.True(t, isSSEDoneFrame([]byte("data:[DONE]")))
}

func seedStreamTerminalMissingWatch(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamWire := httptest.NewRecorder()
	seedStreamHistory := newResponseHistoryCapture(seedStreamWire)
	seedStreamWrite(t, seedStreamHistory, "data: "+streamChunkFrame("partial", seedStreamText)+"\n\n")
	seedStreamRun := &streamRun{gw: streamTestGateway(seedStreamURL), ctx: t.Context(),
		history: seedStreamHistory, sseTee: &boundedBuffer{}, start: time.Now()}
	seedStreamRun.doneWatch.releaseDoneHold()
	seedStreamRun.doneWatch.failDoneHold()
	seedStreamEvent := seedStreamRun.successEvent(provider.Usage{}, provider.ExtendedUsage{}, 0, 0, false)
	require.Contains(t, seedStreamEvent.ProcessedResponse, "missing_done_frame")
	require.Contains(t, seedStreamEvent.ProcessedResponse, seedStreamText)
	require.NotContains(t, seedStreamWire.Body.String(), "[DONE]")
}

type seedStreamShortResponse struct{ *httptest.ResponseRecorder }

func (seedStreamW seedStreamShortResponse) Write(seedStreamBytes []byte) (int, error) {
	return seedStreamW.ResponseRecorder.Write(seedStreamBytes[:max(0, len(seedStreamBytes)-1)])
}

func seedStreamTerminalShortWrite(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamWire := httptest.NewRecorder()
	seedStreamWatch := newSSETerminalWatch(seedStreamShortResponse{seedStreamWire})
	seedStreamWatch.armDoneHold()
	seedStreamN, seedStreamErr := seedStreamWatch.Write([]byte(": " + seedStreamText + "\n"))
	require.ErrorIs(t, seedStreamErr, io.ErrShortWrite)
	require.Equal(t, len(seedStreamText)+2, seedStreamN)
	require.Equal(t, ": "+seedStreamText, seedStreamWire.Body.String())
	require.False(t, seedStreamWatch.sawDone())
}

func seedStreamTerminalFailedPrefix(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamWatch := newSSETerminalWatch(&failWritesWriter{})
	seedStreamWatch.armDoneHold()
	seedStreamWrite(t, seedStreamWatch, "data: [D")
	seedStreamN, seedStreamErr := seedStreamWatch.Write([]byte(seedStreamText + "\n"))
	require.ErrorIs(t, seedStreamErr, errClientGoneWrite)
	require.Zero(t, seedStreamN)
	require.False(t, seedStreamWatch.sawDone())
}

type seedStreamFlushGone struct{ *httptest.ResponseRecorder }

func (seedStreamFlushGone) Flush() { panic("client disconnected during flush") }

func seedStreamErrorFlushPanic(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamWire := httptest.NewRecorder()
	writeSSEErrorWithCode(seedStreamFlushGone{seedStreamWire}, "api_error", "stream_failed", seedStreamText)
	seedStreamRequireError(t, seedStreamWire.Body.String(), "api_error", seedStreamText)
	require.Contains(t, seedStreamWire.Body.String(), `"code":"stream_failed"`)
}

func seedStreamRequireError(t *testing.T, seedStreamWire, seedStreamType, seedStreamMessage string) {
	t.Helper()
	require.Contains(t, seedStreamWire, `"type":"`+seedStreamType+`"`)
	require.Contains(t, seedStreamWire, seedStreamMessage)
	require.Equal(t, 1, strings.Count(seedStreamWire, "[DONE]"))
	require.True(t, strings.HasSuffix(seedStreamWire, seedStreamDone))
}

func seedStreamMapNoError(t *testing.T, _ string) {
	t.Helper()
	seedStreamStatus, seedStreamType := mapUpstreamError(nil)
	require.Equal(t, http.StatusOK, seedStreamStatus)
	require.Empty(t, seedStreamType)
}

func seedStreamMapStatus(t *testing.T, _ string) {
	t.Helper()
	seedStreamStatus, seedStreamType := mapUpstreamError(&upstream.Error{Status: http.StatusTooManyRequests})
	require.Equal(t, http.StatusTooManyRequests, seedStreamStatus)
	require.Equal(t, "rate_limit_exceeded", seedStreamType)
}

func seedStreamMapTransport(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamStatus, seedStreamType := mapUpstreamError(errors.New(seedStreamText))
	require.Equal(t, http.StatusBadGateway, seedStreamStatus)
	require.Equal(t, "api_error", seedStreamType)
}

func seedStreamLogger(seedStreamLogs *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(seedStreamLogs, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func seedStreamServe(seedStreamCtx context.Context, seedStreamGW *gateway, seedStreamW http.ResponseWriter, seedStreamInfo resolver.ModelInfo, seedStreamBody string, seedStreamRaw bool) {
	seedStreamGW.serveStream(seedStreamW, seedStreamCtx, seedStreamInfo, []byte(seedStreamBody), seedStreamRaw,
		"seed-sess", testOrg, "", "seed-task", "seed-req", seedStreamGW.log, routingDecision{From: "m1", To: seedStreamInfo.ModelName}, "", 0, "", "", "", false)
}

func seedStreamInfo(seedStreamURL, seedStreamProvider string) resolver.ModelInfo {
	return resolver.ModelInfo{ModelName: "m1", Provider: seedStreamProvider, UpstreamURL: seedStreamURL, Enabled: true}
}

func seedStreamResponse(seedStreamCtx context.Context, seedStreamGW *gateway, seedStreamInfo resolver.ModelInfo, seedStreamBody string) *httptest.ResponseRecorder {
	seedStreamWire := httptest.NewRecorder()
	seedStreamServe(seedStreamCtx, seedStreamGW, seedStreamWire, seedStreamInfo, seedStreamBody, false)
	return seedStreamWire
}

func seedStreamFrame(seedStreamText string) string {
	return "data: " + streamChunkFrame("seed-frame", seedStreamText) + "\n\n"
}

func seedStreamAnswer(t *testing.T, seedStreamBody string) *rt03Upstream {
	t.Helper()
	return newRT03Upstream(t, func(rt03Call) rt03Response {
		return rt03Response{ContentType: "text/event-stream", Body: seedStreamBody}
	})
}

func seedStreamWithGate(seedStreamCtx context.Context) context.Context {
	return withReservationGate(seedStreamCtx, &reservationGate{
		plan: &budget.Plan{Mode: budget.ModeOff},
		rsv: &budget.Reservation{OrgID: testOrg, Scopes: []budget.ScopeReserve{{
			Scope: budget.ScopeWallet, Key: testOrg, AllowanceID: 1, Bound: 1_000_000,
		}}},
	})
}

func seedStreamAdmitted(t *testing.T, seedStreamGW *gateway, seedStreamCtx context.Context) (context.Context, *fakeInvocationStore) {
	t.Helper()
	seedStreamStore := &fakeInvocationStore{}
	seedStreamGW.invocations = seedStreamStore
	seedStreamID := newInvocationIdentity(testOrg, "seed-req", "seed-sess", "7", "9", "m1")
	require.NoError(t, seedStreamID.beginPaidDispatch(seedStreamCtx, seedStreamStore, invocationKindStream))
	return seedStreamWithGate(withInvocationIdentity(seedStreamCtx, seedStreamID)), seedStreamStore
}

func seedStreamNonFlusher(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamUp := seedStreamAnswer(t, seedStreamDone)
	seedStreamGW := streamTestGateway(seedStreamUp.srv.URL)
	seedStreamCtx, seedStreamStore := seedStreamAdmitted(t, seedStreamGW, t.Context())
	seedStreamWire := &g6NoFlushWriter{header: make(http.Header)}
	seedStreamServe(seedStreamCtx, seedStreamGW, seedStreamWire, seedStreamInfo(seedStreamUp.srv.URL, "openai"), string(streamBody(t, "m1", seedStreamText)), false)
	require.Equal(t, http.StatusNotImplemented, seedStreamWire.code)
	require.Contains(t, seedStreamWire.body.String(), "streaming not supported by server")
	require.NotContains(t, seedStreamWire.body.String(), "[DONE]")
	require.Zero(t, seedStreamUp.totalCalls())
	require.Equal(t, []string{seedStreamStore.admitted[0].InvocationID}, seedStreamStore.voided)
}

func seedStreamGuardDenied(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamUp := seedStreamAnswer(t, seedStreamDone)
	seedStreamGW := streamTestGateway(seedStreamUp.srv.URL)
	seedStreamGW.guardHooks = guardhooks.New(guardhooks.ModeDeny)
	const seedStreamPAN = "4242 4242 4242 4242"
	seedStreamBody := streamBody(t, "m1", seedStreamText+" card "+seedStreamPAN)
	seedStreamWire := seedStreamResponse(t.Context(), seedStreamGW, seedStreamInfo(seedStreamUp.srv.URL, "openai"), string(seedStreamBody))
	seedStreamRequireError(t, seedStreamWire.Body.String(), "guard_denied", "request blocked by guard hooks")
	require.NotContains(t, seedStreamWire.Body.String(), seedStreamPAN)
	require.Zero(t, seedStreamUp.totalCalls())
}

func seedStreamGlobalCircuit(t *testing.T, _ string) {
	t.Helper()
	seedStreamCircuitRefusal(t, circuit.ScopeGlobal)
}

func seedStreamAllEndpointsOpen(t *testing.T, _ string) {
	t.Helper()
	seedStreamCircuitRefusal(t, circuit.ScopePerEndpoint)
}

func seedStreamCircuitRefusal(t *testing.T, seedStreamScope circuit.Scope) {
	t.Helper()
	seedStreamUp := seedStreamAnswer(t, seedStreamDone)
	seedStreamInfo := seedStreamInfo(seedStreamUp.srv.URL, "openai")
	seedStreamGW := circuitGateway(t, seedStreamUp.srv.URL, stubModelResolver{"m1": seedStreamInfo}, seedStreamScope, 1)
	seedStreamKey := circuit.GlobalBreakerKey
	if seedStreamScope == circuit.ScopePerEndpoint {
		seedStreamKey = circuit.EndpointKey(seedStreamUp.srv.URL)
	}
	seedStreamGW.circuits.RecordFailure(seedStreamKey)
	seedStreamCtx, seedStreamStore := seedStreamAdmitted(t, seedStreamGW, t.Context())
	seedStreamWire := seedStreamResponse(seedStreamCtx, seedStreamGW, seedStreamInfo, streamRequestBody)
	seedStreamRequireError(t, seedStreamWire.Body.String(), "service_unavailable_error", "upstream provider unavailable")
	require.Zero(t, seedStreamUp.totalCalls())
	require.Zero(t, seedStreamStore.factsCalls)
	require.Equal(t, []string{seedStreamStore.admitted[0].InvocationID}, seedStreamStore.voided)
}

func seedStreamPair(t *testing.T, seedStreamText string) (*rt03Upstream, *rt03Upstream, stubModelResolver) {
	t.Helper()
	seedStreamPrimary := newRT03Upstream(t, func(rt03Call) rt03Response { return rt03Down() })
	seedStreamBackup := seedStreamAnswer(t, seedStreamFrame(seedStreamText)+seedStreamDone)
	seedStreamModels := stubModelResolver{
		"m1": {ModelName: "m1", Provider: "openai", UpstreamURL: seedStreamPrimary.srv.URL, Enabled: true, FailoverModels: []string{"f1"}},
		"f1": {ModelName: "f1", Provider: "openai", UpstreamURL: seedStreamBackup.srv.URL, Enabled: true},
	}
	return seedStreamPrimary, seedStreamBackup, seedStreamModels
}

func seedStreamFallback(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamPrimary, seedStreamBackup, seedStreamModels := seedStreamPair(t, seedStreamText)
	seedStreamGW := circuitGateway(t, seedStreamPrimary.srv.URL, seedStreamModels, circuit.ScopePerEndpoint, 1)
	seedStreamGW.cfg.DecisionHeaderEnabled = true
	for range 2 {
		seedStreamWire := seedStreamResponse(t.Context(), seedStreamGW, seedStreamModels["m1"], streamRequestBody)
		require.Equal(t, http.StatusOK, seedStreamWire.Code)
		require.Equal(t, seedStreamFrame(seedStreamText)+seedStreamDone, seedStreamWire.Body.String())
		require.Contains(t, seedStreamWire.Result().Header.Get("X-Yabanin-Decision"), `"from":"m1"`)
		require.Equal(t, "no", seedStreamWire.Result().Header.Get("X-Accel-Buffering"))
	}
	require.Equal(t, 1, seedStreamPrimary.totalCalls(), "the open circuit prevents a second dial")
	require.Equal(t, 2, seedStreamBackup.totalCalls())
	require.Equal(t, "f1", seedStreamBackup.callAt(1).Model)
}

func seedStreamFallbackDenied(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamPrimary, seedStreamBackup, seedStreamModels := seedStreamPair(t, seedStreamText)
	seedStreamGW := rt03Gateway(t, seedStreamPrimary.srv.URL, seedStreamModels, &rt02Access{deny: map[string]bool{"f1": true}})
	seedStreamWire := seedStreamResponse(t.Context(), seedStreamGW, seedStreamModels["m1"], streamRequestBody)
	require.Equal(t, http.StatusForbidden, seedStreamWire.Code)
	seedStreamRequireError(t, seedStreamWire.Body.String(), "permission_denied_error", "f1")
	require.Equal(t, 1, seedStreamPrimary.totalCalls())
	require.Zero(t, seedStreamBackup.totalCalls())
}

func seedStreamRawNoFallback(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamPrimary, seedStreamBackup, seedStreamModels := seedStreamPair(t, seedStreamText)
	seedStreamGW := rt03Gateway(t, seedStreamPrimary.srv.URL, seedStreamModels, nil)
	var seedStreamLogs bytes.Buffer
	seedStreamGW.log = seedStreamLogger(&seedStreamLogs)
	seedStreamWire := httptest.NewRecorder()
	seedStreamServe(t.Context(), seedStreamGW, seedStreamWire, seedStreamModels["m1"], string(streamBody(t, "native-alias", seedStreamText)), true)
	seedStreamRequireError(t, seedStreamWire.Body.String(), "api_error", "upstream")
	require.Contains(t, seedStreamLogs.String(), "raw-body mode: disabling fallback chain")
	require.Equal(t, 1, seedStreamPrimary.totalCalls())
	require.Equal(t, "native-alias", seedStreamPrimary.callAt(0).Model)
	require.Zero(t, seedStreamBackup.totalCalls())
}

func seedStreamAdapterTools(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamBody := strings.ReplaceAll(n07p6t04StreamToolsBody, `"hi"`, `"`+seedStreamText+`"`)
	seedStreamAdapterRefusal(t, "bedrock", seedStreamBody, "capability_not_supported", "tools/tool_choice are not supported")
}

func seedStreamAdapterImage(t *testing.T, _ string) {
	t.Helper()
	seedStreamAdapterRefusal(t, "bedrock", `{"model":"m1","stream":true,"messages":[{"role":"user","content":[`+t02ImagePartMessage+`]}]}`, "unsupported_feature", "image inputs are not supported")
}

func seedStreamAdapterTranslation(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamAdapterRefusal(t, "anthropic", `{"model":"m1","stream":true,"messages":[{"role":"user","content":"`+seedStreamText+`"}],"reasoning_effort":"high"}`, "", "reasoning_effort")
}

func seedStreamAdapterRefusal(t *testing.T, seedStreamProvider, seedStreamBody, seedStreamCode, seedStreamMessage string) {
	t.Helper()
	seedStreamUp := seedStreamAnswer(t, seedStreamDone)
	seedStreamGW := streamTestGateway(seedStreamUp.srv.URL)
	seedStreamWire := seedStreamResponse(t.Context(), seedStreamGW, seedStreamInfo(seedStreamUp.srv.URL, seedStreamProvider), seedStreamBody)
	require.Equal(t, http.StatusBadRequest, seedStreamWire.Code)
	seedStreamRequireError(t, seedStreamWire.Body.String(), "invalid_request_error", seedStreamMessage)
	if seedStreamCode != "" {
		require.Contains(t, seedStreamWire.Body.String(), `"code":"`+seedStreamCode+`"`)
	}
	require.Zero(t, seedStreamUp.totalCalls())
}

func seedStreamCredentialsUnavailable(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamUp := newPoolUpstream(t, "", true)
	seedStreamStore := newStubCredPoolStore(poolCreds3()...)
	seedStreamGW := credPoolGateway(t, seedStreamUp.srv.URL, seedStreamStore, &stubOrgVersions{versions: map[string]int64{}})
	seedStreamHealthy := byokChatRequest(seedStreamGW, "org-a", "glm-5.3", seedStreamText, true)
	require.Contains(t, seedStreamHealthy.Body.String(), `"content":"hi"`)
	seedStreamStore.mu.Lock()
	seedStreamStore.listErr = errors.New("seed credential store offline")
	seedStreamStore.mu.Unlock()
	seedStreamGW.credPool.invalidate("org-a", zaiCodingProvider, seedStreamUp.srv.URL)
	seedStreamWire := byokChatRequest(seedStreamGW, "org-a", "glm-5.3", seedStreamText, true)
	seedStreamRequireError(t, seedStreamWire.Body.String(), "api_error", "upstream")
	require.NotContains(t, seedStreamWire.Body.String(), "sk-pool-key")
	require.Equal(t, 1, seedStreamUp.dials())
}

func seedStreamCanceledDial(t *testing.T, _ string) {
	t.Helper()
	seedStreamCtx, seedStreamCancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer seedStreamCancel()
	seedStreamRun := &streamRun{}
	seedStreamStatus, seedStreamErr := seedStreamRun.dialAttempt(seedStreamCtx, resolver.ModelInfo{})
	require.Zero(t, seedStreamStatus)
	require.ErrorIs(t, seedStreamErr, context.DeadlineExceeded)
	require.Nil(t, seedStreamRun.streamResp)
}

func seedStreamPoolRefusal(t *testing.T, _ string) {
	t.Helper()
	seedStreamGW := streamTestGateway(seedStreamURL)
	seedStreamRun := &streamRun{gw: seedStreamGW, body: []byte(streamRequestBody)}
	seedStreamStatus, seedStreamErr := seedStreamRun.dialAttempt(t.Context(), seedStreamInfo("ftp://unused.invalid", "openai"))
	require.Equal(t, http.StatusBadGateway, seedStreamStatus)
	require.ErrorContains(t, seedStreamErr, "upstream client for openai")
	require.Zero(t, seedStreamGW.pool.Size())
}

func seedStreamUnknownOutcome(t *testing.T, _ string) {
	t.Helper()
	var seedStreamHits atomic.Int32
	seedStreamUp := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, seedStreamReq *http.Request) {
		seedStreamHits.Add(1)
		_, _ = io.Copy(io.Discard, seedStreamReq.Body)
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(seedStreamUp.Close)
	seedStreamGW := streamTestGateway(seedStreamUp.URL)
	seedStreamGW.retryPolicy = seedStreamRetryPolicy()
	seedStreamWire := seedStreamResponse(t.Context(), seedStreamGW, seedStreamInfo(seedStreamUp.URL, "openai"), streamRequestBody)
	require.Equal(t, http.StatusBadGateway, seedStreamWire.Code)
	seedStreamRequireError(t, seedStreamWire.Body.String(), "api_error", "upstream outcome unknown; request was not retried")
	require.Equal(t, int32(1), seedStreamHits.Load())
}

func seedStreamUnknownNoStatus(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamWire := httptest.NewRecorder()
	seedStreamEvents := captureEvents(t)
	seedStreamRun := &streamRun{w: seedStreamWire, ctx: t.Context(),
		lastErr: unknownOutcomeError(errors.New(seedStreamText))}
	seedStreamRun.finishConnectFailure()
	require.Equal(t, http.StatusBadGateway, seedStreamWire.Code)
	seedStreamRequireError(t, seedStreamWire.Body.String(), "api_error", "upstream outcome unknown; request was not retried")
	require.NotContains(t, seedStreamWire.Body.String(), seedStreamText)
	require.Empty(t, seedStreamEvents())
}

func seedStreamNoRoutingDecision(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamUp := seedStreamAnswer(t, seedStreamDone)
	seedStreamGW := streamTestGateway(seedStreamUp.srv.URL)
	seedStreamWire := httptest.NewRecorder()
	seedStreamRun := &streamRun{gw: seedStreamGW, w: seedStreamWire, ctx: t.Context(),
		l: seedStreamGW.log, body: streamBody(t, "client-alias", seedStreamText)}
	seedStreamCandidate := seedStreamInfo(seedStreamUp.srv.URL, "openai")
	seedStreamFlusher, seedStreamOK := seedStreamRun.admit(seedStreamCandidate)
	require.True(t, seedStreamOK)
	require.Equal(t, "m1", seedStreamRun.requestedModel)
	require.Empty(t, seedStreamWire.Header().Get("X-Yabanin-Decision"))
	require.Same(t, seedStreamWire, seedStreamFlusher)
	require.Zero(t, seedStreamUp.totalCalls(), "admit is not a dispatch")
}

func seedStreamConnectFactsFailure(t *testing.T, _ string) {
	t.Helper()
	seedStreamUp, _ := n07rlUpstreamRateLimited(t, "4")
	seedStreamGW := streamTestGateway(seedStreamUp.URL)
	var seedStreamLogs bytes.Buffer
	seedStreamGW.log = seedStreamLogger(&seedStreamLogs)
	seedStreamCtx, seedStreamStore := seedStreamAdmitted(t, seedStreamGW, t.Context())
	seedStreamStore.factsErr = errors.New("seed terminal store offline")
	seedStreamWire := seedStreamResponse(seedStreamCtx, seedStreamGW, seedStreamInfo(seedStreamUp.URL, "openai"), streamRequestBody)
	seedStreamRequireError(t, seedStreamWire.Body.String(), "rate_limit_exceeded", "upstream")
	require.Equal(t, "4", seedStreamWire.Result().Header.Get("Retry-After"))
	require.Equal(t, 1, seedStreamStore.factsCalls)
	require.Contains(t, seedStreamLogs.String(), "event withheld from consumer")
}

func seedStreamRetryPolicy() retry.Policy {
	return retry.Policy{MaxAttempts: 2, BaseDelay: time.Nanosecond, MaxDelay: time.Nanosecond}
}

func seedStreamRetrySuccess(t *testing.T, seedStreamText string) {
	t.Helper()
	var seedStreamHits atomic.Int32
	seedStreamExpected := seedStreamFrame(seedStreamText) + seedStreamDone
	seedStreamUp := newRT03Upstream(t, func(rt03Call) rt03Response {
		if seedStreamHits.Add(1) == 1 {
			return rt03Down()
		}
		return rt03Response{Body: seedStreamExpected, ContentType: "text/event-stream"}
	})
	seedStreamGW := streamTestGateway(seedStreamUp.srv.URL)
	seedStreamGW.retryPolicy = seedStreamRetryPolicy()
	seedStreamCounter := metrics.RetryTotal.WithLabelValues("1", "200")
	seedStreamBefore := testutil.ToFloat64(seedStreamCounter)
	seedStreamWire := seedStreamResponse(t.Context(), seedStreamGW, seedStreamInfo(seedStreamUp.srv.URL, "openai"), streamRequestBody)
	require.Equal(t, seedStreamExpected, seedStreamWire.Body.String())
	require.Equal(t, 2, seedStreamUp.totalCalls())
	require.InDelta(t, seedStreamBefore+1, testutil.ToFloat64(seedStreamCounter), 0)
}

func seedStreamRetryZeroStatus(t *testing.T, _ string) {
	t.Helper()
	seedStreamUp := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	seedStreamUp.Close()
	seedStreamGW := streamTestGateway(seedStreamUp.URL)
	seedStreamGW.retryPolicy = seedStreamRetryPolicy()
	seedStreamCounter := metrics.RetryTotal.WithLabelValues("1", "0")
	seedStreamBefore := testutil.ToFloat64(seedStreamCounter)
	seedStreamRun := &streamRun{gw: seedStreamGW, body: []byte(streamRequestBody), start: time.Now()}
	seedStreamStatus, seedStreamErr := seedStreamRun.dialAttempt(t.Context(), seedStreamInfo(seedStreamUp.URL, "openai"))
	require.Zero(t, seedStreamStatus)
	require.True(t, retry.DefinitelyNotSent(seedStreamErr))
	require.InDelta(t, seedStreamBefore+1, testutil.ToFloat64(seedStreamCounter), 0)
}

func seedStreamPolicyDenied(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamCheckPolicyDenial(t, seedStreamText, false)
}

func seedStreamPolicyDeniedFactsFailure(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamCheckPolicyDenial(t, seedStreamText, true)
}

const seedStreamDenyPhrase = "blocked-phrase"

// seedStreamPolicyDenialGateway builds an enforcing gateway whose upstream
// answer carries the denied phrase.
func seedStreamPolicyDenialGateway(t *testing.T, seedStreamText string) (*rt03Upstream, *gateway) {
	t.Helper()
	seedStreamUp := seedStreamAnswer(t, seedStreamFrame(seedStreamText+" "+seedStreamDenyPhrase)+seedStreamDone)
	seedStreamGW := withUpstream(streamPolicyGateway(t, PolicyModeEnforce, streamDenyPrefixYAML(seedStreamDenyPhrase)), seedStreamUp.srv.URL)
	return seedStreamUp, seedStreamGW
}

func seedStreamCheckPolicyDenial(t *testing.T, seedStreamText string, seedStreamFactsFail bool) {
	t.Helper()
	seedStreamUp, seedStreamGW := seedStreamPolicyDenialGateway(t, seedStreamText)
	seedStreamCtx, seedStreamStore := seedStreamAdmitted(t, seedStreamGW, t.Context())
	if seedStreamFactsFail {
		seedStreamStore.factsErr = errors.New("seed terminal store offline")
	}
	seedStreamEvents := captureEvents(t)
	seedStreamWire := newSyncRecorder()
	seedStreamServe(seedStreamCtx, seedStreamGW, seedStreamWire, seedStreamInfo(seedStreamUp.srv.URL, "openai"), streamRequestBody, false)
	require.Equal(t, 1, seedStreamStore.factsCalls)
	require.NotContains(t, seedStreamWire.body(), seedStreamDenyPhrase)
	require.Contains(t, seedStreamWire.body(), "request blocked by organization policy")
	if seedStreamFactsFail {
		require.Empty(t, seedStreamEvents())
		require.NotContains(t, seedStreamWire.body(), "[DONE]")
		return
	}
	seedStreamRequireError(t, seedStreamWire.body(), "api_error", "request blocked by organization policy")
	seedStreamPublished := seedStreamEvents()
	require.Len(t, seedStreamPublished, 1)
	require.Equal(t, "request.failed", seedStreamPublished[0].EventType)
	require.Equal(t, "policy_denied", seedStreamPublished[0].Termination)
	require.Empty(t, seedStreamPublished[0].UpstreamResponse)
}

func seedStreamPolicyFinal(t *testing.T, seedStreamText string) {
	t.Helper()
	const seedStreamTrigger = "final-audit-phrase"
	seedStreamExpected := seedStreamFrame(seedStreamText+" "+seedStreamTrigger) + seedStreamDone
	seedStreamUp := seedStreamAnswer(t, seedStreamExpected)
	seedStreamGW := withUpstream(streamPolicyGateway(t, PolicyModeEnforce, streamDenyFinalYAML(seedStreamTrigger)), seedStreamUp.srv.URL)
	seedStreamEvents := captureEvents(t)
	seedStreamWire := seedStreamResponse(t.Context(), seedStreamGW, seedStreamInfo(seedStreamUp.srv.URL, "openai"), streamRequestBody)
	require.Equal(t, seedStreamExpected, seedStreamWire.Body.String())
	seedStreamPublished := seedStreamEvents()
	require.Len(t, seedStreamPublished, 1)
	require.Equal(t, "request.completed", seedStreamPublished[0].EventType)
	seedStreamDecisions := parseDecisions(t, seedStreamPublished[0].Policy)
	require.Len(t, seedStreamDecisions, 1)
	require.Equal(t, "flag", seedStreamDecisions[0].Verdict)
}

func seedStreamPolicyMalformed(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamExpected := seedStreamFrame(seedStreamText) + seedStreamDone
	seedStreamUp := seedStreamAnswer(t, seedStreamExpected)
	seedStreamYAML := strings.Replace(t09HoldYAML(), "prefix_tokens: 100000", `prefix_tokens: "not-an-integer"`, 1)
	seedStreamGW := withUpstream(streamPolicyGateway(t, PolicyModeEnforce, seedStreamYAML), seedStreamUp.srv.URL)
	var seedStreamLogs bytes.Buffer
	seedStreamGW.log = seedStreamLogger(&seedStreamLogs)
	seedStreamWire := newSyncRecorder()
	seedStreamServe(t.Context(), seedStreamGW, seedStreamWire, seedStreamInfo(seedStreamUp.srv.URL, "openai"), streamRequestBody, false)
	require.Equal(t, seedStreamExpected, seedStreamWire.body())
	require.Contains(t, seedStreamLogs.String(), "stream prefix policy params malformed")
}

func seedStreamPolicyInterrupted(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamPrefix := seedStreamFrame(seedStreamText)
	seedStreamUp := seedStreamBrokenUpstream(t, seedStreamPrefix+`data: {"choices":[{"delta":{"content":"torn-tail`)
	seedStreamGW := withUpstream(streamPolicyGateway(t, PolicyModeEnforce, t09HoldYAML()), seedStreamUp.URL)
	seedStreamWire := newSyncRecorder()
	seedStreamServe(t.Context(), seedStreamGW, seedStreamWire, seedStreamInfo(seedStreamUp.URL, "openai"), streamRequestBody, false)
	require.True(t, strings.HasPrefix(seedStreamWire.body(), seedStreamPrefix))
	require.NotContains(t, seedStreamWire.body(), "torn-tail")
	seedStreamRequireError(t, seedStreamWire.body(), "api_error", "stream interrupted")
}

func seedStreamToolGate(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamUp := seedStreamAnswer(t, seedStreamFrame(seedStreamText)+toolUsageSSEFixture)
	seedStreamGW := streamTestGateway(seedStreamUp.srv.URL)
	seedStreamGW.toolPolicies = gateWith(denyTool("apply_patch")).toolPolicies
	seedStreamEvents := captureEvents(t)
	seedStreamWire := seedStreamResponse(t.Context(), seedStreamGW, seedStreamInfo(seedStreamUp.srv.URL, "openai"), streamRequestBody)
	require.Contains(t, seedStreamWire.Body.String(), seedStreamText)
	require.Contains(t, seedStreamWire.Body.String(), `"finish_reason":"stop"`)
	require.NotContains(t, seedStreamWire.Body.String(), "apply_patch")
	require.True(t, strings.HasSuffix(seedStreamWire.Body.String(), seedStreamDone))
	seedStreamPublished := seedStreamEvents()
	require.Len(t, seedStreamPublished, 1)
	require.Equal(t, int64(42), seedStreamPublished[0].TokensIn)
	require.Equal(t, int64(7), seedStreamPublished[0].TokensOut)
}

// Advertised length exceeds delivery, so the reader sees bytes followed by io.ErrUnexpectedEOF.
func seedStreamBrokenUpstream(t *testing.T, seedStreamBody string) *httptest.Server {
	t.Helper()
	seedStreamUp := httptest.NewServer(http.HandlerFunc(func(seedStreamW http.ResponseWriter, _ *http.Request) {
		seedStreamW.Header().Set("Content-Type", "text/event-stream")
		seedStreamW.Header().Set("Content-Length", strconv.Itoa(len(seedStreamBody)+17))
		printSSEFixture(t, seedStreamW, seedStreamBody)
	}))
	t.Cleanup(seedStreamUp.Close)
	return seedStreamUp
}

func seedStreamDrainAfterDone(t *testing.T, seedStreamText string) {
	t.Helper()
	t.Setenv("YABANIN_LOG_CONTENT_PROFILE", "legacy")
	seedStreamExpected := seedStreamFrame(seedStreamText) + seedStreamDone
	seedStreamUp := seedStreamBrokenUpstream(t, seedStreamExpected)
	seedStreamGW := streamTestGateway(seedStreamUp.URL)
	seedStreamEvents := captureEvents(t)
	seedStreamWire := seedStreamResponse(seedStreamWithGate(t.Context()), seedStreamGW, seedStreamInfo(seedStreamUp.URL, "openai"), streamRequestBody)
	require.Equal(t, seedStreamExpected, seedStreamWire.Body.String())
	seedStreamPublished := seedStreamEvents()
	require.Len(t, seedStreamPublished, 1)
	require.Equal(t, "request.failed", seedStreamPublished[0].EventType)
	require.Equal(t, "upstream_error", seedStreamPublished[0].Termination)
	require.Contains(t, seedStreamPublished[0].Error, "unexpected EOF")
}

func seedStreamDrainFactsFailure(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamPrefix := seedStreamFrame(seedStreamText)
	seedStreamUp := seedStreamBrokenUpstream(t, seedStreamPrefix)
	seedStreamGW := streamTestGateway(seedStreamUp.URL)
	var seedStreamLogs bytes.Buffer
	seedStreamGW.log = seedStreamLogger(&seedStreamLogs)
	seedStreamCtx, seedStreamStore := seedStreamAdmitted(t, seedStreamGW, t.Context())
	seedStreamStore.factsErr = errors.New("seed terminal store offline")
	seedStreamEvents := captureEvents(t)
	seedStreamWire := seedStreamResponse(seedStreamCtx, seedStreamGW, seedStreamInfo(seedStreamUp.URL, "openai"), streamRequestBody)
	require.True(t, strings.HasPrefix(seedStreamWire.Body.String(), seedStreamPrefix))
	seedStreamRequireError(t, seedStreamWire.Body.String(), "api_error", "stream interrupted")
	require.Empty(t, seedStreamEvents())
	require.Equal(t, 1, seedStreamStore.factsCalls)
	require.Contains(t, seedStreamLogs.String(), "event withheld from consumer")
}

func seedStreamDrainIdle(t *testing.T, seedStreamText string) {
	t.Helper()
	t.Setenv("YABANIN_LOG_CONTENT_PROFILE", "legacy")
	seedStreamPrefix := seedStreamFrame(seedStreamText)
	seedStreamUp := seedStreamStallingUpstream(t, seedStreamPrefix)
	seedStreamGW := streamTestGateway(seedStreamUp.URL)
	seedStreamGW.streamIdleTimeout = 75 * time.Millisecond
	seedStreamCtx, seedStreamCancel := context.WithTimeout(t.Context(), time.Second)
	defer seedStreamCancel()
	seedStreamCtx, seedStreamStore := seedStreamAdmitted(t, seedStreamGW, seedStreamCtx)
	seedStreamEvents := captureEvents(t)
	seedStreamWire := seedStreamResponse(seedStreamCtx, seedStreamGW, seedStreamInfo(seedStreamUp.URL, "openai"), streamRequestBody)
	require.NoError(t, seedStreamCtx.Err(), "the watchdog cancels the upstream, not the client context")
	require.True(t, strings.HasPrefix(seedStreamWire.Body.String(), seedStreamPrefix))
	seedStreamRequireError(t, seedStreamWire.Body.String(), "api_error", "upstream stream idle timeout")
	seedStreamPublished := seedStreamEvents()
	require.Len(t, seedStreamPublished, 1)
	require.Equal(t, "idle_timeout", seedStreamPublished[0].Termination)
	require.Contains(t, seedStreamPublished[0].ProcessedResponse, seedStreamText)
	seedStreamRows := attemptCaptureRecords(t, seedStreamStore)
	require.Len(t, seedStreamRows, 1)
	require.Equal(t, "idle_timeout", seedStreamRows[0].Termination)
	require.Equal(t, "timeout", seedStreamRows[0].ErrorClass)
}

func seedStreamStallingUpstream(t *testing.T, seedStreamPrefix string) *httptest.Server {
	t.Helper()
	seedStreamUp := httptest.NewServer(http.HandlerFunc(func(seedStreamW http.ResponseWriter, seedStreamReq *http.Request) {
		seedStreamW.Header().Set("Content-Type", "text/event-stream")
		printSSEFixture(t, seedStreamW, seedStreamPrefix)
		seedStreamW.(http.Flusher).Flush()
		<-seedStreamReq.Context().Done()
	}))
	t.Cleanup(seedStreamUp.Close)
	return seedStreamUp
}

type seedStreamCancelResponse struct {
	*httptest.ResponseRecorder
	seedStreamAfter int
	seedStreamStop  context.CancelFunc
}

func (seedStreamW seedStreamCancelResponse) Flush() {
	seedStreamW.ResponseRecorder.Flush()
	if seedStreamW.Body.Len() >= seedStreamW.seedStreamAfter {
		seedStreamW.seedStreamStop()
	}
}

func seedStreamDrainCanceled(t *testing.T, seedStreamText string) {
	t.Helper()
	t.Setenv("YABANIN_LOG_CONTENT_PROFILE", "legacy")
	seedStreamPrefix := seedStreamFrame(seedStreamText)
	seedStreamUp := seedStreamStallingUpstream(t, seedStreamPrefix)
	seedStreamGW := streamTestGateway(seedStreamUp.URL)
	seedStreamCtx, seedStreamCancel := context.WithTimeout(t.Context(), time.Second)
	defer seedStreamCancel()
	seedStreamCtx, seedStreamStore := seedStreamAdmitted(t, seedStreamGW, seedStreamCtx)
	seedStreamEvents := captureEvents(t)
	seedStreamWire := seedStreamCancelResponse{httptest.NewRecorder(), len(seedStreamPrefix), seedStreamCancel}
	seedStreamServe(seedStreamCtx, seedStreamGW, seedStreamWire, seedStreamInfo(seedStreamUp.URL, "openai"), streamRequestBody, false)
	require.ErrorIs(t, seedStreamCtx.Err(), context.Canceled)
	require.True(t, strings.HasPrefix(seedStreamWire.Body.String(), seedStreamPrefix))
	seedStreamRequireError(t, seedStreamWire.Body.String(), "api_error", "stream interrupted")
	seedStreamPublished := seedStreamEvents()
	require.Len(t, seedStreamPublished, 1)
	require.Equal(t, "client_cancel", seedStreamPublished[0].Termination)
	require.Contains(t, seedStreamPublished[0].ProcessedResponse, "client_cancel")
	seedStreamRows := attemptCaptureRecords(t, seedStreamStore)
	require.Len(t, seedStreamRows, 1)
	require.Equal(t, "client_cancel", seedStreamRows[0].Termination)
	require.Equal(t, "canceled", seedStreamRows[0].ErrorClass)
}

func seedStreamSuccessFactsFailure(t *testing.T, seedStreamText string) {
	t.Helper()
	seedStreamPrefix := seedStreamFrame(seedStreamText)
	seedStreamUp := seedStreamAnswer(t, seedStreamPrefix+seedStreamDone)
	seedStreamGW := streamTestGateway(seedStreamUp.srv.URL)
	seedStreamCtx, seedStreamStore := seedStreamAdmitted(t, seedStreamGW, t.Context())
	seedStreamStore.factsErr = errors.New("seed terminal store offline")
	seedStreamEvents := captureEvents(t)
	seedStreamWire := seedStreamResponse(seedStreamCtx, seedStreamGW, seedStreamInfo(seedStreamUp.srv.URL, "openai"), streamRequestBody)
	require.True(t, strings.HasPrefix(seedStreamWire.Body.String(), seedStreamPrefix+`data: {"error":`))
	seedStreamRequireError(t, seedStreamWire.Body.String(), "api_error", "NOT safe to retry")
	require.Contains(t, seedStreamWire.Body.String(), `"code":"accounting_commit_failed"`)
	require.Equal(t, 1, seedStreamStore.factsCalls)
	require.Empty(t, seedStreamEvents())
}

func seedStreamEvalgateEligible(t *testing.T, _ string) {
	t.Helper()
	seedStreamCheckEvalgate(t, "medium", true)
}

func seedStreamEvalgateIneligible(t *testing.T, _ string) {
	t.Helper()
	seedStreamCheckEvalgate(t, "easy", false)
}

func seedStreamCheckEvalgate(t *testing.T, seedStreamClass string, seedStreamEligible bool) {
	t.Helper()
	var seedStreamHits int32
	seedStreamJudge, _, _ := judgeHitServer(t, &seedStreamHits)
	seedStreamStore := newFakeVerdictStore()
	seedStreamGW := streamTestGateway(seedStreamURL)
	seedStreamGW.cfg.EvalgateSampleRate = 1
	seedStreamGW.judge = evalgate.NewJudge(seedStreamJudge.URL, nil)
	seedStreamGW.evalStore = seedStreamStore
	var seedStreamLogs bytes.Buffer
	seedStreamRun := &streamRun{gw: seedStreamGW, orgID: testOrg, reqID: "eval-stream",
		classifierClass: seedStreamClass, classifierConfidence: 0.5, l: seedStreamLogger(&seedStreamLogs)}
	seedStreamRun.recordStreamEvalgateSkip()
	require.Equal(t, seedStreamEligible, strings.Contains(seedStreamLogs.String(), "full cheap response unavailable for streaming request, judge skipped"))
	require.Zero(t, atomic.LoadInt32(&seedStreamHits))
	require.Zero(t, seedStreamStore.count())
}
