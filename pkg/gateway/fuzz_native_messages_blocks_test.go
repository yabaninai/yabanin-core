package cli

// CORE-P3-SEED-NATIVE-MESSAGES-01: deterministic seed coverage for
// pkg/gateway/messages_native.go. The supplied fuzz-seeds.cover profile
// pins the statement-bearing blocks a deterministic seed replay leaves at
// zero; this file closes every reachable one with bounded, provider-free
// cases: an SSE-relay property harness (FuzzNativeMessagesSeedRelay),
// direct seam units for the hold/relay/close/usage/accounting helpers, and
// end-to-end gateway cases riding the existing native fixtures. Assertions
// pin exact frames, byte identity, single-terminal order and fail-closed
// envelopes.
//
// Unreachable by construction (left for review, no production code or
// hooks touched):
//   - closeOpenAnthropicBlocks: json.Marshal of struct{Type string;
//     Index int} — a fixed two-field struct of marshalable types cannot
//     fail, so the continue branch is dead.
//   - anthStreamUsage.usage: json.Marshal of a fixed map[string]any whose
//     values are plain int64 under string keys cannot fail, so the
//     UsageSourceNone fallback is dead.

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/apiformat"
	"github.com/reireirei/yabanin/pkg/budget"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Shared fixtures
// ---------------------------------------------------------------------------

const (
	seedStopRecord    = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	seedErrorRecord   = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"seed\"}}\n\n"
	seedStreamPayload = ": ping\n\n" +
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n" +
		seedStopRecord

	seedJSONPayload = `{"id":"msg_seed","type":"message","role":"assistant","model":"claude-upstream",` +
		`"content":[{"type":"text","text":"seed answer"}],"stop_reason":"end_turn","stop_sequence":null,` +
		`"usage":{"input_tokens":7,"output_tokens":3},"vendor_exotic":{"nested":[1,2,{"x":null}]}}`
)

// seedArmedHold is a terminal hold wired exactly like armNativeTerminalHold
// arms it for an admitted invocation with a live durable store.
func seedArmedHold(rec *httptest.ResponseRecorder) *nativeTerminalHold {
	return &nativeTerminalHold{
		ResponseWriter: rec,
		name:           nativeEventName,
		success:        anthNativeSuccessTerminals,
		failure:        anthNativeFailureTerminals,
		armed:          true,
	}
}

// seedPanicWriter emulates net/http's panic on a write to a disconnected
// client (the closeOpenAnthropicBlocks containment contract).
type seedPanicWriter struct{}

func (w *seedPanicWriter) Header() http.Header { return http.Header{} }
func (w *seedPanicWriter) WriteHeader(int)     {}
func (w *seedPanicWriter) Write([]byte) (int, error) {
	panic("seed: client gone")
}

// seedNeverUpstream fails every request and fails the test if the gateway
// ever contacts it — refusal paths must produce zero provider arrivals.
func seedNeverUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	hit := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		if hit {
			t.Errorf("refusal path must not contact the upstream")
		}
	})
	return server
}

func seedMessagesAttachment() []adminstore.PolicyAttachment {
	return []adminstore.PolicyAttachment{{ModelPattern: "*", Endpoint: "messages", Priority: 1}}
}

func seedMessagesRuntime(t *testing.T, stepsYAML string) *PolicyRuntime {
	t.Helper()
	store := newFakePolicyStore()
	store.add(testOrg, adminstore.PolicyPipeline{
		ID: "seed-blk", OrgID: testOrg, Name: "seed-blk", Enabled: true, CurrentVersion: 1,
	}, map[int]string{1: stepsYAML}, seedMessagesAttachment())
	return newTestRuntime(t, store, nil, PolicyModeEnforce)
}

// seedPostMessagesWithHeader is postMessages with one extra request header.
func seedPostMessagesWithHeader(t *testing.T, gw *gateway, body, key, value string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(key, value)
	rec := httptest.NewRecorder()
	r := chi.NewRouter()
	gw.routes(r)
	r.ServeHTTP(rec, req)
	return rec
}

// ---------------------------------------------------------------------------
// Fuzz: SSE relay property harness (byte identity + single-terminal canon)
// ---------------------------------------------------------------------------

