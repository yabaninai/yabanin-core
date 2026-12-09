package cli

// CP-C02-03 acceptance controls: actual protocol faults on the native
// Claude Code Messages path (/v1/messages, provider anthropic), each driven
// by a local test upstream. Mockup distinction: the provider upstream is an
// httptest fixture and the tool executor is a hermetic fixed-output map —
// the real Claude Code binary is NOT exercised (acceptance leaf CP-C02-04);
// every byte the client speaks and parses here is the real Anthropic SSE
// contract.
//
// Fault classes and their expected effects (oracles written from the fault,
// independent of the implementation):
//
//  1. Denied tool: the denied tool_use never reaches the client, the
//     stranded tool_use finish rewrites to end_turn so the client loop
//     terminates, zero tool actions execute, zero tool_result blocks ever
//     reach the upstream, exactly one upstream request, one
//     request.completed row billing the original usage.
//  2. Upstream 429: exactly ONE upstream dispatch per client request (the
//     gateway never retries internally); status, body and retry headers
//     (Retry-After, x-should-retry, anthropic-ratelimit-unified-*) relay
//     byte-identically with no SSE fabrication; one request.failed row with
//     zero usage. The client — the retry owner — resends: one more upstream
//     dispatch, the success round bills once.
//  3. Malformed SSE: undecodable data payloads relay byte-identically, the
//     decodable frames still finish the stream exactly once, billing counts
//     only decodable usage.
//  4. Truncated SSE after a complete tool_use: the delivered tool block
//     stays verbatim, the synthesized error tail closes the stream with no
//     second content_block_stop for the closed block and no fabricated
//     message_stop; the interrupted round bills its partial usage once;
//     exactly one upstream dispatch per client request; the client-owned
//     retry regenerates the call and the tool action executes exactly once.
//  5. Unknown event names / members: forward-compat passthrough
//     byte-identical; known members still drive lifecycle and billing.
//  6. Timeout after acceptance: the idle watchdog cancels the stalled
//     upstream; the client keeps the relayed prefix verbatim, gets a
//     synthesized content_block_stop for the OPEN tool block plus the
//     terminal error, never a message_stop; partial usage bills once; one
//     upstream dispatch. With the tool gate active the held allowed run is
//     discarded on cancel; no unchecked tool arguments reach the client.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// The canon close-out frames the relay appends after an interrupted stream
// (same shape the cut/idle controls already pin).
const (
	pfSynthStop0 = "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"
	pfSynthErr   = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"stream interrupted\"}}\n\n"
)

// Upstream fixtures. Each round's usage is chosen so the ledger oracle is
// hand-computable: message_start input_tokens + message_delta
// output_tokens.
const (
	// Fault 1: one round whose only tool call is denied.
	pfDeniedRound = "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"I cannot run that.\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"bash\",\"input\":{}}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"cmd\\\": \\\"echo hello\\\"}\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":5}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"

	// Fault 2: the 429 error body, then the success round after the
	// client-owned retry.
	pf429Body = `{"type":"error","error":{"type":"rate_limit_error","message":"Provider rate limited; retry after the indicated window"}}`

	pfRetryOkRound = "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":6,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Recovered after the client retry.\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"

	// Fault 3: two undecodable data payloads interleaved in an otherwise
	// healthy stream.
	pfMalformedRound = "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":6,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: ping\n" +
		"data: {broken\n\n" +
		"event: vendor_keepalive\n" +
		"data: {\"type\":\"message_delta\",\"delta\":\n\n" +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"

	// Fault 4: round 1 is truncated AFTER a complete (closed) tool_use
	// block; the retry regenerates the call; round 3 ends the task.
	pfCutToolRound = "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":4,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"bash\",\"input\":{}}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"cmd\\\": \\\"echo hello\\\"}\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"

	pfRetryToolRound = pfCutToolRound +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":9}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"

	pfDoneRound = "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Task done: hello\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"

	// Fault 5: a brand-new event name plus unknown members on known frames.
	pfUnknownRound = "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_u\",\"usage\":{\"input_tokens\":6,\"output_tokens\":0},\"model_family\":\"claude-future-9\"}}\n\n" +
		"event: message_checkpoint\n" +
		"data: {\"type\":\"message_checkpoint\",\"checkpoint\":42,\"future_field\":{\"a\":1}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3,\"future_usage_field\":9}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"

	// Fault 6: accepted streams that stall with a tool block open.
	pfOpenToolPrefix = "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":4,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"bash\",\"input\":{}}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"cmd\\\": \\\"echo\"}}\n\n"

	pfHeldCalcPrefix = "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":4,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_2\",\"name\":\"calculator\",\"input\":{}}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"expr\\\": \\\"2+2\\\"}\"}}\n\n"
)

