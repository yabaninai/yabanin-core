package cli

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/stretchr/testify/require"
)

func fuzzMxGapEvents(f *fuzzSeedRegistrar) {
	mxGapDispatch(f, mxGapAbsentEvent, mxGapMetadataEvent, mxGapMediaEvent, mxGapBacklogEvent,
		mxGapStrictRetention, mxGapFinishHookOrder, mxGapFinishFactsFailure)
}

func mxGapAbsentEvent(t *testing.T, _ string) {
	t.Helper()
	capture := captureAll(t)
	publishEventWithContext(t.Context(), nil, testLogger(), nil)
	require.Empty(t, capture.all())
}

func mxGapMetadataEvent(t *testing.T, text string) {
	t.Helper()
	t.Setenv("YABANIN_LOG_CONTENT_PROFILE", "legacy")
	const failure = `upstream error 500: {"private":true}`
	body := `{"note":"` + text + `"}`
	original := &eventpub.Event{
		EventType: "request.failed", ContentProfile: "metadata-only", Payload: body,
		UpstreamPayload: body, UpstreamResponse: body, ProcessedResponse: body, Error: failure,
	}
	capture := captureAll(t)
	publishEventWithContext(t.Context(), nil, testLogger(), original)
	got := capture.last(t)
	require.NotSame(t, original, got)
	require.Equal(t, &eventpub.Event{
		EventType: "request.failed", ContentProfile: "metadata-only",
		PromptHash: eventpub.PromptDigest(body), Error: eventpub.ContentProfileRedactedError,
	}, got)
	require.Equal(t, body, original.Payload)
	require.Equal(t, failure, original.Error)
}

func mxGapMediaEvent(t *testing.T, text string) {
	t.Helper()
	const prefix = `{"img":"data:image/png;base64,`
	media := strings.Repeat("QUJD", 64)
	body := prefix + media + `","note":"` + text + `"}`
	original := &eventpub.Event{Payload: body, UpstreamResponse: body}
	got := mediaHygienicEvent(original)
	require.NotNil(t, got)
	require.NotSame(t, original, got)
	require.NotContains(t, got.Payload, "QUJDQUJDQUJD")
	require.NotContains(t, got.UpstreamResponse, "QUJDQUJDQUJD")
	require.Contains(t, got.Payload, `"note":"`+text+`"`)
	require.Equal(t, body, original.Payload)
	require.Equal(t, body, original.UpstreamResponse)
}

func mxGapBacklogEvent(t *testing.T, _ string) {
	t.Helper()
	requirePublishQuiescence(t)
	mxGapTraceScope(t)
	for range cap(eventPublishSem) {
		eventPublishSem <- struct{}{}
	}
	t.Cleanup(func() {
		for range cap(eventPublishSem) {
			<-eventPublishSem
		}
	})
	id := traceStampTestID(t, "backlog")
	before := silentFailureValue(t, "event_publish", "backlog_full")
	var logs bytes.Buffer
	pub := mxGapPublisher(t)
	publishEventWithContext(t.Context(), pub, slog.New(slog.NewTextHandler(&logs, nil)), &eventpub.Event{
		EventType: "request.completed", RequestID: id,
	})
	envelope, ok := traceStampPeekEnvelope(id)
	require.True(t, ok)
	require.Equal(t, "partial", envelope.Completeness)
	require.Equal(t, []string{"drop:event_publish:backlog_full"}, envelope.Reasons)
	require.InDelta(t, before+1, silentFailureValue(t, "event_publish", "backlog_full"), 1e-9)
	require.Contains(t, logs.String(), `level=WARN msg="event publish skipped, backlog full"`)
}

func mxGapTraceScope(t *testing.T) {
	t.Helper()
	traceStampMu.Lock()
	registry, positions := traceStampRegistry, traceStampRingPos
	ring, next := traceStampRing, traceStampRingNext
	traceStampRegistry = make(map[string]*traceCompletenessState)
	traceStampRingPos = make(map[string]int)
	traceStampRingNext = 0
	traceStampMu.Unlock()
	t.Cleanup(func() {
		traceStampMu.Lock()
		defer traceStampMu.Unlock()
		traceStampRegistry, traceStampRingPos = registry, positions
		traceStampRing, traceStampRingNext = ring, next
	})
}

func mxGapPublisher(t *testing.T) *eventpub.RedisPublisher {
	t.Helper()
	client := redis.NewClient(&redis.Options{Dialer: seedMcpBackendRejectDial, MaxRetries: -1})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	return eventpub.NewRedisPublisher(client, "mx-test-events")
}

func mxGapStrictRetention(t *testing.T, _ string) {
	t.Helper()
	t.Setenv("YABANIN_LOG_CONTENT_PROFILE", "metadata-only")
	store := &obs02BooleanStore{found: true, effective: true}
	policy := newObs02PolicyDouble(false)
	gw := &gateway{publisher: mxGapPublisher(t)}
	gw.publisher.SetOriginalRetentionStore(store)
	gw.publisher.SetRetentionPolicy(policy)
	require.False(t, gw.originalRetentionEnabled(t.Context(), "org-mx"))
	require.Zero(t, store.lookupCalls())
	require.Zero(t, policy.resolutionCount())
}

func mxGapFinishHookOrder(t *testing.T, text string) {
	t.Helper()
	t.Setenv("YABANIN_LOG_CONTENT_PROFILE", "legacy")
	gw := &gateway{log: fuzzDiscardLogger()}
	var order []string
	var hooked *eventpub.Event
	t.Cleanup(observeEvent(func(*eventpub.Event) { order = append(order, "publish") }))
	gw.eventNote = func(*eventpub.Event) { order = append(order, "note") }
	fin, err := gw.finishRequest(t.Context(), requestFinish{
		base:        eventBase{EventType: "request.completed", RequestID: traceStampTestID(t, "hook"), ModelUsed: "reported-model"},
		attestModel: "winning-model", noSettle: true, eventNote: true,
	}, func(e *eventpub.Event) {
		order = append(order, "before-attest")
		hooked = e
		e.Error = text
	})
	require.NoError(t, err)
	require.Same(t, hooked, fin)
	require.Equal(t, "reported-model", fin.ModelUsed)
	require.Equal(t, text, fin.Error)
	require.Equal(t, []string{"before-attest", "note", "publish"}, order)
}

func mxGapFinishFactsFailure(t *testing.T, text string) {
	t.Helper()
	id := traceStampTestID(t, "facts")
	store := &fakeInvocationStore{factsErr: errors.New(text)}
	gw := &gateway{log: g2DiscardLogger(), invocations: store}
	h := newInvocationIdentity("org-mx", id, "session-mx", "1", "2", "model-mx")
	require.NoError(t, h.beginPaidDispatch(t.Context(), store, invocationKindForChat(false)))
	logs := &g2LogHandler{}
	capture := captureAll(t)
	gw.finishRequestLogged(withInvocationIdentity(t.Context(), h), slog.New(logs), requestFinish{
		base:     eventBase{EventType: "request.completed", RequestID: id, OrgID: "org-mx", SessionID: "session-mx", ModelUsed: "model-mx"},
		noSettle: true,
	})
	require.True(t, logs.find(slog.LevelError, "terminal facts commit failed; event withheld from consumer"))
	require.Empty(t, capture.all())
}
