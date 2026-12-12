package cli

// TOOL-02 native-surface controls: the SSE enforcement twin of
// TestMessagesNative_ToolPolicyEnforced plus the edge-case contract — args
// guard, all-denied stop repair, byte-identical passthrough when the policy
// does not apply, malformed/truncated streams failing closed, unknown
// compatible events not bypassing a denial, and org isolation. All ride a
// real toolpolicy engine over an in-memory loader and a mock anthropic
// upstream, and observe the ledger through observeEvent.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// ccCaptureNativeLedger funnels the messages-endpoint analytics events: the
// latest terminal (request.completed/failed) and the total event count.
func ccCaptureNativeLedger(t *testing.T) (terminal func() *eventpub.Event, events func() int) {
	t.Helper()
	var ev *eventpub.Event
	var count int
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint != "messages" {
			return
		}
		count++
		if e.EventType == "request.completed" || e.EventType == "request.failed" {
			ev = e
		}
	})
	t.Cleanup(restore)
	return func() *eventpub.Event { return ev }, func() int { return count }
}

// ccNativeContentBlocks decodes the content array of a native reply.
func ccNativeContentBlocks(t *testing.T, body string) []map[string]any {
	t.Helper()
	var doc struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("decode native body: %v", err)
	}
	return doc.Content
}

// ccNativeStopReason decodes the top-level stop_reason of a native reply.
func ccNativeStopReason(t *testing.T, body string) string {
	t.Helper()
	var doc struct {
		StopReason string `json:"stop_reason"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("decode native body: %v", err)
	}
	return doc.StopReason
}

// ccFrame renders one native SSE frame.
func ccFrame(event, data string) string { return "event: " + event + "\ndata: " + data + "\n\n" }

// ccNativeSSEUpstream serves one fixed native SSE frame sequence (frames
// carry their own separators), flushing after each.
func ccNativeSSEUpstream(t *testing.T, frames []string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, f := range frames {
			_, _ = io.WriteString(w, f)
			flusher.Flush()
		}
	}))
}

// ccNativeFrames splits a client-visible SSE stream into parsed frames.
// Data that does not parse (deliberately malformed controls) leaves Data
// nil but the Event name is still recovered.
func ccNativeFrames(t *testing.T, body string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(body), "\n\n") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var datas []string
		for _, line := range strings.Split(raw, "\n") {
			if d, ok := strings.CutPrefix(line, "data: "); ok {
				datas = append(datas, d)
			}
		}
		if len(datas) == 0 {
			t.Fatalf("frame without data payload: %q", raw)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(strings.Join(datas, "\n")), &doc); err != nil {
			continue // malformed control frames stay in the raw assertions
		}
		out = append(out, doc)
	}
	return out
}

// ccCountType counts the parsed frames of one native event type.
func ccCountType(frames []map[string]any, typ string) int {
	n := 0
	for _, f := range frames {
		if v, _ := f["type"].(string); v == typ {
			n++
		}
	}
	return n
}

// ccBlockByName returns the first content_block_start frame whose block
// declares the named tool.
func ccBlockByName(t *testing.T, frames []map[string]any, name string) map[string]any {
	t.Helper()
	for _, f := range frames {
		if v, _ := f["type"].(string); v != "content_block_start" {
			continue
		}
		block, _ := f["content_block"].(map[string]any)
		if block != nil && block["name"] == name {
			return f
		}
	}
	t.Fatalf("no content_block_start for %q in %d frames", name, len(frames))
	return nil
}

// ccStopReasonFromDelta extracts the message_delta stop_reason.
func ccStopReasonFromDelta(t *testing.T, frames []map[string]any) string {
	t.Helper()
	for _, f := range frames {
		if v, _ := f["type"].(string); v != "message_delta" {
			continue
		}
		delta, _ := f["delta"].(map[string]any)
		if delta == nil {
			continue
		}
		if reason, _ := delta["stop_reason"].(string); reason != "" {
			return reason
		}
	}
	t.Fatalf("no message_delta stop_reason found")
	return ""
}

// Fixed wire frames for the streaming controls: message_start (usage 5/0),
// a text block, a bash tool_use block and a calculator tool_use block, the
// message_delta finish and the message_stop terminal.
var (
	ccMsgStartFrame  = ccFrame("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":5,"output_tokens":0}}}`)
	ccTextStartFrame = ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`)
	ccTextDeltaFrame = ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`)
	ccTextStopFrame  = ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`)
	ccBashStartFrame = ccFrame("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`)
	ccBashDeltaFrame = ccFrame("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"ls\"}"}}`)
	ccBashStopFrame  = ccFrame("content_block_stop", `{"type":"content_block_stop","index":1}`)
	ccCalcStartFrame = ccFrame("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}},"vendor_hint":{"keep":true}}`)
	ccCalcDeltaFrame = ccFrame("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"expr\":\"2+2\"}"}}`)
	ccCalcStopFrame  = ccFrame("content_block_stop", `{"type":"content_block_stop","index":2}`)
	ccDeltaFrame     = ccFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}`)
	ccStopFrame      = ccFrame("message_stop", `{"type":"message_stop"}`)
)

// ccSSEBody posts a streaming native request and returns the client stream.
func ccSSEBody(t *testing.T, gw *gateway, body string) string {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r := chi.NewRouter()
	gw.routes(r)
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// TestMessagesNative_ToolPolicyAllDenied pins the stop repair: when every
// declared tool_use was denied, the "tool_use" stop_reason rewrites to
// "end_turn" so the client tool loop is never stranded, and the reply
// carries exactly the surviving (non-tool) content.
func TestMessagesNative_ToolPolicyAllDenied(t *testing.T) {
	const reply = `{"id":"msg_3","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"text","text":"working"},{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"ls"}}],"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":4}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "bash") {
		t.Fatalf("denied tool_use must not reach the client: %s", rec.Body.String())
	}
	blocks := ccNativeContentBlocks(t, rec.Body.String())
	if len(blocks) != 1 || blocks[0]["type"] != "text" {
		t.Fatalf("only the text block must survive: %s", rec.Body.String())
	}
	if reason := ccNativeStopReason(t, rec.Body.String()); reason != "end_turn" {
		t.Fatalf("an all-denied finish must rewrite to end_turn, got %q", reason)
	}
}

// TestMessagesNative_ToolPolicyArgsGuard pins the declared-args guard on
// the native surface: a calculator ALLOW row with an args deny_regex drops
// the call whose input matches — the args row activates the gate by
// itself (HasResponseGates: no deny row is required).
func TestMessagesNative_ToolPolicyArgsGuard(t *testing.T) {
	const reply = `{"id":"msg_4","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"tool_use","id":"toolu_9","name":"calculator","input":{"expr":"SECRET-TOKEN-123 + 1"}}],"stop_reason":"tool_use","usage":{"input_tokens":2,"output_tokens":2}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{
		sseArgsDenyRow("calculator", "SECRET-TOKEN"),
	}}, time.Minute)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "calculator") || strings.Contains(rec.Body.String(), "SECRET-TOKEN") {
		t.Fatalf("args-denied tool_use must not reach the client: %s", rec.Body.String())
	}
	if reason := ccNativeStopReason(t, rec.Body.String()); reason != "end_turn" {
		t.Fatalf("an all-denied finish must rewrite to end_turn, got %q", reason)
	}
}

// TestMessagesNative_ToolPolicyNoDenyByteIdentity pins the zero-cost
// posture: an unrelated deny row must not touch the reply at all.
func TestMessagesNative_ToolPolicyNoDenyByteIdentity(t *testing.T) {
	const reply = `{"id":"msg_5","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"ls"}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("shell")}}, time.Minute)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != reply {
		t.Fatalf("an unrelated deny row must keep byte identity, got %s", rec.Body.String())
	}
}

// ---- shared enforcement assertions ----

// ccAssertNativeGated asserts one gated native JSON reply: status 200, the
// denied tool never appears, the surviving blocks and the tool_use finish
// are intact.
func ccAssertNativeGated(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("native status %d %s", rec.Code, rec.Body.String())
	}
	ccAssertNativeDeniedGone(t, rec.Body.String())
	ccAssertNativeSurvivors(t, rec.Body.String())
	if reason := ccNativeStopReason(t, rec.Body.String()); reason != "tool_use" {
		t.Fatalf("a surviving call keeps stop_reason tool_use, got %q", reason)
	}
}

// ccAssertNativeDeniedGone asserts the denied tool (bash/toolu_1) appears
// nowhere in a client-visible body.
func ccAssertNativeDeniedGone(t *testing.T, body string) {
	t.Helper()
	if strings.Contains(body, "bash") || strings.Contains(body, "toolu_1") {
		t.Fatalf("denied tool_use must not reach the client: %s", body)
	}
}

// ccAssertNativeSurvivors asserts the surviving native content shape: the
// text block and the allowed calculator with its id and input.
func ccAssertNativeSurvivors(t *testing.T, body string) {
	t.Helper()
	blocks := ccNativeContentBlocks(t, body)
	if len(blocks) != 2 {
		t.Fatalf("content must keep the text and calculator blocks: %s", body)
	}
	if blocks[0]["type"] != "text" || blocks[0]["text"] != "working" {
		t.Fatalf("text block must survive intact: %v", blocks[0])
	}
	if blocks[1]["type"] != "tool_use" || blocks[1]["name"] != "calculator" || blocks[1]["id"] != "toolu_2" {
		t.Fatalf("allowed tool_use must survive intact: %v", blocks[1])
	}
	input, _ := blocks[1]["input"].(map[string]any)
	if input == nil || input["expr"] != "2+2" {
		t.Fatalf("allowed tool input must survive intact: %v", blocks[1]["input"])
	}
}

// ccAssertNativeLedger asserts the single messages ledger event: a
// request.completed on the messages endpoint billing the original usage
// exactly once.
func ccAssertNativeLedger(t *testing.T, ev *eventpub.Event, eventCount int, tokensIn, tokensOut int64) {
	t.Helper()
	if ev == nil || ev.EventType != "request.completed" || ev.Endpoint != "messages" {
		t.Fatalf("ledger terminal %+v", ev)
	}
	if ev.TokensIn != tokensIn || ev.TokensOut != tokensOut {
		t.Fatalf("ledger must bill the original usage, got in=%d out=%d", ev.TokensIn, ev.TokensOut)
	}
	if eventCount != 1 {
		t.Fatalf("exactly one messages event expected, got %d", eventCount)
	}
}

// ccAssertAdaptedGate asserts the translated-route contrast: the same
// engine strips the denied call and keeps the allowed one.
func ccAssertAdaptedGate(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("adapted status %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"bash"`) {
		t.Fatalf("denied tool_call must be stripped on the translated route: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"calculator"`) {
		t.Fatalf("allowed tool_call must survive the gate: %s", rec.Body.String())
	}
}

