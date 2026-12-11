package cli

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/reireirei/yabanin/pkg/apiformat"
	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/stretchr/testify/require"
)

func fuzzRiGapRelay(f *fuzzSeedRegistrar) {
	riGapDispatch(f, riGapStreamCommitted, riGapStreamWithheld, riGapStreamFailed, riGapStreamTorn,
		riGapIdleSettlement, riGapLineOverflow, riGapFrameOverflow, riGapClientGone,
		riGapTornEOF, riGapFlushParser, riGapEmptyFrame, riGapInvalidUsage)
}

func riGapStreamTerminal(text string) string {
	return "event: response.completed\n" + `data: {"type":"response.completed","response":{"id":"` + text +
		`","usage":{"input_tokens":7,"output_tokens":3,"input_tokens_details":{"cached_tokens":4}}}}` + "\n\n"
}

func riGapStreamReply(t *testing.T, frames string, factsErr error) (*httptest.ResponseRecorder, *fakeInvocationStore) {
	t.Helper()
	u := seedStreamAnswer(t, frames)
	gw := g6NativeResponsesGateway(t, u.srv.URL)
	gw.streamIdleTimeout = time.Hour
	rec := httptest.NewRecorder()
	s := &nativeTerminalOrderStore{before: func() {
		// Provider success is held until durable settlement; ordinary traffic is not.
		require.NotContains(t, rec.Body.String(), "event: response.completed")
		require.Contains(t, rec.Body.String(), ": heartbeat\n\n")
	}}
	s.factsErr = factsErr
	gw.invocations = s
	body := nativeResponsesOutcomeBody(true)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", strings.NewReader(body))
	goldenIdentity(req)
	gw.responsesNative(rec, req, []byte(body))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	require.Equal(t, 1, u.totalCalls())
	require.Equal(t, 1, s.factsCalls)
	return rec, &s.fakeInvocationStore
}

func riGapStreamCommitted(t *testing.T, text string) {
	t.Helper()
	want := ": heartbeat\n\n" + riGapStreamTerminal(text)
	rec, s := riGapStreamReply(t, want+"event: response.failed\ndata: {}\n\n", nil)
	require.Equal(t, want, rec.Body.String())
	require.Equal(t, "hit", rec.Header().Get(http.TrailerPrefix+PromptCacheHeader))
	require.Len(t, s.facts, 1)
	require.Equal(t, "request.completed", s.facts[0].Fields["event_type"])
	require.Equal(t, "7", s.facts[0].Fields["tokens_in"])
	require.Equal(t, "3", s.facts[0].Fields["tokens_out"])
}

func riGapStreamWithheld(t *testing.T, text string) {
	t.Helper()
	rec, s := riGapStreamReply(t, ": heartbeat\n\n"+riGapStreamTerminal(text), errG6Facts)
	require.Equal(t, 1, strings.Count(rec.Body.String(), "event: response.failed"))
	require.Contains(t, rec.Body.String(), "accounting_commit_failed")
	require.NotContains(t, rec.Body.String(), "response.completed")
	require.Empty(t, s.facts)
}

func riGapStreamFailed(t *testing.T, text string) {
	t.Helper()
	frame := ": heartbeat\n\nevent: response.failed\n" + `data: {"type":"response.failed","response":{"error":{"message":"` + text + `"}}}` + "\n\n"
	rec, s := riGapStreamReply(t, frame, errG6Facts)
	require.Equal(t, frame, rec.Body.String())
	require.Empty(t, s.facts)
}

func riGapStreamTorn(t *testing.T, text string) {
	t.Helper()
	var fixture bodyBoundsFixture
	prefix := `data: {"type":"response.created","response":{"id":"` + text + `"}}` + "\n\n"
	u := newBodyBoundsServer(t, fixture.serveShortRead(t, http.StatusOK, []byte(prefix+"data: {}\n\n"), len(prefix)))
	s, capture := &fakeInvocationStore{factsErr: errG6Facts}, &bodyBoundsEvents{}
	gw := bodyBoundsResponsesGateway(t, u.URL, s, capture)
	var log bytes.Buffer
	gw.log = seedStreamLogger(&log)
	rec := postResponses(t, gw, nativeResponsesOutcomeBody(true))
	require.Equal(t, http.StatusOK, rec.Code)
	require.True(t, strings.HasPrefix(rec.Body.String(), prefix+"event: response.failed\n"))
	require.Contains(t, rec.Body.String(), "stream drain failed")
	require.Equal(t, 1, s.factsCalls)
	require.Empty(t, s.facts)
	require.Contains(t, log.String(), "terminal facts commit failed; event withheld from consumer")
}