// pfLedgerRow is one expected messages-endpoint analytics row.
type pfLedgerRow struct {
	typ string
	in  int64
	out int64
}

// pfLedger observes the messages analytics stream into a mutex-guarded
// slice; await blocks until n rows landed (the publisher may settle after
// the response returns).
func pfLedger(t *testing.T) (snapshot func() []*eventpub.Event, await func(n int)) {
	t.Helper()
	var mu sync.Mutex
	var list []*eventpub.Event
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint != "messages" {
			return
		}
		mu.Lock()
		list = append(list, e)
		mu.Unlock()
	})
	t.Cleanup(restore)
	snapshot = func() []*eventpub.Event {
		mu.Lock()
		defer mu.Unlock()
		return append([]*eventpub.Event(nil), list...)
	}
	await = func(n int) {
		deadline := time.Now().Add(5 * time.Second)
		for len(snapshot()) < n {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %d ledger rows, got %d", n, len(snapshot()))
			}
			time.Sleep(time.Millisecond)
		}
	}
	return snapshot, await
}

// pfAssertLedgerRows asserts the exact ledger: one row per round with the
// pinned terminal type and usage, nothing else.
func pfAssertLedgerRows(t *testing.T, evs []*eventpub.Event, want []pfLedgerRow) {
	t.Helper()
	if len(evs) != len(want) {
		t.Fatalf("ledger: %d rows, want %d (%+v)", len(evs), len(want), evs)
	}
	for i := 0; i < len(evs) && i < len(want); i++ {
		ev, w := evs[i], want[i]
		if ev.EventType != w.typ || ev.TokensIn != w.in || ev.TokensOut != w.out {
			t.Fatalf("ledger row %d: %s in=%d out=%d, want %s in=%d out=%d", i+1, ev.EventType, ev.TokensIn, ev.TokensOut, w.typ, w.in, w.out)
		}
	}
}