// ccAssertSSESingleFinish asserts the stream carries exactly one finish
// and one terminal frame.
func ccAssertSSESingleFinish(t *testing.T, frames []map[string]any) {
	t.Helper()
	if ccCountType(frames, "message_stop") != 1 {
		t.Fatalf("exactly one message_stop expected, got %d", ccCountType(frames, "message_stop"))
	}
	if ccCountType(frames, "message_delta") != 1 {
		t.Fatalf("exactly one message_delta expected, got %d", ccCountType(frames, "message_delta"))
	}
}

// ccAssertSSECalcAtIndex asserts the calculator block streams at the
// expected (shifted) content_block index.
func ccAssertSSECalcAtIndex(t *testing.T, frames []map[string]any, want float64) {
	t.Helper()
	if got := ccBlockByName(t, frames, "calculator")["index"]; got != want {
		t.Fatalf("calculator must shift to the contiguous index %v, got %v", want, got)
	}
}

// ccAssertSSEStopReason asserts the message_delta finish reason.
func ccAssertSSEStopReason(t *testing.T, frames []map[string]any, want string) {
	t.Helper()
	if reason := ccStopReasonFromDelta(t, frames); reason != want {
		t.Fatalf("stop_reason must be %q, got %q", want, reason)
	}
}

// TestMessagesNative_ToolPolicyEnforcedSSE pins the streaming enforcement:
// the denied bash block is suppressed whole (never one byte), the visible
// indices stay contiguous (calculator shifts 2→1), the message_delta keeps
// tool_use (a survivor), and the ledger bills the original usage once.
func TestMessagesNative_ToolPolicyEnforcedSSE(t *testing.T) {
	server := ccNativeSSEUpstream(t, []string{
		ccMsgStartFrame, ccTextStartFrame, ccTextDeltaFrame, ccTextStopFrame,
		ccBashStartFrame, ccBashDeltaFrame, ccBashStopFrame,
		ccCalcStartFrame, ccCalcDeltaFrame, ccCalcStopFrame,
		ccDeltaFrame, ccStopFrame,
	})
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	terminal, events := ccCaptureNativeLedger(t)
	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)

	ccAssertNativeDeniedGone(t, body)
	frames := ccNativeFrames(t, body)
	ccAssertSSESingleFinish(t, frames)
	ccAssertSSECalcAtIndex(t, frames, 1)
	ccAssertSSEStopReason(t, frames, "tool_use")
	ccAssertNativeLedger(t, terminal(), events(), 5, 2)
}

// TestMessagesNative_ToolPolicySSEAllDenied pins the streaming stop
// repair: with every declared call denied, no tool frames reach the client
// and the message_delta stop_reason rewrites to end_turn.
func TestMessagesNative_ToolPolicySSEAllDenied(t *testing.T) {
	server := ccNativeSSEUpstream(t, []string{
		ccMsgStartFrame, ccTextStartFrame, ccTextDeltaFrame, ccTextStopFrame,
		ccBashStartFrame, ccBashDeltaFrame, ccBashStopFrame,
		ccDeltaFrame, ccStopFrame,
	})
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	if strings.Contains(body, "bash") || strings.Contains(body, "toolu_1") || strings.Contains(body, "input_json_delta") {
		t.Fatalf("denied tool_use frames must not reach the stream:\n%s", body)
	}
	frames := ccNativeFrames(t, body)
	ccAssertSSESingleFinish(t, frames)
	if reason := ccStopReasonFromDelta(t, frames); reason != "end_turn" {
		t.Fatalf("an all-denied finish must rewrite to end_turn, got %q", reason)
	}
}

// TestMessagesNative_ToolPolicySSEArgsGuard pins the streaming args guard:
// the calculator's accumulated input runs through GuardDeclaredArgs at its
// content_block_stop and the denied call drops before the client ever saw
// a fragment. The args ALLOW row activates the gate by itself
// (HasResponseGates: no deny row is required).
func TestMessagesNative_ToolPolicySSEArgsGuard(t *testing.T) {
	server := ccNativeSSEUpstream(t, []string{
		ccMsgStartFrame,
		ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_9","name":"calculator","input":{}}}`),
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"expr\":\"SECRET-TOKEN-123\"}"}}`),
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
		ccDeltaFrame, ccStopFrame,
	})
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{
		sseArgsDenyRow("calculator", "SECRET-TOKEN"),
	}}, time.Minute)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	if strings.Contains(body, "calculator") || strings.Contains(body, "SECRET-TOKEN") || strings.Contains(body, "input_json_delta") {
		t.Fatalf("args-denied tool_use must not reach the stream:\n%s", body)
	}
	frames := ccNativeFrames(t, body)
	ccAssertSSESingleFinish(t, frames)
	if reason := ccStopReasonFromDelta(t, frames); reason != "end_turn" {
		t.Fatalf("an all-denied finish must rewrite to end_turn, got %q", reason)
	}
}

// TestMessagesNative_ToolPolicySSENoDenyByteIdentity pins the passthrough
// posture: with an active engine whose rows never match the stream, every
// byte reaches the client unchanged.
func TestMessagesNative_ToolPolicySSENoDenyByteIdentity(t *testing.T) {
	frames := []string{
		ccMsgStartFrame, ccTextStartFrame, ccTextDeltaFrame, ccTextStopFrame,
		ccBashStartFrame, ccBashDeltaFrame, ccBashStopFrame,
		ccCalcStartFrame, ccCalcDeltaFrame, ccCalcStopFrame,
		ccDeltaFrame, ccStopFrame,
	}
	server := ccNativeSSEUpstream(t, frames)
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("shell")}}, time.Minute)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	if want := strings.Join(frames, ""); body != want {
		t.Fatalf("an unrelated deny row must keep byte identity\ngot:\n%s\nwant:\n%s", body, want)
	}
}

// TestMessagesNative_ToolPolicySSEMalformedMidRun pins the fail-closed
// malformed contract: a frame that does not parse inside an open tool_use
// run DISCARDS the run under its own reason (never releases unchecked,
// never converts into an allowed call), while a later allowed block still
// streams with its index shifted to the contiguous position. The deny row
// names neither tool, so both runs are allowed and held.
func TestMessagesNative_ToolPolicySSEMalformedMidRun(t *testing.T) {
	head := ccMsgStartFrame + ccTextStartFrame + ccTextDeltaFrame + ccTextStopFrame + ccBashStartFrame + ccBashDeltaFrame
	tail := ccCalcStartFrame + ccCalcDeltaFrame + ccCalcStopFrame + ccDeltaFrame + ccStopFrame

	t.Run("malformed stop discards the held run", func(t *testing.T) {
		server := ccNativeSSEUpstream(t, []string{head + ccFrame("content_block_stop", `{broken`) + tail})
		defer server.Close()
		gw, logs := ccFineGrainedGateway(t, server.URL)
		before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardMalformed)

		body := ccSSEBody(t, gw, ccStreamRequest)

		for _, marker := range []string{"bash", "toolu_1", `"cmd"`} {
			if strings.Contains(body, marker) {
				t.Fatalf("a discarded run must release nothing (%q found):\n%s", marker, body)
			}
		}
		frames := ccNativeFrames(t, body)
		if got := ccBlockByName(t, frames, "calculator")["index"]; got != float64(1) {
			t.Fatalf("the post-discard calculator must shift to the contiguous index 1, got %v", got)
		}
		ccAssertSSEStopReason(t, frames, "tool_use")
		ccAssertSSESingleFinish(t, frames)
		ccAssertDiscardReported(t, logs, "bash", nativeDiscardMalformed,
			ccDiscardCount()-before, ccDiscardValue(nativeDiscardMalformed)-beforeReason)
	})

	t.Run("valid stop delivers the held run", func(t *testing.T) {
		server := ccNativeSSEUpstream(t, []string{head + ccBashStopFrame + tail})
		defer server.Close()
		gw, logs := ccFineGrainedGateway(t, server.URL)
		before := ccDiscardCount()

		body := ccSSEBody(t, gw, ccStreamRequest)

		if !strings.Contains(body, `"name":"bash"`) || !strings.Contains(body, `\"cmd\":\"ls\"`) {
			t.Fatalf("a run that stops cleanly must deliver whole:\n%s", body)
		}
		if got := ccBlockByName(t, ccNativeFrames(t, body), "calculator")["index"]; got != float64(2) {
			t.Fatalf("nothing was removed before the calculator, so it keeps its wire index 2, got %v", got)
		}
		ccAssertNoDiscard(t, logs, ccDiscardCount()-before)
	})
}

