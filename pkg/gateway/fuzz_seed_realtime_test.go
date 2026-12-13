package cli

// Realtime rejects an upgrade before reading the request. On the SSE transport
// the provider's byte stream, the client's live prefix and the durable usage
// record can differ; each has its own oracle.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/reireirei/yabanin/pkg/apiformat"
	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/stretchr/testify/require"
)

const seedRealtimePath = "/v1/realtime"
const seedRealtimeRequest = `{"model":"m"}`
const seedRealtimeDone = "event: response.done\ndata: {\"response\":{\"status\":\"completed\"}}\n\n"

type seedRealtimeCase struct {
	*testing.T
	seedRealtimeInput byte
}

type seedRealtimePosture func(seedRealtimeCase)

type seedRealtimeCorpus struct{ *fuzzSeedRegistrar }

func (seedRealtimeF seedRealtimeCorpus) seedRealtimeRun(seedRealtimeCases []seedRealtimePosture) {
	for seedRealtimeIndex := range seedRealtimeCases {
		seedRealtimeF.Add(byte(seedRealtimeIndex), byte(37))
	}
	seedRealtimeF.Fuzz(func(t *testing.T, seedRealtimeIndex, seedRealtimeInput byte) {
		t.Helper()
		seedRealtimeCases[int(seedRealtimeIndex)%len(seedRealtimeCases)](seedRealtimeCase{t, seedRealtimeInput})
	})
}

// fuzzSeedRealtimeAdmission checks refusal ordering on either side of the durable start.
func fuzzSeedRealtimeAdmission(seedRealtimeF *fuzzSeedRegistrar) {
	seedRealtimeCorpus{seedRealtimeF}.seedRealtimeRun([]seedRealtimePosture{
		seedRealtimeBody("upgrade", 400, "unsupported_feature"), seedRealtimeBody("malformed", 400, "malformed JSON"),
		seedRealtimeBody("missing", 400, "model is required"), seedRealtimeBody("too large", 413, "request body too large"),
		seedRealtimeBody("unreadable", 400, "too large or malformed"), seedRealtimeBody("cancelled", 0, ""),
		seedRealtimeRefusal("residency", 403, "residency_policy_violation"), seedRealtimeRefusal("provider", 400, "realtime_not_supported_for_provider"),
		seedRealtimeRefusal("reserve", 503, "history_unavailable"), seedRealtimeRefusal("client", 502, "failed to initialise upstream client"),
		seedRealtimeRefusal("start", 503, "history_unavailable"), seedRealtimeRefusal("buffered", 501, "streaming not supported"),
		seedRealtimeUpstreamFailure(false), seedRealtimeUpstreamFailure(true),
	})
}

func seedRealtimeBody(seedRealtimeShape string, seedRealtimeCode int, seedRealtimeMessage string) seedRealtimePosture {
	return func(seedRealtimeT seedRealtimeCase) {
		seedRealtimeT.Helper()
		seedRealtimeCtx, seedRealtimeCancel := context.WithCancel(seedRealtimeT.Context())
		defer seedRealtimeCancel()
		seedRealtimeRec := httptest.NewRecorder()
		seedRealtimeReq := httptest.NewRequestWithContext(seedRealtimeCtx, http.MethodPost, seedRealtimePath, g6ErrReader{})
		switch seedRealtimeShape {
		case "upgrade":
			seedRealtimeReq.Header.Set("Upgrade", "wEbSoCkEt")
		case "malformed":
			seedRealtimeReq.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(`{"model":%d,`, seedRealtimeT.seedRealtimeInput)))
		case "missing":
			seedRealtimeReq.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(`{"session":%d}`, seedRealtimeT.seedRealtimeInput)))
		case "too large":
			seedRealtimeReq.Body = http.MaxBytesReader(seedRealtimeRec, io.NopCloser(strings.NewReader(seedRealtimeRequest)), 3)
		case "cancelled":
			seedRealtimeCancel()
		}
		(&gateway{}).realtime(seedRealtimeRec, seedRealtimeReq)
		if seedRealtimeCode == 0 {
			require.Empty(seedRealtimeT, seedRealtimeRec.Body.Bytes())
			require.Empty(seedRealtimeT, seedRealtimeRec.Header())
			return
		}
		require.Equal(seedRealtimeT, seedRealtimeCode, seedRealtimeRec.Code)
		require.Equal(seedRealtimeT, "invalid_request_error", errorType(seedRealtimeT.T, seedRealtimeRec))
		require.Contains(seedRealtimeT, seedRealtimeRec.Body.String(), seedRealtimeMessage)
	}
}