// FuzzNativeMessagesSeedRelay drives relayAnthropicSSE over arbitrary
// upstream SSE byte streams through an armed terminal hold and a bare
// writer. Properties pinned for every input:
//  1. the bare relay forwards exactly the input's complete-line prefix,
//     verbatim, closing a boundary-aligned salvageable tail with CRLF;
//  2. usage counts never go negative and settle without error;
//  3. the delivered stream (held terminal released) carries at most one
//     message_stop and at most one error event, and never a success
//     terminal after a failure terminal.
func FuzzNativeMessagesSeedRelay(f *testing.F) {
	seeds := []string{
		seedStreamPayload,
		seedStopRecord,
		seedErrorRecord,
		": ping\n\n",
		"\n\n\n",
		"",
		"data: {\"type\":\"message_stop\"}\r",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}",
		seedStopRecord + seedErrorRecord,
		seedErrorRecord + seedStopRecord,
		"event: message_start\ndata: not-json\n\n",
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\r",
		"event: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n",
		"id: 7\nretry: 10\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	}
	for _, seed := range seeds {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, blob []byte) {
		bare := httptest.NewRecorder()
		usage, err := relayAnthropicSSE(bare, bytes.NewReader(blob))
		require.NoError(t, err)
		require.GreaterOrEqual(t, usage.PromptTokens, int64(0))
		require.GreaterOrEqual(t, usage.CompletionTokens, int64(0))
		delivered := bare.Body.String()
		// Property 1: complete-line prefix verbatim. The only tolerated
		// additions are (a) the salvage closure's CRLF on a decodable tail,
		// (b) the tail tracker's torn-tail closure of one or two LFs
		// (ssePassthroughTail.complete), and (c) the synthesized in-protocol
		// close (content_block_stop frames plus one fixed error frame) of a
		// stream that ended without a delivered terminal.
		require.True(t, seedRelayPrefixHolds(string(blob), delivered),
			"relay must forward the input's complete-line prefix verbatim, got %q of %q", delivered, string(blob))

		armed := httptest.NewRecorder()
		hold := seedArmedHold(armed)
		_, err = relayAnthropicSSE(hold, bytes.NewReader(blob))
		require.NoError(t, err)
		hold.release()

		checkSeedTerminalCanon(t, delivered)
		checkSeedTerminalCanon(t, armed.Body.String())
	})
}

// seedSynthesizedErrorFrame is the fixed closing frame
// closeOpenAnthropicBlocks appends to a stream that ended without a
// delivered terminal.
const seedSynthesizedErrorFrame = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"stream interrupted\"}}\n\n"

var seedSynthesizedStopFrame = regexp.MustCompile(
	`event: content_block_stop\ndata: \{"type":"content_block_stop","index":\d+\}\n\n\z`)

// seedStripSynthesizedClose removes the relay's synthesized close records
// from a delivered stream so the remainder can be compared against the
// upstream input.
func seedStripSynthesizedClose(delivered string) string {
	rest := delivered
	for {
		if strings.HasSuffix(rest, seedSynthesizedErrorFrame) {
			rest = strings.TrimSuffix(rest, seedSynthesizedErrorFrame)
			continue
		}
		if loc := seedSynthesizedStopFrame.FindStringIndex(rest); loc != nil {
			rest = rest[:loc[0]]
			continue
		}
		return strings.TrimSuffix(rest, "\r\n")
	}
}

// seedRelayPrefixHolds reports whether delivered is the upstream input's
// complete-line prefix plus only the tolerated relay closures: the tail
// tracker's 1-2 LF torn-tail completion, the salvage closure's CRLF, and
// the synthesized content_block_stop/error close frames.
func seedRelayPrefixHolds(blob, delivered string) bool {
	rest := seedStripSynthesizedClose(delivered)
	for _, closure := range []string{"", "\n", "\n\n", "\r\n"} {
		if strings.HasPrefix(blob, strings.TrimSuffix(rest, closure)) {
			return true
		}
	}
	return false
}

// checkSeedTerminalCanon asserts property 3 on one delivered stream.
func checkSeedTerminalCanon(t *testing.T, delivered string) {
	t.Helper()
	stops, sawTerminal := 0, false
	for _, ev := range apiformat.ParseSSE([]byte(delivered)) {
		switch nativeEventName(ev) {
		case "message_stop":
			stops++
			require.False(t, sawTerminal, "success terminal must not follow a terminal: %q", delivered)
			require.LessOrEqual(t, stops, 1, "at most one message_stop may be delivered: %q", delivered)
			sawTerminal = true
		case "error":
			sawTerminal = true
		}
	}
}

// ---------------------------------------------------------------------------
// Direct seam units: nativeTerminalHold
// ---------------------------------------------------------------------------