// TestMessagesNative_ToolPolicySSETruncatedMidRun pins the truncation
// contract: an upstream cut inside an open, ALLOWED tool_use run discards
// the run fail-closed under its own reason (no partial arguments ever
// stream), the relay still closes the client stream with its single
// synthesized terminal, and the ledger bills the partial usage exactly
// once (native D1 cut canon). The same run delivers when it stops.
func TestMessagesNative_ToolPolicySSETruncatedMidRun(t *testing.T) {
	held := ccMsgStartFrame + ccBashStartFrame + ccBashDeltaFrame
	cases := []struct {
		name   string
		frames string
	}{
		{"cut after the last whole frame", held},
		{"cut inside the next line", held + "event: content_block_stop\nda"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := ccRawSSEUpstream(t, []string{tc.frames})
			defer server.Close()
			gw, logs := ccFineGrainedGateway(t, server.URL)
			before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardTerminalInRun)
			terminal, events := ccCaptureNativeLedger(t)

			body := ccSSEBody(t, gw, ccStreamRequest)

			ccAssertHeldRunFailedClosed(t, body, logs, nativeDiscardTerminalInRun,
				ccDiscardCount()-before, ccDiscardValue(nativeDiscardTerminalInRun)-beforeReason)
			ccAssertNativeLedger(t, terminal(), events(), 5, 0)
		})
	}

	t.Run("clean stop delivers the held run", func(t *testing.T) {
		server := ccNativeSSEUpstream(t, []string{ccMsgStartFrame, ccBashStartFrame, ccBashDeltaFrame, ccBashStopFrame})
		defer server.Close()
		gw, logs := ccFineGrainedGateway(t, server.URL)
		before := ccDiscardCount()

		body := ccSSEBody(t, gw, ccStreamRequest)

		if !strings.Contains(body, `"name":"bash"`) || !strings.Contains(body, `\"cmd\":\"ls\"`) {
			t.Fatalf("a run that stops cleanly must deliver whole:\n%s", body)
		}
		ccAssertNoDiscard(t, logs, ccDiscardCount()-before)
	})
}

// TestMessagesNative_ToolPolicySSEUnknownEvent pins the unknown-compatible
// contract: an unrecognized event type carrying a content_block index is
// renumbered with the same shift (no stale indices after a removal), and
// unknown members on a content_block_start do not bypass the decision —
// the denied bash stays dropped, the calculator streams at its shifted
// index.
func TestMessagesNative_ToolPolicySSEUnknownEvent(t *testing.T) {
	server := ccNativeSSEUpstream(t, []string{
		ccMsgStartFrame,
		ccBashStartFrame, ccBashDeltaFrame, ccBashStopFrame,
		ccFrame("vendor_ping", `{"type":"vendor_ping","index":2,"note":"x"}`),
		ccCalcStartFrame, ccCalcDeltaFrame, ccCalcStopFrame,
		ccDeltaFrame, ccStopFrame,
	})
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	if strings.Contains(body, "bash") || strings.Contains(body, "toolu_1") {
		t.Fatalf("denied tool_use must not reach the stream:\n%s", body)
	}
	if !strings.Contains(body, `"index":1,"note":"x"`) && !strings.Contains(body, `{"type":"vendor_ping","index":1`) {
		t.Fatalf("the unknown event's index must shift with the removals:\n%s", body)
	}
	frames := ccNativeFrames(t, body)
	if ccBlockByName(t, frames, "calculator")["index"] != float64(1) {
		t.Fatalf("calculator must shift to the contiguous index 1:\n%s", body)
	}
	ccAssertSSESingleFinish(t, frames)
}

// orgLoader is a policy loader keyed by org (memLoader ignores the org), so
// controls can prove the engine keys its decisions on the request's org.
type orgLoader struct {
	byOrg map[string][]toolpolicy.Policy
}

func (m *orgLoader) ListEnabled(_ context.Context, org string) ([]toolpolicy.Policy, error) {
	return m.byOrg[org], nil
}

// TestMessagesNative_ToolPolicyOrgIsolated pins the tenant boundary: a deny
// row scoped to org-1 gates org-1's native replies and leaves org-2's
// untouched, on one shared engine.
func TestMessagesNative_ToolPolicyOrgIsolated(t *testing.T) {
	const reply = `{"id":"msg_6","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"ls"}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&orgLoader{byOrg: map[string][]toolpolicy.Policy{
		"org-1": {denyTool("bash")},
	}}, time.Minute)

	const body = `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}]}`
	scoped := postMessagesForOrg(t, gw, body, "org-1")
	if scoped.Code != http.StatusOK || strings.Contains(scoped.Body.String(), "bash") {
		t.Fatalf("org-1 must be gated: %d %s", scoped.Code, scoped.Body.String())
	}
	other := postMessagesForOrg(t, gw, body, "org-2")
	if other.Code != http.StatusOK {
		t.Fatalf("org-2 status %d %s", other.Code, other.Body.String())
	}
	blocks := ccNativeContentBlocks(t, other.Body.String())
	if len(blocks) != 1 || blocks[0]["name"] != "bash" {
		t.Fatalf("org-2 has no policy rows and must see the reply untouched: %s", other.Body.String())
	}
	again := postMessagesForOrg(t, gw, body, "org-1")
	if again.Code != http.StatusOK || strings.Contains(again.Body.String(), "bash") {
		t.Fatalf("org-1 must stay gated after the org-2 request: %d %s", again.Code, again.Body.String())
	}
}

// ---- wire-shape and protocol-edge controls ----

// ccRawSSEUpstream serves raw byte chunks verbatim (frame shapes, terminal
// styles and cut positions are under the test's control), flushing each.
func ccRawSSEUpstream(t *testing.T, chunks []string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, chunk := range chunks {
			_, _ = io.WriteString(w, chunk)
			flusher.Flush()
		}
	}))
}

// ccReadGateUntil drains the gate reader until want appears in the output.
func ccReadGateUntil(t *testing.T, g io.Reader, want string) string {
	t.Helper()
	var acc []byte
	buf := make([]byte, 4096)
	for !strings.Contains(string(acc), want) {
		n, err := g.Read(buf)
		acc = append(acc, buf[:n]...)
		if err != nil {
			t.Fatalf("gate ended before %q: %v\noutput so far:\n%s", want, err, acc)
		}
	}
	return string(acc)
}

// ccMutLoader is an org loader whose rows a test swaps mid-stream.
type ccMutLoader struct {
	mu  sync.Mutex
	pos []toolpolicy.Policy
}

func (l *ccMutLoader) ListEnabled(context.Context, string) ([]toolpolicy.Policy, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pos, nil
}

func (l *ccMutLoader) set(policies []toolpolicy.Policy) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pos = policies
}

// ccChanReader hands one chunk per Read: the test drives the upstream byte
// stream deterministically (write → drain → mutate → write).
type ccChanReader chan []byte

func (r ccChanReader) Read(p []byte) (int, error) {
	chunk, ok := <-r
	if !ok {
		return 0, io.EOF
	}
	n := copy(p, chunk)
	if n < len(chunk) {
		rest := chunk[n:]
		go func() { r <- rest }()
	}
	return n, nil
}

// TestMessagesNative_ToolPolicySSEDataOnlyFrames pins the decode-parity
// regression: frames that carry NO event line (data-only, the payload's
// type member names the event) route exactly like event-line frames —
// the denied bash is suppressed whole and the calculator shifts forward.
func TestMessagesNative_ToolPolicySSEDataOnlyFrames(t *testing.T) {
	chunks := []string{
		"data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n",
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_1\",\"name\":\"bash\",\"input\":{}}}\n\n",
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"cmd\\\":\\\"ls\\\"}\"}}\n\n",
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_2\",\"name\":\"calculator\",\"input\":{}}}\n\n",
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"expr\\\":\\\"2+2\\\"}\"}}\n\n",
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n\n",
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":2}}\n\n",
		"data: {\"type\":\"message_stop\"}\n\n",
	}
	server := ccRawSSEUpstream(t, chunks)
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	ccAssertNativeDeniedGone(t, body)
	if strings.Contains(body, `\"cmd\":"`) || strings.Contains(body, `\"cmd\"`) {
		t.Fatalf("denied run deltas must not reach the stream:\n%s", body)
	}
	frames := ccNativeFrames(t, body)
	ccAssertSSESingleFinish(t, frames)
	ccAssertSSECalcAtIndex(t, frames, 0)
	ccAssertSSEStopReason(t, frames, "tool_use")
}

// TestMessagesNative_ToolPolicySSECRTerminators pins the terminator
// parity: a CR-only upstream (lone-CR line and frame terminators, no LF
// anywhere) decodes like an LF one — the denial holds, the survivor's
// index shifts, and the forwarded frames keep the CR byte style.
func TestMessagesNative_ToolPolicySSECRTerminators(t *testing.T) {
	ccCR := func(event, data string) string {
		return "event: " + event + "\rdata: " + data + "\r\r"
	}
	chunks := []string{strings.Join([]string{
		ccCR("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":5,"output_tokens":0}}}`),
		ccCR("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`),
		ccCR("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"ls\"}"}}`),
		ccCR("content_block_stop", `{"type":"content_block_stop","index":1}`),
		ccCR("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}}}`),
		ccCR("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"expr\":\"2+2\"}"}}`),
		ccCR("content_block_stop", `{"type":"content_block_stop","index":2}`),
		ccCR("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}`),
		ccCR("message_stop", `{"type":"message_stop"}`),
	}, "")}
	server := ccRawSSEUpstream(t, chunks)
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	if strings.Contains(body, "bash") || strings.Contains(body, "toolu_1") || strings.Contains(body, `"cmd"`) {
		t.Fatalf("denied tool_use must not reach the CR stream:\n%s", body)
	}
	if !strings.Contains(body, `"name":"calculator"`) || !strings.Contains(body, `\"expr\":\"2+2\"`) {
		t.Fatalf("the allowed tool must survive the CR stream:\n%s", body)
	}
	if !strings.Contains(body, `"index":1`) {
		t.Fatalf("the calculator must shift to the contiguous index 1:\n%s", body)
	}
	if !strings.Contains(body, `"stop_reason":"tool_use"`) {
		t.Fatalf("a survivor keeps tool_use:\n%s", body)
	}
	if !strings.Contains(body, "\r") || strings.Contains(body, "\n") {
		t.Fatalf("forwarded frames must keep the lone-CR byte style (no LF anywhere):\n%s", body)
	}
}