// pfClientLoop runs the Claude-Code-shaped client loop (the client half of
// the mockup distinction) against gw: stream a round, parse it, and either
// end on end_turn, or execute the tool_use blocks once and append the
// assistant turn plus tool_result. A round whose stream carries the
// synthesized error tail is a FAILED round: the client — the retry owner —
// discards its content, executes nothing, and resends the same
// conversation. Returns the per-round client bodies, executed tool
// actions, rounds streamed, and the final text.
func pfClientLoop(t *testing.T, gw *gateway, prompt string) (roundBodies []string, execs, rounds int, finalText string) {
	t.Helper()
	messages := []map[string]any{{"role": "user", "content": prompt}}
	for rounds < 8 {
		reqBody, err := json.Marshal(map[string]any{
			"model": "claude-3-5-sonnet", "max_tokens": 64, "messages": messages, "stream": true,
		})
		if err != nil {
			t.Fatal(err)
		}
		rec := postMessages(t, gw, string(reqBody))
		if rec.Code != http.StatusOK {
			t.Fatalf("round %d status %d body %s", rounds+1, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		rounds++
		roundBodies = append(roundBodies, body)
		if strings.Contains(body, pfSynthErr) { // failed round: client owns the retry
			continue
		}
		blocks, stop := ccParseRound(t, body)
		if stop == "end_turn" {
			for _, b := range blocks {
				finalText += b.Text
			}
			return roundBodies, execs, rounds, finalText
		}
		if stop != "tool_use" {
			t.Fatalf("round %d stop_reason %q, want tool_use or end_turn", rounds, stop)
		}
		messages = pfExecuteToolTurn(messages, blocks, &execs)
	}
	t.Fatal("loop did not terminate within 8 rounds")
	return nil, 0, 0, ""
}

// pfExecuteToolTurn appends the assistant turn for the round's tool_use
// blocks, executes each tool exactly once through the hermetic executor,
// and appends the tool_result turns.
func pfExecuteToolTurn(messages []map[string]any, blocks []*ccBlock, execs *int) []map[string]any {
	var assistant []map[string]any
	for _, b := range blocks {
		if b.Type != "tool_use" {
			continue
		}
		assistant = append(assistant, map[string]any{
			"type": "tool_use", "id": b.ToolID, "name": b.Tool, "input": b.Input,
		})
	}
	messages = append(messages, map[string]any{"role": "assistant", "content": assistant})
	for _, b := range blocks {
		if b.Type != "tool_use" {
			continue
		}
		*execs++ // hermetic executor: one fixed output per call
		messages = append(messages, map[string]any{"role": "user", "content": []map[string]any{{
			"type": "tool_result", "tool_use_id": b.ToolID, "content": "hello",
		}}})
	}
	return messages
}

// pfAssert429Contract pins the client-visible 429 contract: status, body
// byte identity, no SSE fabrication, and the retry headers.
func pfAssert429Contract(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != pf429Body {
		t.Fatalf("the 429 body must relay byte-identically: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "event:") {
		t.Fatalf("the 429 relay must not fabricate SSE:\n%s", rec.Body.String())
	}
	if rec.Header().Get("Retry-After") != "3" ||
		rec.Header().Get("X-Should-Retry") != "true" ||
		rec.Header().Get("Anthropic-Ratelimit-Unified-Reset") != "10" {
		t.Fatalf("the retry contract headers must reach the client: %#v", rec.Header())
	}
}

// pfAssertCutTail pins the interrupted round's client stream: the
// delivered (already-closed) tool block verbatim plus the synthesized
// error tail — no second content_block_stop, no fabricated message_stop.
func pfAssertCutTail(t *testing.T, body string) {
	t.Helper()
	if body != pfCutToolRound+pfSynthErr {
		t.Fatalf("the interrupted round must be the delivered tool block plus the synthesized error tail, nothing else:\n%q", body)
	}
	if strings.Count(body, `"type":"content_block_stop"`) != 1 {
		t.Fatalf("the already-closed tool block must not get a second content_block_stop:\n%s", body)
	}
	if strings.Contains(body, "message_stop") {
		t.Fatalf("a truncated stream must not fabricate message_stop:\n%s", body)
	}
}

// TestMessagesNative_FaultDeniedToolEndsLoopWithoutToolAction — fault 1.
func TestMessagesNative_FaultDeniedToolEndsLoopWithoutToolAction(t *testing.T) {
	up := &ccUpstream{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		up.mu.Lock()
		up.bodies = append(up.bodies, string(raw))
		up.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, pfDeniedRound)
	}))
	defer upstream.Close()

	gw := nativeMessagesGateway(t, upstream.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)
	snapshot, await := pfLedger(t)

	roundBodies, execs, rounds, finalText := pfClientLoop(t, gw, "Run the task")
	if rounds != 1 || execs != 0 {
		t.Fatalf("rounds=%d execs=%d, want 1 round and 0 executed tool actions", rounds, execs)
	}
	if finalText != "I cannot run that." {
		t.Fatalf("final text %q, want the surviving text block", finalText)
	}
	frames := ccNativeFrames(t, roundBodies[0])
	ccAssertNativeDeniedGone(t, roundBodies[0])
	ccAssertSSESingleFinish(t, frames)
	ccAssertSSEStopReason(t, frames, "end_turn") // the stranded finish repairs

	bodies := up.bodiesSnapshot()
	if len(bodies) != 1 {
		t.Fatalf("upstream saw %d requests, want exactly 1", len(bodies))
	}
	for _, b := range bodies {
		if strings.Contains(b, `"type":"tool_result"`) {
			t.Fatalf("no tool_result may ever reach the upstream:\n%s", b)
		}
	}
	await(1)
	pfAssertLedgerRows(t, snapshot(), []pfLedgerRow{{typ: "request.completed", in: 7, out: 5}})
}