func riGapIdleSettlement(t *testing.T, text string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		stream, cancel := context.WithCancel(t.Context())
		defer cancel()
		idle := newIdleReader(strings.NewReader(""), time.Second, cancel)
		defer idle.Stop()
		<-stream.Done()
		capture := &bodyBoundsEvents{}
		gw := g6NativeResponsesGateway(t, seedStreamURL)
		gw.eventNote = capture.hook
		ctx, s := seedStreamAdmitted(t, gw, t.Context())
		rec := httptest.NewRecorder()
		gw.finishResponsesStreamDrainFailure(rec, ctx, gw.log, &ssePassthroughTail{w: rec},
			admitted{OrgID: testOrg, RequestID: text}, provider.Usage{}, seedStreamURL, time.Now(), &http.Response{Header: http.Header{}}, idle, stream.Err())
		require.Contains(t, rec.Body.String(), "upstream stream idle timeout")
		require.Len(t, capture.events, 1)
		require.Equal(t, "request.failed", capture.events[0].EventType)
		require.Equal(t, "idle_timeout", capture.events[0].Termination)
		require.Len(t, s.facts, 1)
	})
}

func riGapLineOverflow(t *testing.T, text string) {
	t.Helper()
	rec := httptest.NewRecorder()
	rl := newResponsesStreamRelay(rec)
	err, clean := rl.drain(apiformat.NewSSELineReader(bufio.NewReader(strings.NewReader("data: "+text+"\n")), 4))
	require.ErrorIs(t, err, apiformat.ErrSSELineLimit)
	require.False(t, clean)
	require.Empty(t, rec.Body.String())
}

func riGapFrameOverflow(t *testing.T, text string) {
	t.Helper()
	rec := httptest.NewRecorder()
	rl := newResponsesStreamRelay(rec)
	// Resume with an exactly-full pending frame: even a short continuation must not escape.
	line := []byte("data: " + strings.Repeat("a", apiformat.SSEStreamLineLimit-7) + "\n")
	blank, overflow := rl.frames.Add(line, apiformat.SSEStreamLineLimit)
	require.False(t, blank)
	require.False(t, overflow)
	err, clean := rl.drain(apiformat.NewSSELineReader(bufio.NewReader(strings.NewReader("data: "+text+"\n")), apiformat.SSEStreamLineLimit))
	require.ErrorIs(t, err, apiformat.ErrSSELineLimit)
	require.False(t, clean)
	require.Empty(t, rec.Body.String())
}

func riGapClientGone(t *testing.T, text string) {
	t.Helper()
	w := &failWritesWriter{}
	frame := strings.TrimSuffix(riGapStreamTerminal(text), "\n")
	usage, terminal, err := relayResponsesSSE(w, &oneShotBytesReader{data: frame, err: errG6Read})
	require.ErrorIs(t, err, errClientGoneWrite)
	require.EqualValues(t, 7, usage.PromptTokens)
	require.Empty(t, terminal)
	require.Equal(t, 1, w.writes)
	writeResponsesStreamFailedCode(w, "server_error", text)
	require.Equal(t, 2, w.writes)
}

func riGapTornEOF(t *testing.T, text string) {
	t.Helper()
	rec := httptest.NewRecorder()
	frame := strings.TrimSuffix(riGapStreamTerminal(text), "\n")
	usage, terminal, err := relayResponsesSSE(rec, strings.NewReader(frame))
	require.NoError(t, err)
	require.Equal(t, frame+"\r\n", rec.Body.String())
	require.Equal(t, "response.completed", terminal)
	require.EqualValues(t, 4, usage.CacheReadTokens)
}

func riGapFlushParser(t *testing.T, text string) {
	t.Helper()
	rl := newResponsesStreamRelay(httptest.NewRecorder())
	require.Empty(t, rl.parser.Feed([]byte(strings.TrimSuffix(riGapStreamTerminal(text), "\n\n")+"\r")))
	rl.flushParser()
	require.Equal(t, "response.completed", rl.terminal)
	require.EqualValues(t, 3, rl.usage.CompletionTokens)
}

func riGapEmptyFrame(t *testing.T, _ string) {
	t.Helper()
	rec := httptest.NewRecorder()
	rl := newResponsesStreamRelay(rec)
	rl.writeFrame(nil)
	require.False(t, rec.Flushed)
	require.Empty(t, rec.Body.String())
	require.Empty(t, rl.terminal)
}

func riGapInvalidUsage(t *testing.T, text string) {
	t.Helper()
	require.Equal(t, provider.Usage{}, parseResponsesUsage([]byte(`{"usage":`+text)))
}