// TestMessagesNative_ToolPolicySSESalvageTail pins the tail parity: an
// upstream cut that lands exactly after a complete data line (an event
// missing only its separator) routes through the gate like the relay's
// own salvage would. A denied start counts as a denial and delivers
// nothing; an allowed frame behind an earlier removal is renumbered, so
// the gate routed it rather than dropping the tail.
func TestMessagesNative_ToolPolicySSESalvageTail(t *testing.T) {
	denied := `event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}` + "\n"
	textStart := `event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}` + "\n"

	t.Run("relay closes with one synthesized terminal", func(t *testing.T) {
		assertSalvagedTailTerminal(t, denied)
	})

	t.Run("denial counted", func(t *testing.T) {
		before := ccDeniedValue("bash")
		g, _ := ccGateWithLog(ccMsgStartFrame+denied, denyTool("bash"))

		out, err := io.ReadAll(g)

		if err != nil || strings.Contains(string(out), "toolu_1") {
			t.Fatalf("a salvaged denied frame must deliver nothing, err=%v:\n%s", err, out)
		}
		if d := ccDeniedValue("bash") - before; d != 1 {
			t.Fatalf("the salvaged frame must count as one denial, got %v", d)
		}
	})

	t.Run("allowed tail is routed", func(t *testing.T) {
		g, _ := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+ccBashStopFrame+textStart, denyTool("bash"))

		out, err := io.ReadAll(g)

		if err != nil || !strings.Contains(string(out), `"type":"text"`) || !strings.Contains(string(out), `"index":1`) {
			t.Fatalf("the salvaged frame must be routed and renumbered, err=%v:\n%s", err, out)
		}
		if strings.Contains(string(out), `"index":2`) {
			t.Fatalf("a raw forward would keep the wire index 2:\n%s", out)
		}
	})
}

func assertSalvagedTailTerminal(t *testing.T, denied string) {
	t.Helper()
	server := ccRawSSEUpstream(t, []string{ccMsgStartFrame, denied})
	defer server.Close()
	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)
	terminal, events := ccCaptureNativeLedger(t)
	body := ccSSEBody(t, gw, ccStreamRequest)
	if strings.Contains(body, "bash") || strings.Contains(body, "toolu_1") {
		t.Fatalf("a salvaged denied frame must deliver nothing:\n%s", body)
	}
	frames := ccNativeFrames(t, body)
	if n := ccCountType(frames, "message_stop") + ccCountType(frames, "error"); n != 1 {
		t.Fatalf("exactly one synthesized terminal expected, got %d:\n%s", n, body)
	}
	ev := terminal()
	if ev == nil || ev.EventType != "request.completed" || ev.TokensIn != 5 {
		t.Fatalf("the cut bills partial usage once, got %+v", ev)
	}
	if events() != 1 {
		t.Fatalf("exactly one messages event expected, got %d", events())
	}
}

// TestMessagesNative_ToolGateReaderRequestCancelReleasesHeldRun pins the
// release contract: a held allowed run releases ONLY when the REQUEST
// context dies — that means the client itself is gone (D-15) — through
// the shifted path, without exposing a raw wire index when an earlier
// block was already removed. Every other end while the client still reads
// (clean, cut, idle watchdog) discards the run fail-closed instead; the
// watchdog cancels a separate stream context and never reaches this path
// (see TestMessagesNative_ToolPolicySSEIdleTimeoutHeldRunFailsClosed).
func TestMessagesNative_ToolGateReaderRequestCancelReleasesHeldRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)
	src := make(ccChanReader, 4)
	g := newNativeToolGateReader(ctx, src, engine, "org-1", "*")

	src <- []byte(ccMsgStartFrame)
	src <- []byte(ccBashStartFrame)                   // denied at declaration: shift 1
	src <- []byte(ccCalcStartFrame)                   // allowed: held
	src <- []byte(ccFrame("ping", `{"type":"ping"}`)) // observable: every earlier frame is settled
	first := ccReadGateUntil(t, g, `"type":"ping"`)
	if strings.Contains(first, "bash") || strings.Contains(first, "toolu_1") {
		t.Fatalf("the denied run must deliver nothing:\n%s", first)
	}

	cancel() // the request context dies: the client is gone
	close(src)
	out, err := io.ReadAll(g)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(out), "calculator") {
		t.Fatalf("a cancelled context must release the held allowed run:\n%s", out)
	}
	if strings.Contains(string(out), `"index":2`) {
		t.Fatalf("a release after a removal must map the held run's index (raw 2 -> visible 1):\n%s", out)
	}
	if !strings.Contains(string(out), `"index":1`) {
		t.Fatalf("the released start must carry the mapped visible index:\n%s", out)
	}
}

// TestMessagesNative_ToolGateReaderMismatchDeltaSwallowed pins the
// violating-frame rule: a delta aimed at the held run's own index whose
// type the run does not accept is the frame that CAUSES the fail-closed
// discard — its own content must swallow with the run, never surface
// headless under an index another block will own.
func TestMessagesNative_ToolGateReaderMismatchDeltaSwallowed(t *testing.T) {
	engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{
		sseArgsDenyRow("calculator", "NEVER-MATCHES-QQ7"),
	}}, time.Minute)
	violation := ccFrame("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"VIOLFRAME-MARKER"}}`)
	g := newNativeToolGateReader(context.Background(), strings.NewReader(
		ccMsgStartFrame+ccCalcStartFrame+violation+
			ccFrame("content_block_stop", `{"type":"content_block_stop","index":2}`)+
			ccDeltaFrame+ccStopFrame), engine, "org-1", "*")
	out, err := io.ReadAll(g)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(out), "VIOLFRAME-MARKER") {
		t.Fatalf("the frame that caused the discard must not surface:\n%s", out)
	}
	if strings.Contains(string(out), "calculator") || strings.Contains(string(out), "input_json_delta") {
		t.Fatalf("the discarded run must release nothing:\n%s", out)
	}
	if !strings.Contains(string(out), `"stop_reason":"end_turn"`) {
		t.Fatalf("a fail-closed discard must strand no tool loop (end_turn rewrite):\n%s", out)
	}
}

// TestMessagesNative_ToolGateReaderCommentParity pins keepalive comment
// parity with the relay: ':' lines ride no event and forward immediately
// — byte-identically around a resolved run, and alive even when a
// trailing comment is all that follows an unresolved (discarded) run.
func TestMessagesNative_ToolGateReaderCommentParity(t *testing.T) {
	engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	t.Run("byte identity", func(t *testing.T) {
		input := ": opening\n\n" + ccMsgStartFrame + ccCalcStartFrame + ccCalcDeltaFrame + ccCalcStopFrame + ": done\n"
		g := newNativeToolGateReader(context.Background(), strings.NewReader(input), engine, "org-1", "*")
		out, err := io.ReadAll(g)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if string(out) != input {
			t.Fatalf("comments must forward immediately and byte-identically\ngot:\n%q\nwant:\n%q", out, input)
		}
	})

	t.Run("trailing comment survives unresolved run", func(t *testing.T) {
		input := ccMsgStartFrame + ccCalcStartFrame + ": done\n"
		g := newNativeToolGateReader(context.Background(), strings.NewReader(input), engine, "org-1", "*")
		out, err := io.ReadAll(g)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if !strings.Contains(string(out), ": done") {
			t.Fatalf("a trailing comment must not die in the frame buffer:\n%q", out)
		}
		if strings.Contains(string(out), "calculator") {
			t.Fatalf("the unresolved run still discards fail-closed:\n%s", out)
		}
	})
}