// TestMessagesNative_FaultUpstream429RetryOwnership — fault 2.
func TestMessagesNative_FaultUpstream429RetryOwnership(t *testing.T) {
	up := &ccUpstream{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		up.mu.Lock()
		up.bodies = append(up.bodies, string(raw))
		up.mu.Unlock()
		if len(up.bodies) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "3")
			w.Header().Set("X-Should-Retry", "true")
			w.Header().Set("Anthropic-Ratelimit-Unified-Reset", "10")
			w.Header().Set("Request-Id", "req_429")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, pf429Body)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, pfRetryOkRound)
	}))
	defer upstream.Close()

	gw := nativeMessagesGateway(t, upstream.URL)
	snapshot, await := pfLedger(t)

	const reqBody = `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"Hi"}],"stream":true}`
	rec1 := postMessages(t, gw, reqBody)
	pfAssert429Contract(t, rec1)
	if got := len(up.bodiesSnapshot()); got != 1 {
		t.Fatalf("the gateway must dispatch exactly one upstream request per client request, got %d", got)
	}

	rec2 := postMessages(t, gw, reqBody) // the client-owned retry
	if rec2.Code != http.StatusOK || rec2.Body.String() != pfRetryOkRound {
		t.Fatalf("round 2 status %d body %s", rec2.Code, rec2.Body.String())
	}

	bodies := up.bodiesSnapshot()
	if len(bodies) != 2 || bodies[0] != bodies[1] {
		t.Fatalf("the client-owned retry must be the only second dispatch and resend identical bytes (%d requests)", len(bodies))
	}
	await(2)
	pfAssertLedgerRows(t, snapshot(), []pfLedgerRow{
		{typ: "request.failed", in: 0, out: 0},
		{typ: "request.completed", in: 6, out: 3},
	})
}

// TestMessagesNative_FaultMalformedSSEPassthrough — fault 3.
func TestMessagesNative_FaultMalformedSSEPassthrough(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, pfMalformedRound)
	}))
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	snapshot, await := pfLedger(t)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	if body != pfMalformedRound {
		t.Fatalf("malformed frames must relay byte-identically:\ngot  %q\nwant %q", body, pfMalformedRound)
	}
	ccAssertSSESingleFinish(t, ccNativeFrames(t, body))
	await(1)
	pfAssertLedgerRows(t, snapshot(), []pfLedgerRow{{typ: "request.completed", in: 6, out: 4}})
}

// pfAssertRetryOwnership asserts the upstream dispatch discipline of a
// fault-recovery loop: exactly one request per client round, the
// client-owned retry resending the identical conversation, and exactly
// one tool_result reaching the upstream across the whole conversation.
func pfAssertRetryOwnership(t *testing.T, bodies []string, want, resultIdx int) {
	t.Helper()
	if len(bodies) != want {
		t.Fatalf("upstream saw %d requests, want exactly one per client round (%d)", len(bodies), want)
	}
	if bodies[0] != bodies[1] {
		t.Fatalf("the client-owned retry must resend the identical conversation:\n%s\n%s", bodies[0], bodies[1])
	}
	toolResults := 0
	for _, b := range bodies {
		toolResults += strings.Count(b, `"type":"tool_result"`)
	}
	if toolResults != 1 || !strings.Contains(bodies[resultIdx], `"tool_use_id":"toolu_1"`) {
		t.Fatalf("exactly one tool_result must reach the upstream across the conversation, got %d", toolResults)
	}
}

// TestMessagesNative_FaultTruncatedAfterToolRetryOwnership — fault 4.
func TestMessagesNative_FaultTruncatedAfterToolRetryOwnership(t *testing.T) {
	up := &ccUpstream{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		up.mu.Lock()
		up.bodies = append(up.bodies, string(raw))
		n := len(up.bodies)
		up.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		switch n {
		case 1:
			_, _ = io.WriteString(w, pfCutToolRound)
			flusher.Flush()
			return // EOF: the truncation fault
		case 2:
			_, _ = io.WriteString(w, pfRetryToolRound)
		default:
			_, _ = io.WriteString(w, pfDoneRound)
		}
	}))
	defer upstream.Close()

	gw := nativeMessagesGateway(t, upstream.URL)
	snapshot, await := pfLedger(t)

	roundBodies, execs, rounds, finalText := pfClientLoop(t, gw, "Run the task")
	if rounds != 3 || execs != 1 {
		t.Fatalf("rounds=%d execs=%d, want 3 rounds and exactly 1 executed tool action", rounds, execs)
	}
	if finalText != "Task done: hello" {
		t.Fatalf("final text %q", finalText)
	}
	pfAssertCutTail(t, roundBodies[0])
	if roundBodies[1] != pfRetryToolRound || roundBodies[2] != pfDoneRound {
		t.Fatalf("rounds 2-3 must relay byte-identically:\n%q\n%q", roundBodies[1], roundBodies[2])
	}

	bodies := up.bodiesSnapshot()
	pfAssertRetryOwnership(t, bodies, 3, 2)
	await(3)
	pfAssertLedgerRows(t, snapshot(), []pfLedgerRow{
		{typ: "request.completed", in: 4, out: 0},
		{typ: "request.completed", in: 4, out: 9},
		{typ: "request.completed", in: 5, out: 2},
	})
}

