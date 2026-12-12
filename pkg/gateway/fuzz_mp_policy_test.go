package cli

import (
	"context"
	"log"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/reireirei/yabanin/pkg/pipeline/streaming"
	"github.com/stretchr/testify/require"
)

func fuzzMpGapPolicy(f *fuzzSeedRegistrar) {
	mpGapDispatch(f, mpGapDeadlineMutation, mpGapFinishTail, mpGapPrefixUnavailable,
		mpGapPrefixCanceled, mpGapFinalUnavailable, mpGapMalformedIdentity, mpGapDefaultPrefix,
		mpGapUnmappableEdit, mpGapNoDecisions)
}

// mpGapWriter leaves hold resolution to the caller, not wall-clock scheduling.
func mpGapWriter(t *testing.T, runner streaming.Runner) (*sseStreamPolicyWriter, *httptest.ResponseRecorder) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	rec := httptest.NewRecorder()
	return &sseStreamPolicyWriter{
		w: rec, ctx: ctx, cancel: cancel, state: &streamPolicyState{}, agg: streaming.NewFinalAggregate(),
		gate: streaming.NewPrefixGate(streaming.PrefixConfig{Runner: runner, MaxDelay: -1, MaxTokens: 1000, Endpoint: "chat"}),
	}, rec
}

func mpGapWriteWire(t *testing.T, pw *sseStreamPolicyWriter, wire string) {
	t.Helper()
	n, err := pw.Write([]byte(wire))
	require.NoError(t, err)
	require.Equal(t, len(wire), n)
}

// mpGapBody reads the downstream body under the writer lock. The prefix
// deadline timer emits held frames from its own goroutine and every emit
// takes that lock, so an unguarded read can observe a frame mid-write.
func mpGapBody(pw *sseStreamPolicyWriter, rec *httptest.ResponseRecorder) string {
	pw.mu.Lock()
	defer pw.mu.Unlock()
	return rec.Body.String()
}

func mpGapBufferedMutation(t *testing.T, text string) (*sseStreamPolicyWriter, *httptest.ResponseRecorder) {
	t.Helper()
	prefix := strings.Replace(streamPseudonymizeYAML("SECRET"), "prefix_tokens: 1", "prefix_tokens: 1000", 1)
	gw := streamPolicyGateway(t, PolicyModeEnforce, prefix, streamDenyFinalYAML("unused"))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	rec := httptest.NewRecorder()
	run := &streamRun{gw: gw, w: rec, l: gw.log, ctx: ctx, streamCtx: ctx, cancelStream: cancel,
		orgID: testOrg, finalInfo: seedStreamInfo(seedStreamURL, "openai")}
	pw := run.newStreamPolicyWriter()
	require.NotNil(t, pw)
	mpGapWriteWire(t, pw, seedStreamFrame(text+" SECRET ends"))
	require.Empty(t, mpGapBody(pw, rec))
	// Advance the bubble clock until the deadline timer has released the hold.
	body := ""
	for range 8 {
		<-time.After(time.Second)
		synctest.Wait()
		if body = mpGapBody(pw, rec); strings.Contains(body, "{{YPP_1}} ends") {
			break
		}
	}
	require.Equal(t, 1, strings.Count(body, "{{YPP_1}} ends"))
	// A deadline callback that lands after the release must not emit again.
	pw.prefixTimerFired()
	require.Equal(t, body, mpGapBody(pw, rec))
	mpGapWriteWire(t, pw, seedStreamFrame(" plus SEC"))
	require.NotContains(t, mpGapBody(pw, rec), "SEC")
	return pw, rec
}

func mpGapAssertTail(t *testing.T, pw *sseStreamPolicyWriter, wire, text string) {
	t.Helper()
	require.Contains(t, wire, `"content":"SEC"`)
	require.NotContains(t, wire, "SECRET")
	pw.mu.Lock()
	doc := string(pw.agg.Document())
	pw.mu.Unlock()
	require.JSONEq(t, `{"id":"seed-frame","object":"chat.completion","created":1700000000,"model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"`+text+` {{YPP_1}} ends plus SEC"}}]}`, doc)
}

func mpGapDeadlineMutation(t *testing.T, text string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		pw, rec := mpGapBufferedMutation(t, text)
		mpGapWriteWire(t, pw, "data: unfinished SECRET\n"+seedStreamDone)
		pw.finishStream()
		wire := mpGapBody(pw, rec)
		mpGapAssertTail(t, pw, wire, text)
		require.True(t, strings.HasSuffix(wire, seedStreamDone))
		require.Equal(t, 1, strings.Count(wire, "[DONE]"))
		require.NotContains(t, wire, "unfinished")
	})
}