// TestMessagesNative_ToolGateReaderCommentDelivery pins delivery, not
// just order: a completed comment line reaches the client while the
// upstream is still open and silent (no complete frame behind it), the
// buffer never accumulates a comment-only stretch, and a trailing
// comment at EOF still delivers exactly once.
func TestMessagesNative_ToolGateReaderCommentDelivery(t *testing.T) {
	engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	t.Run("delivers while upstream stalls", func(t *testing.T) {
		src := make(ccChanReader, 1)
		g := newNativeToolGateReader(context.Background(), src, engine, "org-1", "*")
		src <- []byte(": ka\n") // one complete comment; nothing more, channel OPEN

		type readResult struct {
			out string
			err error
		}
		done := make(chan readResult, 1)
		go func() {
			buf := make([]byte, 64)
			n, err := g.Read(buf)
			done <- readResult{string(buf[:n]), err}
		}()
		select {
		case r := <-done:
			if r.err != nil || r.out != ": ka\n" {
				t.Fatalf("a completed comment must deliver while the upstream is open, got %q err=%v", r.out, r.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("Read blocked on the next upstream line instead of returning the completed comment")
		}

		close(src) // then the stream ends cleanly; no duplicate delivery
		rest, err := io.ReadAll(g)
		if err != nil || len(rest) != 0 {
			t.Fatalf("the comment must not repeat at the stream end, got %q err=%v", rest, err)
		}
	})

	t.Run("comment-only stream delivers once", func(t *testing.T) {
		g := newNativeToolGateReader(context.Background(), strings.NewReader(": only\n"), engine, "org-1", "*")
		out, err := io.ReadAll(g)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if string(out) != ": only\n" || strings.Count(string(out), ": only") != 1 {
			t.Fatalf("a trailing comment must deliver exactly once, got %q", out)
		}
	})
}

// TestMessagesNative_ToolGateReaderDecodeFailSwallowed pins the
// violating-frame rule at its hardest cases: a frame whose TYPED decode
// fails (or whose payload is truncated outright) while an allowed run is
// held forces that run's fail-closed discard — and then swallows whole
// with the run it broke. Its marker must never surface, index-mapped or
// not; only the end_turn rewrite of the discarded run remains.
// ccAssertDecodeFailSwallowed pins the shared fail-closed contract of a
// discard that swallowed its own triggering frame: the frame's marker
// never surfaces, no run byte leaks, and the finish rewrites to end_turn
// so the tool loop is not stranded.
func ccAssertDecodeFailSwallowed(t *testing.T, out []byte, marker string) {
	t.Helper()
	if strings.Contains(string(out), marker) {
		t.Fatalf("the decode-fail frame that caused the discard must not surface:\n%s", out)
	}
	if strings.Contains(string(out), "input_json_delta") {
		t.Fatalf("the discarded run must release nothing:\n%s", out)
	}
	if !strings.Contains(string(out), `"stop_reason":"end_turn"`) {
		t.Fatalf("a fail-closed discard must strand no tool loop:\n%s", out)
	}
}

func TestMessagesNative_ToolGateReaderDecodeFailSwallowed(t *testing.T) {
	t.Run("typed decode fail", func(t *testing.T) {
		engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)
		bad := ccFrame("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":5},"note":"DECODEFAIL-MARKER"}`)
		g := newNativeToolGateReader(context.Background(), strings.NewReader(
			ccMsgStartFrame+ccBashStartFrame+ccCalcStartFrame+bad+
				ccFrame("content_block_stop", `{"type":"content_block_stop","index":2}`)+
				ccDeltaFrame+ccStopFrame), engine, "org-1", "*")
		out, err := io.ReadAll(g)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if strings.Contains(string(out), "calculator") {
			t.Fatalf("the discarded run must release nothing:\n%s", out)
		}
		ccAssertDecodeFailSwallowed(t, out, "DECODEFAIL-MARKER")
	})

	t.Run("negative index hold", func(t *testing.T) {
		// blockStart accepts signed indices, so a held run's rawIdx can
		// be negative — the swallow decision must key on the hold being
		// open, never on the index's sign.
		engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("zsh")}}, time.Minute)
		bashStart := ccFrame("content_block_start", `{"type":"content_block_start","index":-3,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`)
		bad := ccFrame("content_block_delta", `{"type":"content_block_delta","index":-3,"delta":{"type":5},"note":"NEGIDX-MARKER"}`)
		g := newNativeToolGateReader(context.Background(), strings.NewReader(
			ccMsgStartFrame+bashStart+bad+
				ccFrame("content_block_stop", `{"type":"content_block_stop","index":-3}`)+
				ccDeltaFrame+ccStopFrame), engine, "org-1", "*")
		out, err := io.ReadAll(g)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if strings.Contains(string(out), "bash") || strings.Contains(string(out), "toolu_1") {
			t.Fatalf("the discarded run must release nothing:\n%s", out)
		}
		ccAssertDecodeFailSwallowed(t, out, "NEGIDX-MARKER")
	})

	t.Run("unparseable payload", func(t *testing.T) {
		// deny zsh: the bash declaration activates the gate but stays
		// allowed (held), and the quarantine stays empty — the truncated
		// stop then exercises the held-run swallow, not the quarantine.
		engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("zsh")}}, time.Minute)
		bad := ccFrame("content_block_stop", `{"type":"content_block_stop","x":"PARSEFAIL-MARKER","index":1`)
		g := newNativeToolGateReader(context.Background(), strings.NewReader(
			ccMsgStartFrame+ccBashStartFrame+bad+
				ccFrame("content_block_stop", `{"type":"content_block_stop","index":1}`)+
				ccDeltaFrame+ccStopFrame), engine, "org-1", "*")
		out, err := io.ReadAll(g)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if strings.Contains(string(out), "bash") || strings.Contains(string(out), "toolu_1") {
			t.Fatalf("the discarded run must release nothing:\n%s", out)
		}
		ccAssertDecodeFailSwallowed(t, out, "PARSEFAIL-MARKER")
	})
}

// TestMessagesNative_ToolPolicySSECRLFTerminators pins the CRLF byte
// style through an ACTIVE gate: terminators survive the splice and
// rewrite paths under a removal shift exactly like the lone-CR stream
// does.
func TestMessagesNative_ToolPolicySSECRLFTerminators(t *testing.T) {
	ccCRLF := func(event, data string) string {
		return "event: " + event + "\r\ndata: " + data + "\r\n\r\n"
	}
	chunks := []string{strings.Join([]string{
		ccCRLF("message_start", `{"type":"message_start","message":{"usage":{"input_tokens":5,"output_tokens":0}}}`),
		ccCRLF("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`),
		ccCRLF("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"ls\"}"}}`),
		ccCRLF("content_block_stop", `{"type":"content_block_stop","index":1}`),
		ccCRLF("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}}}`),
		ccCRLF("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"expr\":\"2+2\"}"}}`),
		ccCRLF("content_block_stop", `{"type":"content_block_stop","index":2}`),
		ccCRLF("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}`),
		ccCRLF("message_stop", `{"type":"message_stop"}`),
	}, "")}
	server := ccRawSSEUpstream(t, chunks)
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	if strings.Contains(body, "bash") || strings.Contains(body, "toolu_1") || strings.Contains(body, `"cmd"`) {
		t.Fatalf("denied tool_use must not reach the CRLF stream:\n%s", body)
	}
	if !strings.Contains(body, `"name":"calculator"`) || !strings.Contains(body, `\"expr\":\"2+2\"`) {
		t.Fatalf("the allowed tool must survive the CRLF stream:\n%s", body)
	}
	if !strings.Contains(body, `"index":1`) {
		t.Fatalf("the calculator must shift to the contiguous index 1:\n%s", body)
	}
	if !strings.Contains(body, "\r\n") {
		t.Fatalf("forwarded frames must keep the CRLF byte style:\n%s", body)
	}
}

// TestMessagesNative_ToolPolicySSEPingMidRun pins the ping contract: a
// ping inside an open allowed run is a keepalive, not a protocol event —
// the hold survives and the run still resolves at its stop with its
// accumulated input intact.
func TestMessagesNative_ToolPolicySSEPingMidRun(t *testing.T) {
	server := ccNativeSSEUpstream(t, []string{
		ccMsgStartFrame,
		ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}}}`),
		ccFrame("ping", `{"type":"ping"}`),
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"expr\":\"2+2\"}"}}`),
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
		ccDeltaFrame, ccStopFrame,
	})
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("shell")}}, time.Minute)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	frames := ccNativeFrames(t, body)
	calc := ccBlockByName(t, frames, "calculator")
	input, _ := calc["content_block"].(map[string]any)
	if input == nil {
		t.Fatalf("the held run must survive the ping:\n%s", body)
	}
	if !strings.Contains(body, `\"expr\":\"2+2\"`) {
		t.Fatalf("the ping must not orphan the hold: the guarded input must release:\n%s", body)
	}
	ccAssertSSEStopReason(t, frames, "tool_use")
	ccAssertSSESingleFinish(t, frames)
}

// TestMessagesNative_ToolPolicySSEPingMidDeny pins the quarantine: a ping
// between a decided denial's delta and its stop cannot bypass the denial —
// the run's remaining frames stay swallowed and the finish repairs.
func TestMessagesNative_ToolPolicySSEPingMidDeny(t *testing.T) {
	server := ccNativeSSEUpstream(t, []string{
		ccMsgStartFrame,
		ccBashStartFrame,
		ccFrame("ping", `{"type":"ping"}`),
		ccBashDeltaFrame, ccBashStopFrame,
		ccDeltaFrame, ccStopFrame,
	})
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	if strings.Contains(body, "bash") || strings.Contains(body, "toolu_1") || strings.Contains(body, `"cmd"`) || strings.Contains(body, "input_json_delta") {
		t.Fatalf("a mid-deny ping must not bypass the denial:\n%s", body)
	}
	frames := ccNativeFrames(t, body)
	ccAssertSSESingleFinish(t, frames)
	if reason := ccStopReasonFromDelta(t, frames); reason != "end_turn" {
		t.Fatalf("an all-denied finish must rewrite to end_turn, got %q", reason)
	}
}

// TestMessagesNative_ToolPolicySSEStartInputGuard pins the start-frame
// args guard through the relay: a tool_use declared with a complete input
// member faces GuardDeclaredArgs at the declaration itself, so the denied
// document never rides the start frame. The deltas that follow are
// benign: were the guard deferred to the stop, the benign accumulation
// would release the denied start document.
func TestMessagesNative_ToolPolicySSEStartInputGuard(t *testing.T) {
	server := ccNativeSSEUpstream(t, []string{
		ccMsgStartFrame,
		ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_9","name":"calculator","input":{"expr":"SECRET-TOKEN-9"}}}`),
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"expr\":\"2+2\"}"}}`),
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
		ccDeltaFrame, ccStopFrame,
	})
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{
		sseArgsDenyRow("calculator", "SECRET-TOKEN"),
	}}, time.Minute)

	body := ccSSEBody(t, gw, ccStreamRequest)
	if strings.Contains(body, "calculator") || strings.Contains(body, "SECRET-TOKEN") || strings.Contains(body, "input_json_delta") {
		t.Fatalf("a guarded start input must drop the run:\n%s", body)
	}
	parsed := ccNativeFrames(t, body)
	ccAssertSSESingleFinish(t, parsed)
	ccAssertSSEStopReason(t, parsed, "end_turn")
}

// TestMessagesNative_ToolGateReaderStartInputGuardRefusesBeforeStop pins
// when the start-frame guard decides: at the declaration, not at the stop.
// A stream cut before any stop still counts the refusal under the
// args-guard bucket, and the same run under no args rule delivers whole.
func TestMessagesNative_ToolGateReaderStartInputGuardRefusesBeforeStop(t *testing.T) {
	start := ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_9","name":"calculator","input":{"expr":"SECRET-TOKEN-9"}}}`)
	delta := ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"expr\":\"2+2\"}"}}`)

	before := ccDeniedValue(nativeLabelArgsGuard)
	g, _ := ccGateWithLog(ccMsgStartFrame+start+delta, sseArgsDenyRow("calculator", "SECRET-TOKEN"))
	out, err := io.ReadAll(g)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if d := ccDeniedValue(nativeLabelArgsGuard) - before; d != 1 {
		t.Fatalf("the start guard must deny before any stop, counted %v under %q", d, nativeLabelArgsGuard)
	}
	for _, marker := range []string{"calculator", "SECRET-TOKEN"} {
		if strings.Contains(string(out), marker) {
			t.Fatalf("the denied start document must not surface (%q found):\n%s", marker, out)
		}
	}

	g, _ = ccGateWithLog(ccMsgStartFrame+start+delta+ccToolStop(0), denyTool("bash"))
	out, err = io.ReadAll(g)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(out), "calculator") || !strings.Contains(string(out), `\"expr\":\"2+2\"`) {
		t.Fatalf("a run with no args rule must deliver whole:\n%s", out)
	}
}