func seedRealtimeGateway(seedRealtimeT seedRealtimeCase, seedRealtimeURL string) *gateway {
	seedRealtimeT.Helper()
	seedRealtimeModel := realtimeTestModel(seedRealtimeURL)
	seedRealtimeGW := r105TestGateway(seedRealtimeT.T, seedRealtimeModel)
	seedRealtimeT.Cleanup(seedRealtimeGW.pool.Close)
	return seedRealtimeGW
}

func seedRealtimeRefusal(seedRealtimeShape string, seedRealtimeCode int, seedRealtimeMessage string) seedRealtimePosture {
	return func(seedRealtimeT seedRealtimeCase) {
		seedRealtimeT.Helper()
		var seedRealtimeHits atomic.Int32
		seedRealtimeServer := httptest.NewServer(http.HandlerFunc(func(seedRealtimeW http.ResponseWriter, _ *http.Request) {
			seedRealtimeHits.Add(1)
			seedRealtimeW.WriteHeader(500)
		}))
		seedRealtimeT.Cleanup(seedRealtimeServer.Close)
		seedRealtimeGW := seedRealtimeGateway(seedRealtimeT, seedRealtimeServer.URL)
		seedRealtimeConfigureRefusal(seedRealtimeT, seedRealtimeGW, seedRealtimeShape)
		seedRealtimeRec := httptest.NewRecorder()
		var seedRealtimeW http.ResponseWriter = seedRealtimeRec
		if seedRealtimeShape == "buffered" {
			seedRealtimeW = struct{ http.ResponseWriter }{seedRealtimeRec}
		}
		seedRealtimeReq := httptest.NewRequestWithContext(seedRealtimeT.Context(), http.MethodPost, seedRealtimePath, strings.NewReader(fmt.Sprintf(`{"model":"m","input":%d}`, seedRealtimeT.seedRealtimeInput)))
		seedRealtimeReq.Header.Set("Authorization", "Bearer test-key")
		seedRealtimeRouter := chi.NewRouter()
		seedRealtimeGW.routes(seedRealtimeRouter)
		seedRealtimeRouter.ServeHTTP(seedRealtimeW, seedRealtimeReq)
		require.Equal(seedRealtimeT, seedRealtimeCode, seedRealtimeRec.Code, seedRealtimeRec.Body.String())
		require.Contains(seedRealtimeT, seedRealtimeRec.Body.String(), seedRealtimeMessage)
		require.Zero(seedRealtimeT, seedRealtimeHits.Load())
		require.Empty(seedRealtimeT, g6FactsStore(seedRealtimeGW).admitted)
	}
}

func seedRealtimeConfigureRefusal(seedRealtimeT seedRealtimeCase, seedRealtimeGW *gateway, seedRealtimeShape string) {
	seedRealtimeT.Helper()
	seedRealtimeModel := realtimeTestModel(seedRealtimeGW.cfg.Provider)
	switch seedRealtimeShape {
	case "residency":
		seedRealtimeGW.residencyEnforcer = fakeResidency{dec: policy.Decision{Allowed: false, Region: "EU", Reason: "outside region"}}
	case "provider":
		seedRealtimeModel.Provider = "anthropic"
	case "reserve":
		seedRealtimeGW.admission = historyOnlyController(seedRealtimeT.T, stubHistoryProbe{state: budget.HistoryStateWriteUnavailable}, budget.HistoryModeReject)
	case "client":
		seedRealtimeModel.UpstreamURL = "ftp://127.0.0.1"
	case "start":
		g6FactsStore(seedRealtimeGW).admitErr = errG6Admit
	}
	seedRealtimeGW.res = stubModelResolver{"m": seedRealtimeModel}
}