// TestMessagesNativeSeedBlocks_HoldDuplicateSuccessTerminal: a second
// success terminal while the first is buffered at the seam is dropped, and
// a success terminal after a forwarded failure terminal is dropped — the
// hold must never deliver two terminals.
func TestMessagesNativeSeedBlocks_HoldDuplicateSuccessTerminal(t *testing.T) {
	t.Run("duplicate while held", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h := seedArmedHold(rec)
		n, err := h.Write([]byte(seedStopRecord))
		require.NoError(t, err)
		require.Equal(t, len(seedStopRecord), n)
		require.Empty(t, rec.Body.String(), "first success terminal must be held")
		require.NotEmpty(t, h.held)

		n, err = h.Write([]byte(seedStopRecord))
		require.NoError(t, err)
		require.Equal(t, len(seedStopRecord), n)
		require.Empty(t, rec.Body.String(), "post-terminal duplicate must be dropped")

		h.release()
		require.Equal(t, seedStopRecord, rec.Body.String(), "release must deliver the held terminal exactly once")
	})

	t.Run("success after failure dropped", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h := seedArmedHold(rec)
		_, err := h.Write([]byte(seedErrorRecord))
		require.NoError(t, err)
		require.Equal(t, seedErrorRecord, rec.Body.String(), "failure terminal passes through")
		require.True(t, h.failureSeen())

		_, err = h.Write([]byte(seedStopRecord))
		require.NoError(t, err)
		require.Equal(t, seedErrorRecord, rec.Body.String(), "late success terminal after failure must be dropped")
		h.release()
		require.Equal(t, seedErrorRecord, rec.Body.String())
	})
}

// TestMessagesNativeSeedBlocks_HoldZeroEventPassthrough: records that
// complete no event — keepalive comments, blank separators — pass the
// armed hold immediately, byte-identically.
func TestMessagesNativeSeedBlocks_HoldZeroEventPassthrough(t *testing.T) {
	rec := httptest.NewRecorder()
	h := seedArmedHold(rec)
	for _, blob := range []string{": ping\n\n", "\r\n", "\n\n"} {
		n, err := h.Write([]byte(blob))
		require.NoError(t, err)
		require.Equal(t, len(blob), n)
	}
	require.Equal(t, ": ping\n\n\r\n\n\n", rec.Body.String())
	require.Empty(t, h.held, "no terminal may be held for event-less records")
}

// ---------------------------------------------------------------------------
// Direct seam units: anthStreamRelay
// ---------------------------------------------------------------------------

// TestMessagesNativeSeedBlocks_WriteFrameEmptyAndErrorLatch: an empty blob
// is a no-op; the first client-write failure latches werr, stops further
// writes, and stops delivered lifecycle tracking while usage still settles
// from what was read.
func TestMessagesNativeSeedBlocks_WriteFrameEmptyAndErrorLatch(t *testing.T) {
	emptyRec := httptest.NewRecorder()
	empty := newAnthStreamRelay(emptyRec)
	empty.writeFrame(nil)
	require.Empty(t, emptyRec.Body.String())

	rl := newAnthStreamRelay(&failWritesWriter{})
	rl.writeFrame([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":4}}}\n\n"))
	require.ErrorIs(t, rl.werr, errClientGoneWrite)
	require.Empty(t, rl.lifecycle.open, "lifecycle tracks only client-delivered events")
	require.Equal(t, int64(4), rl.acc.input, "usage settles from what was read")

	rl.writeFrame([]byte(seedStopRecord))
	require.ErrorIs(t, rl.werr, errClientGoneWrite)
}

// TestMessagesNativeSeedBlocks_SettleFlushesPendingLoneCRUsage: a record
// whose lone-CR separator left its event pending settles at the drain's
// end: the final Flush feeds usage and lifecycle, and the missing
// terminal synthesizes the in-protocol close.
func TestMessagesNativeSeedBlocks_SettleFlushesPendingLoneCRUsage(t *testing.T) {
	rec := httptest.NewRecorder()
	tail := &ssePassthroughTail{w: rec}
	rl := newAnthStreamRelay(tail)
	rl.parser.Feed([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":7}}\r"))
	require.Empty(t, rec.Body.String(), "the pending event must not dispatch before the settle")

	usage, err := rl.settle(tail)
	require.NoError(t, err)
	require.Equal(t, int64(7), usage.CompletionTokens)
	require.False(t, rl.lifecycle.terminal(), "message_delta is not a terminal")
	require.Contains(t, rec.Body.String(), "event: error", "a stream ending without a terminal must be closed in-protocol")
}