// TestMessagesNative_ToolGateReaderRecheckPerDeclaration pins live
// activation: the gate re-queries the org's response gates on EVERY
// tool_use declaration, so a policy that lands mid-stream (admin CRUD →
// Invalidate) gates the second declaration without a new request.
func TestMessagesNative_ToolGateReaderRecheckPerDeclaration(t *testing.T) {
	loader := &ccMutLoader{}
	engine := toolpolicy.NewEngine(loader, time.Minute)
	src := make(ccChanReader, 4)
	g := newNativeToolGateReader(context.Background(), src, engine, "org-1", "*")

	src <- []byte(ccBashStartFrame)
	first := ccReadGateUntil(t, g, "bash") // no gates: verbatim

	loader.set([]toolpolicy.Policy{denyTool("bash")})
	engine.Invalidate("org-1")

	src <- []byte(ccBashStopFrame) // close the first (allowed) run cleanly
	src <- []byte(ccBashStartFrame)
	src <- []byte(ccDeltaFrame) // the finish must see the delivered first call
	src <- []byte(ccStopFrame)
	out := ccReadGateUntil(t, g, "message_stop")

	if !strings.Contains(first, "bash") {
		t.Fatalf("the ungated declaration must pass verbatim:\n%s", first)
	}
	if strings.Count(out, "bash") != 0 {
		t.Fatalf("the second declaration must gate under the new policy:\nfirst:\n%s\nrest:\n%s", first, out)
	}
	if !strings.Contains(out, "message_stop") {
		t.Fatalf("the stream must close normally:\n%s", out)
	}
	if !strings.Contains(out, `"stop_reason":"tool_use"`) || strings.Contains(out, `"stop_reason":"end_turn"`) {
		t.Fatalf("the pre-activation delivered call must keep the tool loop alive:\n%s", out)
	}
}

// TestMessagesNative_ToolPolicyJSONNamelessStopRepair pins the JSON stop
// repair for dropped nameless declarations: a nameless tool_use fails
// closed and drops, and with nothing left alive the "tool_use" finish
// rewrites to end_turn even though no NAMED denial was counted.
func TestMessagesNative_ToolPolicyJSONNamelessStopRepair(t *testing.T) {
	const reply = `{"id":"msg_7","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"tool_use","id":"toolu_x"}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("shell")}}, time.Minute)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "toolu_x") {
		t.Fatalf("a nameless tool_use must drop:\n%s", rec.Body.String())
	}
	if blocks := ccNativeContentBlocks(t, rec.Body.String()); len(blocks) != 0 {
		t.Fatalf("nothing survives a lone nameless block: %s", rec.Body.String())
	}
	if reason := ccNativeStopReason(t, rec.Body.String()); reason != "end_turn" {
		t.Fatalf("a dropped-declaration finish must rewrite to end_turn, got %q", reason)
	}
}

// TestMessagesNative_ToolPolicySSENamelessStopRepair pins the SSE twin:
// a nameless tool_use run is denied at its declaration (nothing streams)
// and the message_delta stop_reason rewrites to end_turn.
func TestMessagesNative_ToolPolicySSENamelessStopRepair(t *testing.T) {
	server := ccNativeSSEUpstream(t, []string{
		ccMsgStartFrame,
		ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_x"}}`),
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"k\":1}"}}`),
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
		ccDeltaFrame, ccStopFrame,
	})
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("shell")}}, time.Minute)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	if strings.Contains(body, "toolu_x") || strings.Contains(body, "input_json_delta") {
		t.Fatalf("a nameless run must deliver nothing:\n%s", body)
	}
	frames := ccNativeFrames(t, body)
	ccAssertSSESingleFinish(t, frames)
	if reason := ccStopReasonFromDelta(t, frames); reason != "end_turn" {
		t.Fatalf("a dropped-declaration finish must rewrite to end_turn, got %q", reason)
	}
}

// ---- discard visibility and bounded-hold caps ----

// ccLogCapture records every record its logger emits as level, message
// and string attributes.
type ccLogCapture struct {
	mu   sync.Mutex
	recs []ccLogLine
}

// ccLogLine is one captured log record.
type ccLogLine struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

func (c *ccLogCapture) Enabled(context.Context, slog.Level) bool { return true }

func (c *ccLogCapture) Handle(_ context.Context, r slog.Record) error {
	line := ccLogLine{level: r.Level, msg: r.Message, attrs: map[string]string{}}
	r.Attrs(func(a slog.Attr) bool {
		line.attrs[a.Key] = a.Value.String()
		return true
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recs = append(c.recs, line)
	return nil
}

func (c *ccLogCapture) WithAttrs([]slog.Attr) slog.Handler { return c }

func (c *ccLogCapture) WithGroup(string) slog.Handler { return c }

// ccLogger builds a logger whose records land in the returned capture.
func ccLogger() (*slog.Logger, *ccLogCapture) {
	capture := &ccLogCapture{}
	return slog.New(capture), capture
}

// lines returns the captured lines carrying msg.
func (c *ccLogCapture) lines(msg string) []ccLogLine {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []ccLogLine
	for _, line := range c.recs {
		if line.msg == msg {
			out = append(out, line)
		}
	}
	return out
}

// ccDiscardReasons lists every native hold discard reason, so the summed
// counter below moves on any discard.
var ccDiscardReasons = []nativeDiscardReason{
	nativeDiscardArgsBytes, nativeDiscardFrameCount, nativeDiscardFrameBytes, nativeDiscardMalformed,
	nativeDiscardOverlapping, nativeDiscardDeltaType, nativeDiscardFinishInRun, nativeDiscardTerminalInRun,
}

// ccDiscardCount sums the silent-failure counters over every discard reason.
func ccDiscardCount() float64 {
	var total float64
	for _, reason := range ccDiscardReasons {
		total += ccDiscardValue(reason)
	}
	return total
}

// ccDiscardValue reads one discard reason's silent-failure counter.
func ccDiscardValue(reason nativeDiscardReason) float64 {
	return testutil.ToFloat64(metrics.SilentFailuresTotal.WithLabelValues(nativeDiscardPlace, string(reason)))
}

// ccAssertDiscardReported pins the visibility contract of one discard: a
// single Warn naming the reason and the held tool, and exactly one
// silent-failure increment under that reason (and under no other).
// metrics.SilentFailure panics on an unregistered pair, so a discard
// that reaches this assertion has already proved the registry entry.
func ccAssertDiscardReported(t *testing.T, logs *ccLogCapture, tool string, reason nativeDiscardReason, totalDelta, reasonDelta float64) {
	t.Helper()
	warns := logs.lines("native tool gate discarded a held tool_use")
	if len(warns) != 1 || warns[0].level != slog.LevelWarn {
		t.Fatalf("exactly one Warn must report the discarded hold, got %d line(s)", len(warns))
	}
	if warns[0].attrs["reason"] != string(reason) || warns[0].attrs["tool"] != tool {
		t.Fatalf("the discard Warn must name tool %q and reason %q, got %+v", tool, reason, warns[0].attrs)
	}
	if reasonDelta != 1 || totalDelta != 1 {
		t.Fatalf("the discard must count exactly once under %q (reason delta %v, all-reason delta %v)", reason, reasonDelta, totalDelta)
	}
}

// ccAssertNoDiscard pins the negative control of a delivered run: no
// discard Warn and no silent-failure increment.
func ccAssertNoDiscard(t *testing.T, logs *ccLogCapture, delta float64) {
	t.Helper()
	if n := len(logs.lines("native tool gate discarded a held tool_use")); n != 0 || delta != 0 {
		t.Fatalf("a delivered run must not report a discard: %d Warn line(s), counter delta %v", n, delta)
	}
}

// TestMessagesNative_ToolGateReaderHoldCaps pins the bounded hold: an
// allowed run whose accumulation crosses a cap discards fail-closed —
// nothing of the run releases and the gateway never buffers it without
// limit — and the discard is reported (one Warn, one silent-failure
// count).
func TestMessagesNative_ToolGateReaderHoldCaps(t *testing.T) {
	ccCalcDelta := func(partial string) string {
		return ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"`+partial+`"}}`)
	}
	ccStream := func(deltas []string) string {
		frames := []string{
			ccMsgStartFrame,
			ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}}}`),
		}
		frames = append(frames, deltas...)
		frames = append(frames,
			ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
			ccDeltaFrame, ccStopFrame,
		)
		return strings.Join(frames, "")
	}
	engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("shell")}}, time.Minute)

	t.Run("holdAccepts cap boundaries", func(t *testing.T) {
		// The real constants at their exact edges: a frame landing on a cap
		// is accepted, the next one past it is rejected and names the cap.
		// The frame count is pinned here and not through a stream: 256 Ki
		// frames is far beyond what the 16 MiB buffered-bytes cap lets any
		// parseable run reach, so no wire input can trip it on its own.
		hold := func(frames, frameBytes, argsBytes int) *nativeToolRun {
			run := &nativeToolRun{frames: make([][]byte, frames), framesLen: frameBytes}
			run.args.WriteString(strings.Repeat("a", argsBytes))
			return run
		}
		cases := []struct {
			name      string
			run       *nativeToolRun
			argsNext  int
			frameNext int
			wantOK    bool
			wantTrip  nativeDiscardReason
		}{
			{"args bytes on the cap", hold(0, 0, nativeHoldMaxArgsBytes-1), 1, 0, true, ""},
			{"args bytes past the cap", hold(0, 0, nativeHoldMaxArgsBytes-1), 2, 0, false, nativeDiscardArgsBytes},
			{"frame bytes on the cap", hold(0, nativeHoldMaxFramesBytes-1, 0), 0, 1, true, ""},
			{"frame bytes past the cap", hold(0, nativeHoldMaxFramesBytes-1, 0), 0, 2, false, nativeDiscardFrameBytes},
			{"frame count under the cap", hold(nativeHoldMaxFrames-1, 0, 0), 0, 0, true, ""},
			{"frame count on the cap", hold(nativeHoldMaxFrames, 0, 0), 0, 0, false, nativeDiscardFrameCount},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				g := &nativeToolGateReader{hold: tc.run, holdMaxFrames: nativeHoldMaxFrames}
				if ok, trip := g.holdAccepts(tc.argsNext, tc.frameNext); ok != tc.wantOK || trip != tc.wantTrip {
					t.Fatalf("holdAccepts(args+%d, frame+%d) = (%v, %q), want (%v, %q)",
						tc.argsNext, tc.frameNext, ok, trip, tc.wantOK, tc.wantTrip)
				}
			})
		}
	})

	t.Run("args bytes cap", func(t *testing.T) {
		big := strings.Repeat("a", 5<<20) // two of these cross the 8 MiB args cap
		ccHoldCapRun(t, engine, nativeDiscardArgsBytes, ccStream([]string{ccCalcDelta(big), ccCalcDelta(big)}))
	})

	t.Run("frame bytes cap", func(t *testing.T) {
		// ~100 KiB of padding per delta with ~10-byte args fragments:
		// the buffered frame bytes alone cross the 16 MiB frames cap
		// while total args stay far under the 8 MiB args cap and the
		// frame count under its own cap — only the frames dimension
		// trips.
		pad := strings.Repeat("p", 100<<10)
		deltas := make([]string, 0, 200)
		for i := 0; i < 200; i++ {
			deltas = append(deltas, ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"z":"`+pad+`","delta":{"type":"input_json_delta","partial_json":"{\"n\":`+strconv.Itoa(i)+`}"}}`))
		}
		ccHoldCapRun(t, engine, nativeDiscardFrameBytes, ccStream(deltas))
	})
}