func seedRealtimeUpstreamFailure(seedRealtimeAbort bool) seedRealtimePosture {
	return func(seedRealtimeT seedRealtimeCase) {
		seedRealtimeT.Helper()
		var seedRealtimeHits atomic.Int32
		seedRealtimeServer := httptest.NewServer(http.HandlerFunc(func(seedRealtimeW http.ResponseWriter, _ *http.Request) {
			seedRealtimeHits.Add(1)
			if seedRealtimeAbort {
				panic(http.ErrAbortHandler)
			}
			seedRealtimeW.WriteHeader(http.StatusUnauthorized)
		}))
		seedRealtimeT.Cleanup(seedRealtimeServer.Close)
		seedRealtimeGW := seedRealtimeGateway(seedRealtimeT, seedRealtimeServer.URL)
		seedRealtimeRec := postR105(seedRealtimeT.T, seedRealtimeGW, seedRealtimePath, seedRealtimeRequest, nil)
		require.Equal(seedRealtimeT, 502, seedRealtimeRec.Code)
		require.Equal(seedRealtimeT, "api_error", errorType(seedRealtimeT.T, seedRealtimeRec))
		require.Equal(seedRealtimeT, "application/json; charset=utf-8", seedRealtimeRec.Header().Get("Content-Type"))
		require.Len(seedRealtimeT, g6FactsStore(seedRealtimeGW).admitted, 1)
		require.EqualValues(seedRealtimeT, 1, seedRealtimeHits.Load())
	}
}

// fuzzSeedRealtimeRelay checks SSE framing, read-side usage and the cause of termination.
func fuzzSeedRealtimeRelay(seedRealtimeF *fuzzSeedRegistrar) {
	seedRealtimeCorpus{seedRealtimeF}.seedRealtimeRun([]seedRealtimePosture{
		seedRealtimeSession("healthy"), seedRealtimeSession("facts"), seedRealtimeSession("broken"), seedRealtimeIdle,
		seedRealtimeTornCancel, seedRealtimeLostClient("\n\n: queued\n"), seedRealtimeLostClient("\r"),
		seedRealtimeLineLimit(false), seedRealtimeLineLimit(true), seedRealtimeStreamLimit,
	})
}

func seedRealtimeSession(seedRealtimeShape string) seedRealtimePosture {
	return func(seedRealtimeT seedRealtimeCase) {
		seedRealtimeT.Helper()
		seedRealtimePrefix := ": keepalive\nevent: response.done\ndata: {}\n\ndata: {\"usage\":{\"input_tokens\":2}}\n\n"
		seedRealtimeTokens := int(seedRealtimeT.seedRealtimeInput) + 1
		seedRealtimeLast := fmt.Sprintf("event: response.done\rdata: {\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":%d,\"output_tokens\":3}}}\r", seedRealtimeTokens)
		seedRealtimeWire := seedRealtimePrefix + seedRealtimeLast
		seedRealtimeServer := httptest.NewServer(http.HandlerFunc(func(seedRealtimeW http.ResponseWriter, _ *http.Request) {
			seedRealtimeW.Header().Set("Content-Type", "text/event-stream")
			if seedRealtimeShape == "broken" {
				seedRealtimeW.Header().Set("Content-Length", strconv.Itoa(len(seedRealtimeWire)+10))
			}
			_, _ = io.WriteString(seedRealtimeW, seedRealtimeWire)
		}))
		seedRealtimeT.Cleanup(seedRealtimeServer.Close)
		seedRealtimeGW := seedRealtimeGateway(seedRealtimeT, seedRealtimeServer.URL)
		seedRealtimeStore := g6FactsStore(seedRealtimeGW)
		var seedRealtimeLogs bytes.Buffer
		seedRealtimeGW.log = slog.New(slog.NewTextHandler(&seedRealtimeLogs, nil))
		if seedRealtimeShape != "healthy" {
			seedRealtimeStore.factsErr = errG6Facts
		}
		seedRealtimeRec := postR105(seedRealtimeT.T, seedRealtimeGW, seedRealtimePath, seedRealtimeRequest, nil)
		require.Equal(seedRealtimeT, 200, seedRealtimeRec.Code)
		require.Equal(seedRealtimeT, "text/event-stream", seedRealtimeRec.Header().Get("Content-Type"))
		require.Equal(seedRealtimeT, 1, seedRealtimeStore.factsCalls)
		if seedRealtimeShape == "healthy" {
			require.Equal(seedRealtimeT, seedRealtimeWire+"\r\n", seedRealtimeRec.Body.String())
			require.Len(seedRealtimeT, seedRealtimeStore.facts, 1)
			require.Equal(seedRealtimeT, strconv.Itoa(seedRealtimeTokens), seedRealtimeStore.facts[0].Fields["tokens_in"])
			require.Equal(seedRealtimeT, "3", seedRealtimeStore.facts[0].Fields["tokens_out"])
			return
		}
		require.True(seedRealtimeT, strings.HasPrefix(seedRealtimeRec.Body.String(), seedRealtimePrefix))
		require.NotContains(seedRealtimeT, seedRealtimeRec.Body.String(), `"status":"completed"`)
		require.Empty(seedRealtimeT, seedRealtimeStore.facts)
		if seedRealtimeShape == "broken" {
			require.Contains(seedRealtimeT, seedRealtimeRec.Body.String(), "stream interrupted")
			require.Contains(seedRealtimeT, seedRealtimeLogs.String(), "event withheld from consumer")
			return
		}
		require.Contains(seedRealtimeT, seedRealtimeRec.Body.String(), "accounting_commit_failed")
	}
}