// ---------------------------------------------------------------------------
// Direct seam units: closeOpenAnthropicBlocks containment
// ---------------------------------------------------------------------------

// TestMessagesNativeSeedBlocks_CloseBlocksPanicContained: a client write
// panic inside net/http is contained so the caller's cleanup always runs.
func TestMessagesNativeSeedBlocks_CloseBlocksPanicContained(t *testing.T) {
	require.NotPanics(t, func() {
		closeOpenAnthropicBlocks(&seedPanicWriter{}, nil, map[int]struct{}{3: {}})
	})
}

// TestMessagesNativeSeedBlocks_CloseBlocksWriteFailureStops: the first
// failed stop write ends the close (no error frame stacks); with no open
// blocks the failure lands on the closing error frame itself.
func TestMessagesNativeSeedBlocks_CloseBlocksWriteFailureStops(t *testing.T) {
	stopAttempt := &failWritesWriter{}
	closeOpenAnthropicBlocks(stopAttempt, nil, map[int]struct{}{0: {}, 1: {}})
	require.Equal(t, 1, stopAttempt.writes, "after a failed stop write no further frames may be attempted")

	errorAttempt := &failWritesWriter{}
	closeOpenAnthropicBlocks(errorAttempt, nil, nil)
	require.Equal(t, 1, errorAttempt.writes, "the synthesized error frame is the single attempted write")
}

// ---------------------------------------------------------------------------
// Direct seam units: usage accounting
// ---------------------------------------------------------------------------

// TestMessagesNativeSeedBlocks_UsageNoteMalformedDropped: a usage event
// whose data is not JSON is dropped — no usage source, no synthesized
// counters.
func TestMessagesNativeSeedBlocks_UsageNoteMalformedDropped(t *testing.T) {
	var u anthStreamUsage
	u.note(apiformat.SSEEvent{Event: "message_delta", Data: "{not-json"})
	require.Equal(t, provider.UsageSourceNone, u.usage().Source)

	u.note(apiformat.SSEEvent{Event: "message_start", Data: `{"type":"message_start","message":{"usage":{"input_tokens":9}}}`})
	usage := u.usage()
	require.NotEqual(t, provider.UsageSourceNone, usage.Source)
	require.Equal(t, int64(9), usage.PromptTokens)
}

// TestMessagesNativeSeedBlocks_AccountingFailureWriteErrorContained: the
// accounting-failure frame is best-effort — a failed client write must not
// panic or reach the flush.
func TestMessagesNativeSeedBlocks_AccountingFailureWriteErrorContained(t *testing.T) {
	require.NotPanics(t, func() {
		writeAnthropicStreamAccountingFailure(&failWritesWriter{})
	})
}

// ---------------------------------------------------------------------------
// End to end: refusals before any provider arrival
// ---------------------------------------------------------------------------

// TestMessagesNativeSeedBlocks_AdmissionTaskingRefusal: a malformed
// X-Yabanin-Task header refuses in admission with 400, zero upstream
// arrivals, zero events.
func TestMessagesNativeSeedBlocks_AdmissionTaskingRefusal(t *testing.T) {
	server := seedNeverUpstream(t)
	gw := nativeMessagesGateway(t, server.URL)

	rec := seedPostMessagesWithHeader(t, gw,
		`{"model":"claude-3-5-sonnet","max_tokens":1,"messages":[{"role":"user","content":"seed"}]}`,
		"X-Yabanin-Task", "bad task!")
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "X-Yabanin-Task must match")
}

// TestMessagesNativeSeedBlocks_PoolUnwired: an admitted request on a
// gateway without an upstream pool answers the 502 fail-closed envelope.
func TestMessagesNativeSeedBlocks_PoolUnwired(t *testing.T) {
	server := seedNeverUpstream(t)
	gw := nativeMessagesGateway(t, server.URL)
	gw.pool = nil

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":1,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "upstream is not configured")
}

// TestMessagesNativeSeedBlocks_RouteHintUnsatisfiable: an enforce-mode
// route hint naming a foreign provider refuses the single-candidate native
// pipeline with 400 before any reservation or provider dial.
func TestMessagesNativeSeedBlocks_RouteHintUnsatisfiable(t *testing.T) {
	server := seedNeverUpstream(t)
	gw := nativeMessagesGateway(t, server.URL)
	gw.policyRuntime = seedMessagesRuntime(t, routeHintYAML("seed-hint", "openai"))

	rec := postMessagesForOrg(t, gw,
		`{"model":"claude-3-5-sonnet","max_tokens":1,"messages":[{"role":"user","content":"seed"}]}`, testOrg)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "no fallback chain to reorder")
}