// ccHoldCapRun streams a capped-run body through a fresh gate and pins
// the fail-closed contract every bounded-hold cap shares: nothing of the
// held run may release, the finish must rewrite to end_turn (a cap
// discard is a removal), and the discard must be reported under reason.
func ccHoldCapRun(t *testing.T, engine *toolpolicy.Engine, reason nativeDiscardReason, body string) {
	t.Helper()
	log, logs := ccLogger()
	beforeTotal, beforeReason := ccDiscardCount(), ccDiscardValue(reason)
	g := newNativeToolGateReader(context.Background(), strings.NewReader(body), engine, "org-1", "*")
	g.log = log
	out, err := io.ReadAll(g)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(out), "calculator") || strings.Contains(string(out), "input_json_delta") {
		t.Fatalf("a run over a bounded-hold cap must release nothing:\n%s", out)
	}
	if !strings.Contains(string(out), `"stop_reason":"end_turn"`) {
		t.Fatalf("a cap discard must count as a removal and rewrite the finish:\n%s", out)
	}
	ccAssertDiscardReported(t, logs, "calculator", reason, ccDiscardCount()-beforeTotal, ccDiscardValue(reason)-beforeReason)
}

// TestMessagesNative_ToolPolicySSERewritePreservesEnvelope pins the
// surgical rewrite: a shifted or repaired frame keeps its envelope record
// lines (id:, retry:) byte-verbatim and its unknown members' number
// precision exact — a map[string]any round-trip would corrupt
// 9007199254740993 into 9007199254740992.
func TestMessagesNative_ToolPolicySSERewritePreservesEnvelope(t *testing.T) {
	t.Run("shift rewrite", func(t *testing.T) {
		server := ccNativeSSEUpstream(t, []string{
			ccMsgStartFrame,
			ccBashStartFrame, ccBashDeltaFrame, ccBashStopFrame,
			"id: evt_2\nretry: 100\n" + ccFrame("content_block_start", `{"type":"content_block_start","index":2,"big":9007199254740993,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}}}`),
			ccCalcDeltaFrame,
			ccFrame("content_block_stop", `{"type":"content_block_stop","index":2}`),
			ccDeltaFrame, ccStopFrame,
		})
		defer server.Close()

		gw := nativeMessagesGateway(t, server.URL)
		gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

		body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
		for _, want := range []string{"9007199254740993", `"index":1`, "id: evt_2", "retry: 100", `\"expr\":\"2+2\"`} {
			if !strings.Contains(body, want) {
				t.Fatalf("the shifted frame must keep %s verbatim:\n%s", want, body)
			}
		}
		if strings.Contains(body, "9007199254740992") {
			t.Fatalf("the rewrite must not lose integer precision:\n%s", body)
		}
		ccAssertSSEStopReason(t, ccNativeFrames(t, body), "tool_use")
	})

	t.Run("stop rewrite", func(t *testing.T) {
		server := ccNativeSSEUpstream(t, []string{
			ccMsgStartFrame,
			ccBashStartFrame, ccBashDeltaFrame, ccBashStopFrame,
			"id: evt_9\nretry: 5\n" + ccFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9007199254740993}}`),
			ccStopFrame,
		})
		defer server.Close()

		gw := nativeMessagesGateway(t, server.URL)
		gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

		body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
		for _, want := range []string{"9007199254740993", `"stop_reason":"end_turn"`, "id: evt_9", "retry: 5"} {
			if !strings.Contains(body, want) {
				t.Fatalf("the repaired finish must keep %s verbatim:\n%s", want, body)
			}
		}
		if strings.Contains(body, "9007199254740992") {
			t.Fatalf("the rewrite must not lose integer precision:\n%s", body)
		}
	})
}

// TestMessagesNative_ToolPolicySSEArgsFragmentOracle pins the fragment
// oracle: the deny_regex runs over the CONCATENATION of partial_json
// deltas, so a secret split across fragments (invisible to any single
// frame) still denies the run.
func TestMessagesNative_ToolPolicySSEArgsFragmentOracle(t *testing.T) {
	server := ccNativeSSEUpstream(t, []string{
		ccMsgStartFrame,
		ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_9","name":"calculator","input":{}}}`),
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"expr\":\"SUPERSE"}}`),
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"CRET"}}`),
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"FRAG + 1\"}"}}`),
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
		ccDeltaFrame, ccStopFrame,
	})
	defer server.Close()

	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{
		sseArgsDenyRow("calculator", "SUPERSECRETFRAG"),
	}}, time.Minute)

	body := ccSSEBody(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`)
	for _, marker := range []string{"SUPERSE", "CRET", "FRAG + 1", "calculator", "input_json_delta"} {
		if strings.Contains(body, marker) {
			t.Fatalf("the fragment-denied run must not reach the stream (%q found):\n%s", marker, body)
		}
	}
	frames := ccNativeFrames(t, body)
	ccAssertSSESingleFinish(t, frames)
	if reason := ccStopReasonFromDelta(t, frames); reason != "end_turn" {
		t.Fatalf("an all-denied finish must rewrite to end_turn, got %q", reason)
	}
}

// TestMessagesNative_ToolGateReaderSubjectAddressing pins the subject
// boundary on the stream gate: one engine, one org — the deny row scoped
// to subject "agent-a" gates that agent's run while another agent's
// identical run survives untouched.
func TestMessagesNative_ToolGateReaderSubjectAddressing(t *testing.T) {
	engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{{
		OrgID: "org-1", Name: "deny-bash-agent-a", Subject: "agent-a", Tool: "bash", Action: toolpolicy.ActionDeny, Enabled: true,
	}}}, time.Minute)

	scoped := newNativeToolGateReader(context.Background(),
		strings.NewReader(ccBashStartFrame+ccBashStopFrame), engine, "org-1", "agent-a")
	out, err := io.ReadAll(scoped)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(out), "bash") || strings.Contains(string(out), "toolu_1") {
		t.Fatalf("agent-a's deny row must drop the run:\n%s", out)
	}

	other := newNativeToolGateReader(context.Background(),
		strings.NewReader(ccBashStartFrame+ccBashStopFrame), engine, "org-1", "agent-b")
	out, err = io.ReadAll(other)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(out), "bash") || !strings.Contains(string(out), "toolu_1") {
		t.Fatalf("agent-b has no matching row and must see the run verbatim:\n%s", out)
	}
}

// ---- token-granular tool input ----

// ccFineGrainedFrames renders one Claude Code Write call whose input
// arrives in n token-granular input_json_delta frames at wire index. It
// returns the frames (the start plus every delta) and the arguments
// document they carry: the document is cut into n consecutive fragments,
// so concatenating every delivered partial_json must rebuild it exactly.
func ccFineGrainedFrames(t *testing.T, index, n int) (frames []string, args string) {
	t.Helper()
	ccJSON := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("encode frame payload: %v", err)
		}
		return string(b)
	}
	var file strings.Builder
	for i := 0; i < 225; i++ {
		fmt.Fprintf(&file, "line %04d: the quick brown fox jumps over the lazy dog 0123456789\n", i)
	}
	args = ccJSON(map[string]string{"file_path": "/tmp/cc-fine-grained.txt", "content": file.String()})
	start := ccJSON(map[string]any{
		"type": "content_block_start", "index": index,
		"content_block": map[string]any{"type": "tool_use", "id": "toolu_write", "name": "Write", "input": map[string]string{}},
	})
	frames = append(frames, "event: content_block_start\ndata: "+start+"\n\n")
	for i := 0; i < n; i++ {
		payload := ccJSON(map[string]any{
			"type": "content_block_delta", "index": index,
			"delta": map[string]string{"type": "input_json_delta", "partial_json": args[i*len(args)/n : (i+1)*len(args)/n]},
		})
		frames = append(frames, "event: content_block_delta\ndata: "+payload+"\n\n")
	}
	return frames, args
}

// ccFineGrainedStream assembles the full upstream stream: message_start,
// the prefix (none, or a call the policy denies before the Write), the
// Write frames, their content_block_stop at wire index, the tool_use
// finish and the terminal.
func ccFineGrainedStream(prefix, write []string, index int) []string {
	stop := ccFrame("content_block_stop", `{"type":"content_block_stop","index":`+strconv.Itoa(index)+`}`)
	stream := append([]string{ccMsgStartFrame}, prefix...)
	stream = append(stream, write...)
	return append(stream, stop, ccDeltaFrame, ccStopFrame)
}