// TestMessagesNative_FaultUnknownEventPassthrough — fault 5.
func TestMessagesNative_FaultUnknownEventPassthrough(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, pfUnknownRound)
	}))
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	snapshot, await := pfLedger(t)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	if body != pfUnknownRound {
		t.Fatalf("unknown events and members must relay byte-identically:\ngot  %q\nwant %q", body, pfUnknownRound)
	}
	ccAssertSSESingleFinish(t, ccNativeFrames(t, body))
	await(1)
	pfAssertLedgerRows(t, snapshot(), []pfLedgerRow{{typ: "request.completed", in: 6, out: 3}})
}

// TestMessagesNative_FaultIdleTimeoutOpenTool — fault 6.
func TestMessagesNative_FaultIdleTimeoutOpenTool(t *testing.T) {
	t.Run("open tool block", func(t *testing.T) {
		up := &ccUpstream{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			up.mu.Lock()
			up.bodies = append(up.bodies, string(raw))
			up.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w, pfOpenToolPrefix)
			flusher.Flush()
			<-r.Context().Done() // the stall: accepted, then silence
		}))
		defer server.Close()

		gw := nativeMessagesGateway(t, server.URL)
		gw.streamIdleTimeout = 80 * time.Millisecond
		snapshot, await := pfLedger(t)

		start := time.Now()
		body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
		if took := time.Since(start); took > 2*time.Second {
			t.Fatalf("the watchdog must cut the stalled upstream quickly (took %v):\n%s", took, body)
		}
		if body != pfOpenToolPrefix+pfSynthStop0+pfSynthErr {
			t.Fatalf("the timed-out stream must keep the prefix, close the open tool block, and error — never a message_stop:\n%q", body)
		}
		if len(up.bodiesSnapshot()) != 1 {
			t.Fatalf("upstream saw %d requests, want exactly 1", len(up.bodiesSnapshot()))
		}
		await(1)
		pfAssertLedgerRows(t, snapshot(), []pfLedgerRow{{typ: "request.completed", in: 4, out: 0}})
	})

	t.Run("incomplete held run discarded on cancel", func(t *testing.T) {
		up := &ccUpstream{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			up.mu.Lock()
			up.bodies = append(up.bodies, string(raw))
			up.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w, pfHeldCalcPrefix)
			flusher.Flush()
			<-r.Context().Done() // the stall while the gate holds the run
		}))
		defer server.Close()

		gw := nativeMessagesGateway(t, server.URL)
		gw.streamIdleTimeout = 80 * time.Millisecond
		gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("zsh")}}, time.Minute)
		snapshot, await := pfLedger(t)

		start := time.Now()
		body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
		if took := time.Since(start); took > 2*time.Second {
			t.Fatalf("the watchdog must cut the stalled upstream quickly (took %v):\n%s", took, body)
		}
		startFrame, _, _ := strings.Cut(pfHeldCalcPrefix, "event: content_block_start")
		if body != startFrame+pfSynthErr {
			t.Fatalf("an interrupted held run must not deliver any tool frames:\n%q", body)
		}
		if len(up.bodiesSnapshot()) != 1 {
			t.Fatalf("upstream saw %d requests, want exactly 1", len(up.bodiesSnapshot()))
		}
		await(1)
		pfAssertLedgerRows(t, snapshot(), []pfLedgerRow{{typ: "request.completed", in: 4, out: 0}})
	})
}