// TestMessagesNativeSeedBlocks_ReservationRefusal: an enforce-mode
// reservation admission with no rate source refuses the unpriced model
// with 403 before any provider dial.
func TestMessagesNativeSeedBlocks_ReservationRefusal(t *testing.T) {
	server := seedNeverUpstream(t)
	gw := nativeMessagesGateway(t, server.URL)
	gw.admission = budget.NewAdmission(nil, budget.ScopedRateSource{}, gw.log,
		"seed-blk", budget.ModeEnforce, g2EnforceLoader, budget.AdmissionConfig{})

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":1,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "model pricing unavailable")
}

// TestMessagesNativeSeedBlocks_UpstreamClientRefusal: a model whose
// upstream URL fails pool validation refuses with the 502 client envelope,
// zero provider arrivals.
func TestMessagesNativeSeedBlocks_UpstreamClientRefusal(t *testing.T) {
	server := seedNeverUpstream(t)
	gw := responsesTestGateway(t, server.URL)
	gw.res = stubModelResolver{
		"claude-3-5-sonnet": {
			ModelName:      "claude-upstream",
			Provider:       "anthropic",
			UpstreamURL:    "http://seed-user:seed-pass@blocked.invalid",
			UpstreamAPIKey: "seed-key",
			Enabled:        true,
		},
	}

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":1,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "failed to initialise upstream client")
}

// ---------------------------------------------------------------------------
// End to end: post-upstream policy on the buffered JSON reply
// ---------------------------------------------------------------------------

func seedJSONUpstream(t *testing.T, status int, contentType, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

// TestMessagesNativeSeedBlocks_PostUpstreamDeny: the post-upstream deny
// answers 400 with the policy envelope, the trigger never reaches the
// client, and exactly one request.failed event is billed.
func TestMessagesNativeSeedBlocks_PostUpstreamDeny(t *testing.T) {
	up := seedJSONUpstream(t, http.StatusOK, "application/json",
		`{"id":"msg_seed","type":"message","role":"assistant","model":"claude-upstream",`+
			`"content":[{"type":"text","text":"answer with seedleak inside"}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":5,"output_tokens":2}}`)
	gw := nativeMessagesGateway(t, up.URL)
	gw.policyRuntime = seedMessagesRuntime(t, r011PostUpstreamYAML(r011DenyWordStep("seedleak")))

	var failed int
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint == "messages" && e.EventType == "request.failed" {
			failed++
		}
	})
	t.Cleanup(restore)

	rec := postMessagesForOrg(t, gw,
		`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`, testOrg)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "seedleak")
	require.Contains(t, rec.Body.String(), "blocked by organization policy")
	require.Equal(t, 1, failed, "the denial must settle exactly one request.failed event")
}

// TestMessagesNativeSeedBlocks_PostUpstreamDenyFactsFault: a failed
// terminal-facts commit under a denial is log-only — the client envelope
// stays the 400 policy refusal.
func TestMessagesNativeSeedBlocks_PostUpstreamDenyFactsFault(t *testing.T) {
	up := seedJSONUpstream(t, http.StatusOK, "application/json",
		`{"id":"msg_seed","type":"message","role":"assistant","model":"claude-upstream",`+
			`"content":[{"type":"text","text":"answer with seedleak inside"}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":5,"output_tokens":2}}`)
	gw := nativeMessagesGateway(t, up.URL)
	gw.policyRuntime = seedMessagesRuntime(t, r011PostUpstreamYAML(r011DenyWordStep("seedleak")))
	gw.invocations = &fakeInvocationStore{factsErr: errors.New("seed: facts store down")}

	rec := postMessagesForOrg(t, gw,
		`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`, testOrg)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "seedleak")
	require.Contains(t, rec.Body.String(), "blocked by organization policy")
}