// ccDeniedRMFrames is an rm call declared before the Write. It is
// unrelated to the Write's own name; it is what the active denyTool("rm")
// policy removes, which shifts the Write one content index down.
func ccDeniedRMFrames() []string {
	return []string{
		ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_rm","name":"rm","input":{}}}`),
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"rm -rf /tmp/cc-demo\"}"}}`),
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
	}
}

// ccFineGrainedGateway builds the streaming gateway for the fine-grained
// controls: the unrelated denyTool("rm") row keeps the gate active — it
// holds every allowed run — and the gateway log is captured.
func ccFineGrainedGateway(t *testing.T, upstreamURL string) (*gateway, *ccLogCapture) {
	t.Helper()
	gw := nativeMessagesGateway(t, upstreamURL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("rm")}}, time.Minute)
	log, logs := ccLogger()
	gw.log = log
	return gw, logs
}

// ccRebuiltPartial concatenates the input_json_delta fragments delivered
// for the content block at index, returning the rebuilt document and the
// fragment count.
func ccRebuiltPartial(frames []map[string]any, index float64) (string, int) {
	var rebuilt strings.Builder
	n := 0
	for _, f := range frames {
		delta, _ := f["delta"].(map[string]any)
		if f["type"] != "content_block_delta" || f["index"] != index || delta["type"] != "input_json_delta" {
			continue
		}
		fragment, _ := delta["partial_json"].(string)
		rebuilt.WriteString(fragment)
		n++
	}
	return rebuilt.String(), n
}

// ccAssertFineGrainedDelivered pins the delivered Write: all n deltas
// arrive for the content block at wantIndex and rebuild the arguments
// document exactly, the block streams at wantIndex, and the finish stays
// tool_use — the call survived, so the client tool loop stays alive.
func ccAssertFineGrainedDelivered(t *testing.T, body, args string, deltas int, wantIndex float64) {
	t.Helper()
	frames := ccNativeFrames(t, body)
	rebuilt, n := ccRebuiltPartial(frames, wantIndex)
	if n != deltas || rebuilt != args {
		t.Fatalf("the Write must arrive in all %d deltas and rebuild its arguments exactly: got %d deltas, %d of %d argument bytes",
			deltas, n, len(rebuilt), len(args))
	}
	if got := ccBlockByName(t, frames, "Write")["index"]; got != wantIndex {
		t.Fatalf("the Write block must stream at content index %v, got %v", wantIndex, got)
	}
	if reason := ccStopReasonFromDelta(t, frames); reason != "tool_use" {
		t.Fatalf("a delivered call keeps the tool loop alive (tool_use), got %q", reason)
	}
}

// TestMessagesNative_ToolPolicySSEFineGrainedToolInputDelivered pins the
// hold against real tool input: Anthropic streams tool input
// token-granular, so a legitimate Claude Code Write arrives as thousands
// of tiny input_json_delta frames. Under an active deny policy the
// allowed run is held frame by frame and must be delivered whole and
// intact however many deltas it takes — byte-identically when nothing was
// removed, and at its shifted index after a denied call — with no discard
// reported.
func TestMessagesNative_ToolPolicySSEFineGrainedToolInputDelivered(t *testing.T) {
	const deltas = 6000 // ~15 KiB of arguments in token-sized fragments
	const request = `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`

	t.Run("unrelated deny row keeps byte identity", func(t *testing.T) {
		write, args := ccFineGrainedFrames(t, 0, deltas)
		stream := ccFineGrainedStream(nil, write, 0)
		server := ccNativeSSEUpstream(t, stream)
		defer server.Close()
		gw, logs := ccFineGrainedGateway(t, server.URL)
		before := ccDiscardCount()

		body := ccSSEBody(t, gw, request)

		if want := strings.Join(stream, ""); len(body) != len(want) || body != want {
			t.Fatalf("a %d-delta allowed Write must stream byte-identically under an unrelated deny row: got %d bytes, want %d; Write present: %v",
				deltas, len(body), len(want), strings.Contains(body, `"name":"Write"`))
		}
		ccAssertFineGrainedDelivered(t, body, args, deltas, 0)
		ccAssertNoDiscard(t, logs, ccDiscardCount()-before)
	})

	t.Run("delivered after a denied call", func(t *testing.T) {
		write, args := ccFineGrainedFrames(t, 1, deltas) // the Write follows the denied rm at wire index 1
		server := ccNativeSSEUpstream(t, ccFineGrainedStream(ccDeniedRMFrames(), write, 1))
		defer server.Close()
		gw, logs := ccFineGrainedGateway(t, server.URL)
		before := ccDiscardCount()

		body := ccSSEBody(t, gw, request)

		if strings.Contains(body, "toolu_rm") || strings.Contains(body, `"name":"rm"`) || strings.Contains(body, "rm -rf") {
			t.Fatalf("the denied rm call must not reach the stream")
		}
		ccAssertFineGrainedDelivered(t, body, args, deltas, 0) // the removal shifts the Write to index 0
		ccAssertNoDiscard(t, logs, ccDiscardCount()-before)
	})
}

// ---- JSON surface: fail closed on a filter re-encode failure ----

// ccRemarshalFailureMsg is the gate's Error line when a removal could not
// be re-encoded.
const ccRemarshalFailureMsg = "native tool policy filter could not re-encode the gated reply; withholding it"

// ccFailNativeRemarshal makes the JSON tool gate's re-encode fail for the
// rest of the test: json.Marshal cannot fail on members it just decoded,
// so the fail-closed exit has no wire input that reaches it.
func ccFailNativeRemarshal(t *testing.T) {
	t.Helper()
	nativeJSONMarshal = func(any) ([]byte, error) { return nil, errors.New("injected re-encode failure") }
	t.Cleanup(func() { nativeJSONMarshal = json.Marshal })
}

// ccPostNativeJSON serves reply from a mock upstream and posts one
// buffered native request through a gateway carrying the tool policies;
// the gateway log is captured.
func ccPostNativeJSON(t *testing.T, reply string, policies ...toolpolicy.Policy) (*httptest.ResponseRecorder, *ccLogCapture) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(server.Close)
	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: policies}, time.Minute)
	log, logs := ccLogger()
	gw.log = log
	return postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}]}`), logs
}

// ccAssertNativeWithheld pins the fail-closed reply: the policy-deny
// envelope (400, policyDenyErrorCode), none of the removed block's
// markers, and a request.failed ledger terminal.
func ccAssertNativeWithheld(t *testing.T, rec *httptest.ResponseRecorder, ev *eventpub.Event, markers ...string) {
	t.Helper()
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), policyDenyErrorCode) {
		t.Fatalf("a withheld reply must answer 400 %s, got %d %s", policyDenyErrorCode, rec.Code, rec.Body.String())
	}
	for _, marker := range markers {
		if strings.Contains(rec.Body.String(), marker) {
			t.Fatalf("the removed block must not ride the filter failure out: %s", rec.Body.String())
		}
	}
	if ev == nil || ev.EventType != "request.failed" {
		t.Fatalf("a withheld reply must close as request.failed in the ledger, got %+v", ev)
	}
}

// ccAssertRemarshalFailureLogged pins the Error line that explains a
// withheld reply: the denied tool names and the cause.
func ccAssertRemarshalFailureLogged(t *testing.T, logs *ccLogCapture, tools string) {
	t.Helper()
	lines := logs.lines(ccRemarshalFailureMsg)
	if len(lines) != 1 || lines[0].level != slog.LevelError {
		t.Fatalf("exactly one Error must report the withheld reply, got %d line(s)", len(lines))
	}
	if lines[0].attrs["tools"] != tools || !strings.Contains(lines[0].attrs["error"], "injected re-encode failure") {
		t.Fatalf("the Error must name the denied tools %q and the cause, got %+v", tools, lines[0].attrs)
	}
}

// TestMessagesNative_ToolPolicyJSONFilterFailsClosed pins the rule: once
// the filter removed a block, a re-encode failure must never release the
// original body — it still carries the removed block. The response fails
// closed with the policy-deny envelope and the ledger records a failed
// request. With nothing removed the gate never re-encodes, so the same
// failure leaves the byte-identical reply untouched.
func TestMessagesNative_ToolPolicyJSONFilterFailsClosed(t *testing.T) {
	ccFailNativeRemarshal(t)
	terminal, _ := ccCaptureNativeLedger(t)

	t.Run("denied block", func(t *testing.T) {
		const reply = `{"id":"msg_f1","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"text","text":"working"},{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"ls"}}],"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":4}}`
		rec, logs := ccPostNativeJSON(t, reply, denyTool("bash"))
		ccAssertNativeWithheld(t, rec, terminal(), "bash", "toolu_1")
		ccAssertRemarshalFailureLogged(t, logs, "bash")
	})

	t.Run("dropped nameless block", func(t *testing.T) {
		// No NAMED denial here, yet a block was removed: the original body
		// would release the ambiguous executable declaration.
		const reply = `{"id":"msg_f3","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"tool_use","id":"toolu_x"}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`
		rec, logs := ccPostNativeJSON(t, reply, denyTool("shell"))
		ccAssertNativeWithheld(t, rec, terminal(), "toolu_x")
		ccAssertRemarshalFailureLogged(t, logs, "")
	})

	t.Run("nothing removed", func(t *testing.T) {
		const reply = `{"id":"msg_f2","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"tool_use","id":"toolu_9","name":"calculator","input":{"expr":"2+2"}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`
		rec, logs := ccPostNativeJSON(t, reply, denyTool("bash"))
		if rec.Code != http.StatusOK || rec.Body.String() != reply {
			t.Fatalf("with nothing removed the gate never re-encodes: %d %s", rec.Code, rec.Body.String())
		}
		if n := len(logs.lines(ccRemarshalFailureMsg)); n != 0 {
			t.Fatalf("an untouched reply must not report a withheld reply: %d line(s)", n)
		}
		if ev := terminal(); ev == nil || ev.EventType != "request.completed" {
			t.Fatalf("an untouched reply completes normally in the ledger, got %+v", ev)
		}
	})
}