func seedRealtimeIdle(seedRealtimeT seedRealtimeCase) {
	seedRealtimeT.Helper()
	seedRealtimeServer := httptest.NewServer(http.HandlerFunc(func(seedRealtimeW http.ResponseWriter, seedRealtimeR *http.Request) {
		seedRealtimeW.WriteHeader(http.StatusOK)
		seedRealtimeW.(http.Flusher).Flush()
		select {
		case <-seedRealtimeR.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	seedRealtimeT.Cleanup(seedRealtimeServer.Close)
	seedRealtimeGW := seedRealtimeGateway(seedRealtimeT, seedRealtimeServer.URL)
	seedRealtimeGW.streamIdleTimeout = time.Millisecond
	seedRealtimeRec := postR105(seedRealtimeT.T, seedRealtimeGW, seedRealtimePath, seedRealtimeRequest, nil)
	require.Equal(seedRealtimeT, 200, seedRealtimeRec.Code)
	require.Contains(seedRealtimeT, seedRealtimeRec.Body.String(), "upstream stream idle timeout")
	require.Len(seedRealtimeT, g6FactsStore(seedRealtimeGW).facts, 1)
}

func seedRealtimeTornCancel(seedRealtimeT seedRealtimeCase) {
	seedRealtimeT.Helper()
	seedRealtimeCtx, seedRealtimeCancel := context.WithCancel(seedRealtimeT.Context())
	seedRealtimeCancel()
	seedRealtimeTokens := int(seedRealtimeT.seedRealtimeInput) + 1
	seedRealtimePrefix := fmt.Sprintf("data: {\"usage\":{\"input_tokens\":%d}}\n\n", seedRealtimeTokens)
	seedRealtimeReader := io.MultiReader(strings.NewReader(seedRealtimePrefix+"data: {\"usage\":{\"input_tokens\":999}}\npar"), g6ErrReader{})
	seedRealtimeRec := httptest.NewRecorder()
	seedRealtimeUsage, _, seedRealtimeTerm, seedRealtimeHold, seedRealtimeErr := (&gateway{}).realtimeRelay(seedRealtimeCtx, seedRealtimeRec, seedRealtimeRec, seedRealtimeReader, seedRealtimeCancel)
	defer seedRealtimeHold.cleanup()
	require.ErrorIs(seedRealtimeT, seedRealtimeErr, errG6Read)
	require.Equal(seedRealtimeT, budget.TerminationClientCancel, seedRealtimeTerm)
	require.Equal(seedRealtimeT, seedRealtimePrefix, seedRealtimeRec.Body.String())
	require.EqualValues(seedRealtimeT, seedRealtimeTokens, seedRealtimeUsage.PromptTokens)
}

func seedRealtimeLostClient(seedRealtimeEnd string) seedRealtimePosture {
	return func(seedRealtimeT seedRealtimeCase) {
		seedRealtimeT.Helper()
		seedRealtimeWriter := &g6FailFlushWriter{}
		seedRealtimeReader := io.MultiReader(strings.NewReader(fmt.Sprintf("data: {\"n\":%d}%s", seedRealtimeT.seedRealtimeInput, seedRealtimeEnd)), g6ErrReader{})
		_, _, seedRealtimeTerm, seedRealtimeHold, seedRealtimeErr := (&gateway{}).realtimeRelay(seedRealtimeT.Context(), seedRealtimeWriter, seedRealtimeWriter, seedRealtimeReader, nil)
		defer seedRealtimeHold.cleanup()
		require.Equal(seedRealtimeT, budget.TerminationClientCancel, seedRealtimeTerm)
		require.ErrorIs(seedRealtimeT, seedRealtimeErr, errClientGoneWrite)
	}
}

func seedRealtimeLineLimit(seedRealtimeSplit bool) seedRealtimePosture {
	return func(seedRealtimeT seedRealtimeCase) {
		seedRealtimeT.Helper()
		seedRealtimeData := strings.Repeat("x", apiformat.SSEStreamLineLimit/2)
		seedRealtimeSep := ""
		if seedRealtimeSplit {
			seedRealtimeSep = "\n"
		}
		seedRealtimeReader := io.MultiReader(strings.NewReader("data: "+seedRealtimeData+seedRealtimeSep), strings.NewReader(seedRealtimeData+"!"+seedRealtimeSep))
		seedRealtimeRec := httptest.NewRecorder()
		_, _, seedRealtimeTerm, seedRealtimeHold, seedRealtimeErr := (&gateway{}).realtimeRelay(seedRealtimeT.Context(), seedRealtimeRec, seedRealtimeRec, seedRealtimeReader, nil)
		defer seedRealtimeHold.cleanup()
		require.EqualError(seedRealtimeT, seedRealtimeErr, "upstream realtime SSE line or frame exceeds the buffering limit")
		require.Equal(seedRealtimeT, budget.TerminationUpstreamErr, seedRealtimeTerm)
		require.Empty(seedRealtimeT, seedRealtimeRec.Body.Bytes())
	}
}

func seedRealtimeStreamLimit(seedRealtimeT seedRealtimeCase) {
	seedRealtimeT.Helper()
	seedRealtimeChunk := []byte(":" + strings.Repeat("x", 32766) + "\n")
	seedRealtimeWriter := &g6DiscardWriter{}
	_, _, seedRealtimeTerm, seedRealtimeHold, seedRealtimeErr := (&gateway{}).realtimeRelay(seedRealtimeT.Context(), seedRealtimeWriter, seedRealtimeWriter, &g6RepeatReader{chunk: seedRealtimeChunk, remaining: 64<<20 + 1}, nil)
	defer seedRealtimeHold.cleanup()
	require.EqualError(seedRealtimeT, seedRealtimeErr, "upstream stream exceeds the realtime size limit")
	require.Equal(seedRealtimeT, budget.TerminationUpstreamErr, seedRealtimeTerm)
	require.Equal(seedRealtimeT, 2048, seedRealtimeWriter.flushed)
}

// fuzzSeedRealtimeTerminalHold checks which suffix bytes can escape on commit or I/O failure.
func fuzzSeedRealtimeTerminalHold(seedRealtimeF *fuzzSeedRegistrar) {
	seedRealtimeCorpus{seedRealtimeF}.seedRealtimeRun([]seedRealtimePosture{
		seedRealtimeSpill, seedRealtimeSpillRefused("create"), seedRealtimeSpillRefused("prefix"), seedRealtimeSpillRefused("append"),
		seedRealtimeClosedTail(": keepalive\r"), seedRealtimeClosedTail("data: {}\n"),
		seedRealtimeFinish("seek"), seedRealtimeFinish("read"), seedRealtimeFinish("unarmed"),
	})
}

func seedRealtimeSpill(seedRealtimeT seedRealtimeCase) {
	seedRealtimeT.Helper()
	seedRealtimeDir := seedRealtimeT.TempDir()
	seedRealtimeT.Setenv("TMPDIR", seedRealtimeDir)
	seedRealtimeRec := httptest.NewRecorder()
	seedRealtimeSink := newRealtimeRelaySink(seedRealtimeRec, seedRealtimeRec)
	seedRealtimeHold := seedRealtimeSink.hold
	seedRealtimeHold.armed = true
	defer seedRealtimeHold.cleanup()
	seedRealtimeLive := []byte(": first\n")
	seedRealtimeLarge := bytes.Repeat([]byte{seedRealtimeT.seedRealtimeInput}, 1<<20)
	seedRealtimeTail := []byte(": last\n")
	for _, seedRealtimeUnit := range [][]byte{seedRealtimeLive, []byte(seedRealtimeDone), seedRealtimeLarge, seedRealtimeTail} {
		require.NoError(seedRealtimeT, seedRealtimeHold.admit(seedRealtimeUnit))
	}
	require.Equal(seedRealtimeT, seedRealtimeLive, seedRealtimeRec.Body.Bytes())
	require.NotNil(seedRealtimeT, seedRealtimeHold.spill)
	seedRealtimeHold.release()
	seedRealtimeHold.drop()
	seedRealtimeHold.release()
	require.NoError(seedRealtimeT, seedRealtimeHold.replayErr)
	require.Equal(seedRealtimeT, bytes.Join([][]byte{seedRealtimeLive, []byte(seedRealtimeDone), seedRealtimeLarge, seedRealtimeTail}, nil), seedRealtimeRec.Body.Bytes())
	seedRealtimeEntries, seedRealtimeErr := os.ReadDir(seedRealtimeDir)
	require.NoError(seedRealtimeT, seedRealtimeErr)
	require.Empty(seedRealtimeT, seedRealtimeEntries)
}

func seedRealtimeSpillRefused(seedRealtimeFault string) seedRealtimePosture {
	return func(seedRealtimeT seedRealtimeCase) {
		seedRealtimeT.Helper()
		seedRealtimeDir := seedRealtimeT.TempDir()
		seedRealtimeT.Setenv("TMPDIR", seedRealtimeDir)
		seedRealtimeRec := httptest.NewRecorder()
		seedRealtimeHold := newRealtimeRelaySink(seedRealtimeRec, seedRealtimeRec).hold
		seedRealtimeHold.armed = true
		defer seedRealtimeHold.cleanup()
		require.NoError(seedRealtimeT, seedRealtimeHold.admit([]byte(seedRealtimeDone)))
		require.NoError(seedRealtimeT, seedRealtimeHold.admit(bytes.Repeat([]byte{seedRealtimeT.seedRealtimeInput}, 700<<10)))
		var seedRealtimeCause error = syscall.EFBIG
		switch seedRealtimeFault {
		case "create":
			seedRealtimeT.Setenv("TMPDIR", filepath.Join(seedRealtimeDir, "absent"))
			seedRealtimeCause = os.ErrNotExist
		case "prefix":
			g6SetFileSizeLimit(seedRealtimeT.T, 512<<10)
		case "append":
			g6SetFileSizeLimit(seedRealtimeT.T, 900<<10)
		}
		seedRealtimeErr := seedRealtimeHold.admit(make([]byte, 400<<10))
		require.ErrorIs(seedRealtimeT, seedRealtimeErr, seedRealtimeCause)
		require.ErrorContains(seedRealtimeT, seedRealtimeErr, "realtime terminal hold spool failed")
		seedRealtimeHold.drop()
		seedRealtimeHold.release()
		require.Empty(seedRealtimeT, seedRealtimeRec.Body.Bytes())
		seedRealtimeEntries, seedRealtimeReadErr := os.ReadDir(seedRealtimeDir)
		require.NoError(seedRealtimeT, seedRealtimeReadErr)
		require.Empty(seedRealtimeT, seedRealtimeEntries)
	}
}

func seedRealtimeClosedFile(seedRealtimeT seedRealtimeCase) *os.File {
	seedRealtimeT.Helper()
	seedRealtimeFile, seedRealtimeErr := os.CreateTemp(seedRealtimeT.TempDir(), "suffix-*")
	require.NoError(seedRealtimeT, seedRealtimeErr)
	require.NoError(seedRealtimeT, seedRealtimeFile.Close())
	return seedRealtimeFile
}

func seedRealtimeClosedTail(seedRealtimeTail string) seedRealtimePosture {
	return func(seedRealtimeT seedRealtimeCase) {
		seedRealtimeT.Helper()
		seedRealtimeRec := httptest.NewRecorder()
		seedRealtimeSink := newRealtimeRelaySink(seedRealtimeRec, seedRealtimeRec)
		seedRealtimeSink.hold.armed = true
		defer seedRealtimeSink.hold.cleanup()
		require.NoError(seedRealtimeT, seedRealtimeSink.feedChunk([]byte(seedRealtimeDone+seedRealtimeTail)))
		seedRealtimeSink.hold.spill = seedRealtimeClosedFile(seedRealtimeT)
		seedRealtimeTerm, seedRealtimeErr := seedRealtimeSink.settleEnd(seedRealtimeT.Context(), nil, io.EOF)
		require.ErrorIs(seedRealtimeT, seedRealtimeErr, os.ErrClosed)
		require.Equal(seedRealtimeT, budget.TerminationUpstreamErr, seedRealtimeTerm)
		require.Empty(seedRealtimeT, seedRealtimeRec.Body.Bytes())
	}
}

func seedRealtimeFinish(seedRealtimeFault string) seedRealtimePosture {
	return func(seedRealtimeT seedRealtimeCase) {
		seedRealtimeT.Helper()
		seedRealtimeGW := seedRealtimeGateway(seedRealtimeT, "")
		seedRealtimeStore := g6FactsStore(seedRealtimeGW)
		seedRealtimeID := newTestIdentity()
		require.NoError(seedRealtimeT, seedRealtimeID.beginPaidDispatch(seedRealtimeT.Context(), seedRealtimeStore, invocationKindStream))
		seedRealtimeRec := httptest.NewRecorder()
		var seedRealtimeLogs bytes.Buffer
		seedRealtimeSettle := realtimeSettle{
			rctx: withInvocationIdentity(seedRealtimeT.Context(), seedRealtimeID), w: seedRealtimeRec,
			l: slog.New(slog.NewTextHandler(&seedRealtimeLogs, nil)), tee: &boundedBuffer{}, started: time.Now(),
			admitted: admitted{OrgID: "org-1", RequestID: "client-req-1", Info: realtimeTestModel("")},
			resp:     &http.Response{StatusCode: 200, Header: make(http.Header)},
		}
		seedRealtimeSettle.usage.PromptTokens = int64(seedRealtimeT.seedRealtimeInput) + 1
		seedRealtimeHold := newRealtimeRelaySink(seedRealtimeRec, seedRealtimeRec).hold
		defer seedRealtimeHold.cleanup()
		if seedRealtimeFault == "unarmed" {
			seedRealtimeStore.factsErr = errG6Facts
			seedRealtimeGW.finishRealtimeSession(seedRealtimeSettle, seedRealtimeHold)
			require.Contains(seedRealtimeT, seedRealtimeLogs.String(), "terminal facts commit failed on unarmed stream")
			require.Equal(seedRealtimeT, 1, seedRealtimeStore.factsCalls)
			require.Empty(seedRealtimeT, seedRealtimeStore.facts)
			require.Empty(seedRealtimeT, seedRealtimeRec.Body.Bytes())
			return
		}
		seedRealtimeHold.armed = true
		seedRealtimeHold.suffixing = true
		seedRealtimeCause := os.ErrClosed
		if seedRealtimeFault == "seek" {
			seedRealtimeHold.spill = seedRealtimeClosedFile(seedRealtimeT)
		} else {
			seedRealtimeDir, seedRealtimeErr := os.Open(seedRealtimeT.TempDir())
			require.NoError(seedRealtimeT, seedRealtimeErr)
			seedRealtimeHold.spill = seedRealtimeDir
			seedRealtimeCause = syscall.EISDIR
		}
		seedRealtimeGW.finishRealtimeSession(seedRealtimeSettle, seedRealtimeHold)
		require.ErrorIs(seedRealtimeT, seedRealtimeHold.replayErr, seedRealtimeCause)
		require.Len(seedRealtimeT, seedRealtimeStore.facts, 1)
		require.Contains(seedRealtimeT, seedRealtimeLogs.String(), "suffix replay failed after committed facts")
		require.Empty(seedRealtimeT, seedRealtimeRec.Body.Bytes())
	}
}