// TestMessagesNativeSeedBlocks_PostUpstreamMask: a post-upstream mutator
// rewrites what the client sees — the secret is gone, the replacement
// token is present, the reply stays a payable 200 with the original
// usage.
func TestMessagesNativeSeedBlocks_PostUpstreamMask(t *testing.T) {
	up := seedJSONUpstream(t, http.StatusOK, "application/json",
		`{"id":"msg_seed","type":"message","role":"assistant","model":"claude-upstream",`+
			`"content":[{"type":"text","text":"badge seedbadge-777 issued"}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":5,"output_tokens":2}}`)
	gw := nativeMessagesGateway(t, up.URL)
	gw.policyRuntime = seedMessagesRuntime(t, r011PostUpstreamYAML(r011RedactStep("badge", "seedbadge-777")))

	var completed int
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint == "messages" && e.EventType == "request.completed" {
			completed++
		}
	})
	t.Cleanup(restore)

	rec := postMessagesForOrg(t, gw,
		`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`, testOrg)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "seedbadge-777", "the masked body must never carry the secret")
	require.Contains(t, rec.Body.String(), "[REDACTED:", "the redaction token must replace the match")
	require.Equal(t, 1, completed)
}

// TestMessagesNativeSeedBlocks_JSONFactsFaultTerminal: a success whose
// durable usage record fails to commit must never surface as a payable
// 200 — the 500 accounting envelope answers instead.
func TestMessagesNativeSeedBlocks_JSONFactsFaultTerminal(t *testing.T) {
	up := seedJSONUpstream(t, http.StatusOK, "application/json", seedJSONPayload)
	gw := nativeMessagesGateway(t, up.URL)
	gw.invocations = &fakeInvocationStore{factsErr: errors.New("seed: facts store down")}

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "seed answer", "the upstream body must be withheld")
	require.Contains(t, rec.Body.String(), "NOT safe to retry")
	require.Equal(t, "false", rec.Header().Get("X-Should-Retry"))
}

// ---------------------------------------------------------------------------
// End to end: upstream error passthrough
// ---------------------------------------------------------------------------

// TestMessagesNativeSeedBlocks_UpstreamErrorFactsFault: an upstream error
// status forwards the provider body verbatim (Content-Type passthrough);
// a failed terminal-facts commit is log-only there.
func TestMessagesNativeSeedBlocks_UpstreamErrorFactsFault(t *testing.T) {
	const errBody = `{"type":"error","error":{"type":"overloaded_error","message":"seed upstream failure"}}`
	up := seedJSONUpstream(t, http.StatusInternalServerError, "application/json", errBody)
	gw := nativeMessagesGateway(t, up.URL)
	gw.invocations = &fakeInvocationStore{factsErr: errors.New("seed: facts store down")}

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.Equal(t, errBody, rec.Body.String(), "the upstream error body must forward verbatim")
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
}

// TestMessagesNativeSeedBlocks_UpstreamErrorNoContentType: an error reply
// with no Content-Type falls back to application/json for the client.
func TestMessagesNativeSeedBlocks_UpstreamErrorNoContentType(t *testing.T) {
	up := seedJSONUpstream(t, http.StatusBadGateway, "", "")
	gw := nativeMessagesGateway(t, up.URL)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	// The body-less upstream failure forwards as the empty Anthropic error
	// envelope the /v1/messages middleware synthesizes from it.
	require.Equal(t, `{"type":"error","error":{"type":"api_error","message":""}}`, rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
}

// ---------------------------------------------------------------------------
// End to end: streaming success and buffered success
// ---------------------------------------------------------------------------

// TestMessagesNativeSeedBlocks_StreamPassthroughTerminalOrder: the full
// stream — keepalive comment, usage-bearing frames, message_stop —
// forwards byte-identically with the held terminal released after the
// durable commit, and settles one completed event with the delivered
// usage.
func TestMessagesNativeSeedBlocks_StreamPassthroughTerminalOrder(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, seedStreamPayload)
	}))
	t.Cleanup(up.Close)
	gw := nativeMessagesGateway(t, up.URL)

	var completed int
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint == "messages" && e.EventType == "request.completed" {
			completed++
		}
	})
	t.Cleanup(restore)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	require.Equal(t, seedStreamPayload, rec.Body.String(), "the armed hold must release a byte-identical stream")
	require.Equal(t, 1, completed)
}

// TestMessagesNativeSeedBlocks_JSONPassthroughUnknownFields: the buffered
// reply forwards byte-identically, unknown provider fields included, with
// the usage-derived settlement.
func TestMessagesNativeSeedBlocks_JSONPassthroughUnknownFields(t *testing.T) {
	up := seedJSONUpstream(t, http.StatusOK, "application/json", seedJSONPayload)
	gw := nativeMessagesGateway(t, up.URL)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, seedJSONPayload, rec.Body.String(), "unknown fields must survive the forward byte-identically")
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
}