func mpGapFinishTail(t *testing.T, text string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		pw, rec := mpGapBufferedMutation(t, text)
		mpGapWriteWire(t, pw, "data: unfinished SECRET")
		pw.finishStream()
		wire := mpGapBody(pw, rec)
		mpGapAssertTail(t, pw, wire, text)
		require.NotContains(t, wire, "unfinished")
		require.NotContains(t, wire, "[DONE]")
	})
}

func mpGapPrefixUnavailable(t *testing.T, text string) {
	t.Helper()
	// The runner lost its result; the caller's context is still live, so the writer owns termination.
	runner := streaming.RunnerFunc(func(_ context.Context, p *pipeline.Payload) *pipeline.Result {
		require.Equal(t, text, string(p.Body))
		return nil
	})
	pw, rec := mpGapWriter(t, runner)
	mpGapWriteWire(t, pw, seedStreamFrame(text))
	pw.finishStream()
	require.True(t, pw.policyAborted())
	require.ErrorIs(t, pw.ctx.Err(), context.Canceled)
	before := mpGapBody(pw, rec)
	seedStreamRequireError(t, before, "api_error", "stream blocked by policy")
	require.NotContains(t, before, text)
	mpGapWriteWire(t, pw, seedStreamFrame(text)+seedStreamDone)
	require.Equal(t, before, mpGapBody(pw, rec))
}

func mpGapPrefixCanceled(t *testing.T, text string) {
	t.Helper()
	pw, rec := mpGapWriter(t, streaming.EngineRunner(nil, nil))
	mpGapWriteWire(t, pw, seedStreamFrame(text))
	pw.cancel()
	pw.finishStream()
	require.True(t, pw.gate.Flushed())
	require.False(t, pw.policyAborted())
	require.Empty(t, mpGapBody(pw, rec))
	require.Empty(t, pw.agg.Document())
}

func mpGapFinalUnavailable(t *testing.T, text string) {
	t.Helper()
	prev := slog.Default()
	writer, flags := log.Writer(), log.Flags()
	logger, logs := ccLogger()
	slog.SetDefault(logger)
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(writer)
		log.SetFlags(flags)
	})
	rec := httptest.NewRecorder()
	pw := &sseStreamPolicyWriter{w: rec, agg: streaming.NewFinalAggregate(), finalRunner: streaming.EngineRunner(nil, nil)}
	wire := seedStreamFrame(text) + seedStreamDone
	mpGapWriteWire(t, pw, wire)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	pw.runFinalCheck(ctx)
	lines := logs.lines("stream_final check degraded to flag")
	require.Len(t, lines, 1)
	require.Equal(t, context.Canceled.Error(), lines[0].attrs["error"])
	require.Equal(t, wire, rec.Body.String())
}

func mpGapMalformedIdentity(t *testing.T, text string) {
	t.Helper()
	rec := httptest.NewRecorder()
	pw := &sseStreamPolicyWriter{w: rec}
	first := "data: " + streamChunkFrame(text, "hello") + "\n\n"
	torn := `data: {"id":"not-committed",` + "\n\n"
	mpGapWriteWire(t, pw, first+torn)
	require.Equal(t, text, pw.lastID)
	require.Equal(t, "m1", pw.lastModel)
	require.Equal(t, first+torn, rec.Body.String())
	for _, frame := range []string{torn, `data: {"choices":[]}`, `data: {"choices":[{"delta":{"content":4}}]}`} {
		require.Empty(t, frameDeltaContent([]byte(frame)))
	}
}

func mpGapDefaultPrefix(t *testing.T, text string) {
	t.Helper()
	plans := t07Plans([]pipeline.StepSpec{t07Step(map[string]any{"detector": text})})
	tokens, delay, err := streamPrefixParams(plans)
	require.NoError(t, err)
	require.Equal(t, streaming.DefaultPrefixTokens, tokens)
	require.Equal(t, streaming.DefaultPrefixDelay, delay)
}

func mpGapUnmappableEdit(t *testing.T, text string) {
	t.Helper()
	require.Empty(t, deriveReplacements(text, text))
	require.Empty(t, deriveReplacements(text+"!", text))
}

func mpGapNoDecisions(t *testing.T, text string) {
	t.Helper()
	var state streamPolicyState
	state.addDecisions([]policyDecision{{Name: text, Verdict: "flag"}})
	gw := streamPolicyGateway(t, PolicyModeEnforce)
	runner := streamPolicyRunner{rt: gw.policyRuntime, orgID: testOrg, state: &state,
		q: policyQuery{endpoint: "chat", hook: pipeline.HookStreamFinal}, final: true}
	res := runner.Run(t.Context(), &pipeline.Payload{Kind: pipeline.KindStreamFinal, Endpoint: "chat", Body: []byte(text)})
	require.Equal(t, pipeline.ActionAllow, res.Verdict)
	decisions := parseDecisions(t, state.payloadJSON())
	require.Len(t, decisions, 1)
	require.Equal(t, text, decisions[0].Name)
	require.Equal(t, "flag", decisions[0].Verdict)
}
