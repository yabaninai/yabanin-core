package cli

// Fail-closed regressions of the native tool gate: the buffered JSON
// surface fails closed on a reply it cannot decode, a held tool_use run
// never reaches the client when the idle watchdog or the stream end
// resolves it, the SSE rewrites keep parity with the JSON surface, and
// the gate's telemetry and buffers stay bounded.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

const (
	ccUndecodableMsg = "native tool policy gate could not decode the upstream reply; withholding it"
	ccStreamRequest  = `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}],"stream":true}`
)

// ccHeldBashStart/ccHeldBashDelta are a bash tool_use run an unrelated deny row
// leaves allowed: the gate holds it for the stop-time args guard.
var (
	ccHeldBashStart = ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`)
	ccHeldBashDelta = ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"rm -rf /tmp/cc-held\"}"}}`)
)

// ccToolUseReply wraps content blocks in a native message with a tool_use finish.
func ccToolUseReply(blocks string) string {
	return `{"id":"msg_held","type":"message","role":"assistant","model":"claude-upstream","content":[` + blocks + `],"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":4}}`
}

// ccStallingUpstream serves frames, then holds the request open until
// stall passes or the gateway drops its connection: only the idle
// watchdog can end the client stream.
func ccStallingUpstream(t *testing.T, frames []string, stall time.Duration) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		for _, f := range frames {
			_, _ = io.WriteString(w, f)
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(stall):
		}
	}))
}

// ccAssertHeldRunFailedClosed pins a stream that ended inside a held
// bash run: nothing of the run reaches the client, the stream carries
// exactly one terminal (the relay's error, never a fabricated
// message_stop), the ledger settles once on the partial usage, and the
// discard is reported under reason.
func ccAssertHeldRunFailedClosed(t *testing.T, body string, logs *ccLogCapture, reason nativeDiscardReason, totalDelta, reasonDelta float64) {
	t.Helper()
	for _, marker := range []string{"bash", "toolu_1", `"cmd"`, "input_json_delta"} {
		if strings.Contains(body, marker) {
			t.Fatalf("the held run must not reach the client (%q found):\n%s", marker, body)
		}
	}
	frames := ccNativeFrames(t, body)
	if n := ccCountType(frames, "message_stop") + ccCountType(frames, "error"); n != 1 {
		t.Fatalf("exactly one terminal expected, got %d:\n%s", n, body)
	}
	if ccCountType(frames, "error") != 1 {
		t.Fatalf("the ended stream must close with the single error terminal:\n%s", body)
	}
	ccAssertDiscardReported(t, logs, "bash", reason, totalDelta, reasonDelta)
}

// ccAssertUndecodableLogged pins the Error line that explains a withheld
// undecodable reply: exactly one, naming the member that failed to decode.
func ccAssertUndecodableLogged(t *testing.T, logs *ccLogCapture, member string) {
	t.Helper()
	lines := logs.lines(ccUndecodableMsg)
	if len(lines) != 1 || lines[0].level != slog.LevelError {
		t.Fatalf("exactly one Error must report the withheld undecodable reply, got %d line(s)", len(lines))
	}
	if !strings.Contains(lines[0].attrs["error"], member) {
		t.Fatalf("the Error must name the undecodable member %q, got %+v", member, lines[0].attrs)
	}
}

// ccAssertNativeFailedLedger pins the ledger terminal of a withheld
// buffered reply: request.failed on status, carrying text.
func ccAssertNativeFailedLedger(t *testing.T, ev *eventpub.Event, status int, text string) {
	t.Helper()
	if ev == nil || ev.EventType != "request.failed" || ev.StatusCode != int64(status) || !strings.Contains(ev.Error, text) {
		t.Fatalf("a withheld reply must close as request.failed on %d naming %q, got %+v", status, text, ev)
	}
}

// ccAssertNativeUpstreamFailure pins the reply to an upstream 2xx body that
// is not a decodable message: 502 api_error, not safe to retry, a message
// naming the undecodable member, neither the policy-block wording nor any
// upstream bytes, and a request.failed ledger terminal on the 502.
func ccAssertNativeUpstreamFailure(t *testing.T, rec *httptest.ResponseRecorder, ev *eventpub.Event, member string, markers ...string) {
	t.Helper()
	body := rec.Body.String()
	if rec.Code != http.StatusBadGateway || errorType(t, rec) != "api_error" || rec.Header().Get("X-Should-Retry") != "false" {
		t.Fatalf("an undecodable upstream reply must answer 502 api_error, not safe to retry: %d %s", rec.Code, body)
	}
	const undecodable = "upstream response undecodable"
	if !strings.Contains(body, undecodable+" ("+member+")") {
		t.Fatalf("the reply must name the undecodable member %q: %s", member, body)
	}
	if strings.Contains(body, "organization policy") || strings.Contains(body, policyDenyErrorCode) {
		t.Fatalf("an upstream decode failure must not read as a policy block: %s", body)
	}
	for _, marker := range markers {
		if strings.Contains(body, marker) {
			t.Fatalf("no upstream byte may ride the failure out (%q found): %s", marker, body)
		}
	}
	ccAssertNativeFailedLedger(t, ev, http.StatusBadGateway, undecodable)
}

// TestMessagesNative_ToolPolicyJSONUndecodableFailsClosed pins the
// buffered fail-closed rule and its error class: under an active policy a
// reply the gate cannot decode is withheld — never passed through, because
// no deny row can be proven absent from bytes the policy never read — and
// it is answered as an UPSTREAM failure, because the organization's policy
// never saw a message it could refuse.
func TestMessagesNative_ToolPolicyJSONUndecodableFailsClosed(t *testing.T) {
	terminal, _ := ccCaptureNativeLedger(t)
	cases := []struct {
		name    string
		reply   string
		member  string
		markers []string
	}{
		{"truncated body carrying a denied tool", `{"id":"msg_u1","type":"message","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"ls"}}`, "message envelope", []string{"toolu_1"}},
		{"html from a broken proxy", `<html><body><h1>502 Bad Gateway</h1></body></html>`, "message envelope", []string{"Bad Gateway"}},
		{"content is one object, not an array", `{"id":"msg_u2","type":"message","content":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"ls"}},"stop_reason":"tool_use"}`, "content", []string{"toolu_1"}},
		{"tool_use name is not a string", ccToolUseReply(`{"type":"tool_use","id":"toolu_1","name":123,"input":{"cmd":"ls"}}`), "content block", []string{"toolu_1"}},
		{"content member is not an object", ccToolUseReply(`"just a string"`), "content block", []string{"just a string"}},
		{"null body", `null`, "message envelope", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, logs := ccPostNativeJSON(t, tc.reply, denyTool("bash"))
			ccAssertNativeUpstreamFailure(t, rec, terminal(), tc.member, tc.markers...)
			ccAssertUndecodableLogged(t, logs, tc.member)
		})
	}

	t.Run("message without content passes", func(t *testing.T) {
		const reply = `{"id":"msg_u3","type":"message","content":[],"stop_reason":"end_turn"}`
		rec, logs := ccPostNativeJSON(t, reply, denyTool("bash"))
		if rec.Code != http.StatusOK || rec.Body.String() != reply {
			t.Fatalf("a decodable message without blocks keeps byte identity: %d %s", rec.Code, rec.Body.String())
		}
		if n := len(logs.lines(ccUndecodableMsg)); n != 0 {
			t.Fatalf("a decodable reply must not report a withheld reply: %d line(s)", n)
		}
		if ev := terminal(); ev == nil || ev.EventType != "request.completed" {
			t.Fatalf("a decodable reply completes normally in the ledger, got %+v", ev)
		}
	})

	t.Run("org without gates keeps the passthrough", func(t *testing.T) {
		rec, _ := ccPostNativeJSON(t, `{"id":"msg_u4","type":"message","content":[{"type":"text"`)
		if rec.Code != http.StatusOK {
			t.Fatalf("without policy gates the gate never inspects the reply: %d %s", rec.Code, rec.Body.String())
		}
	})
}

// TestMessagesNative_ToolPolicyJSONContentMemberShapes pins the content
// member's shapes under one active gate: a missing or null content carries
// no block and passes byte-identically with 200, while a content that is
// one object is not a message the gate can read and is answered 502 with
// the Anthropic error envelope naming the member.
func TestMessagesNative_ToolPolicyJSONContentMemberShapes(t *testing.T) {
	const head, tail = `{"id":"msg_c1","type":"message","role":"assistant","model":"claude-upstream",`, `"stop_reason":"end_turn"}`
	const undecodable = `{"type":"error","error":{"type":"api_error","message":"upstream response undecodable (content)"}}`
	cases := []struct {
		name, content string
		status        int
		want          string
	}{
		{"missing content passes", ``, http.StatusOK, ""},
		{"null content passes", `"content":null,`, http.StatusOK, ""},
		{"object content is undecodable", `"content":{},`, http.StatusBadGateway, undecodable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply := head + tc.content + tail
			want := tc.want
			if want == "" {
				want = reply
			}
			rec, _ := ccPostNativeJSON(t, reply, denyTool("bash"))
			if rec.Code != tc.status || rec.Body.String() != want {
				t.Fatalf("want %d %q, got %d %q", tc.status, want, rec.Code, rec.Body.String())
			}
		})
	}
}

// TestMessagesNative_ToolPolicySSEIdleTimeoutHeldRunFailsClosed pins the
// idle-watchdog path: the watchdog cancels the upstream read while the
// client is still attached, so a tool_use run held for the args guard
// must be discarded fail-closed — never released unguarded, truncated or
// as the bare "{ }" start placeholder — and the discard must be reported.
func TestMessagesNative_ToolPolicySSEIdleTimeoutHeldRunFailsClosed(t *testing.T) {
	cases := []struct {
		name string
		held []string
	}{
		{"partial input held", []string{ccHeldBashStart, ccHeldBashDelta}},
		{"only the start placeholder held", []string{ccHeldBashStart}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := ccStallingUpstream(t, append([]string{ccMsgStartFrame}, tc.held...), 2*time.Second)
			defer server.Close()
			gw, logs := ccFineGrainedGateway(t, server.URL)
			gw.streamIdleTimeout = 80 * time.Millisecond
			before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardTerminalInRun)
			terminal, events := ccCaptureNativeLedger(t)

			started := time.Now()
			body := ccSSEBody(t, gw, ccStreamRequest)
			if took := time.Since(started); took > time.Second {
				t.Fatalf("the idle watchdog did not cut the stalled upstream (took %v):\n%s", took, body)
			}
			ccAssertHeldRunFailedClosed(t, body, logs, nativeDiscardTerminalInRun,
				ccDiscardCount()-before, ccDiscardValue(nativeDiscardTerminalInRun)-beforeReason)
			ccAssertNativeLedger(t, terminal(), events(), 5, 0)
		})
	}
}

// TestMessagesNative_ToolPolicySSEStreamEndInsideHeldRunReported pins the
// EOF telemetry: a stream that ends inside a held run (clean end or cut)
// discards the run fail-closed AND reports it — a dropped tool call is
// never silent.
func TestMessagesNative_ToolPolicySSEStreamEndInsideHeldRunReported(t *testing.T) {
	stream := ccMsgStartFrame + ccHeldBashStart + ccHeldBashDelta
	cases := []struct {
		name   string
		chunks []string
	}{
		{"clean end", []string{stream}},
		{"cut inside the next line", []string{stream + "event: content_block_stop\nda"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := ccRawSSEUpstream(t, tc.chunks)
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
}

// TestMessagesNative_ToolPolicySSEHoldCapTerminalParity pins the terminal
// parity when a bounded-hold cap discards a run inside the full relay:
// exactly one finish and one message_stop, the end_turn repair, the
// original usage billed once, and one reported discard under the cap.
func TestMessagesNative_ToolPolicySSEHoldCapTerminalParity(t *testing.T) {
	big := strings.Repeat("a", 5<<20) // two of these cross the 8 MiB args cap
	ccCalcDelta := ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"`+big+`"}}`)
	server := ccNativeSSEUpstream(t, []string{
		ccMsgStartFrame,
		ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}}}`),
		ccCalcDelta, ccCalcDelta,
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
		ccDeltaFrame, ccStopFrame,
	})
	defer server.Close()
	gw, logs := ccFineGrainedGateway(t, server.URL)
	before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardArgsBytes)
	terminal, events := ccCaptureNativeLedger(t)

	body := ccSSEBody(t, gw, ccStreamRequest)

	for _, marker := range []string{"calculator", "input_json_delta"} {
		if strings.Contains(body, marker) {
			t.Fatalf("a run over the args cap must release nothing (%q found):\n%s", marker, body)
		}
	}
	frames := ccNativeFrames(t, body)
	ccAssertSSESingleFinish(t, frames)
	ccAssertSSEStopReason(t, frames, "end_turn")
	ccAssertNativeLedger(t, terminal(), events(), 5, 2)
	ccAssertDiscardReported(t, logs, "calculator", nativeDiscardArgsBytes,
		ccDiscardCount()-before, ccDiscardValue(nativeDiscardArgsBytes)-beforeReason)
}

// TestMessagesNative_ToolPolicySSEEventTypeMismatchDenied pins the
// dispatch parity: a frame whose event line says "ping" but whose payload
// type names a block-protocol event is gated as what its payload declares
// — a client dispatching on the payload type would execute it — so a
// denied tool_use cannot ride a mismatched event line past the decision.
func TestMessagesNative_ToolPolicySSEEventTypeMismatchDenied(t *testing.T) {
	mislabelled := []string{
		"event: ping\ndata: " + strings.TrimPrefix(ccBashStartFrame, "event: content_block_start\ndata: "),
		"event: ping\ndata: " + strings.TrimPrefix(ccBashDeltaFrame, "event: content_block_delta\ndata: "),
		"event: ping\ndata: " + strings.TrimPrefix(ccBashStopFrame, "event: content_block_stop\ndata: "),
	}
	server := ccNativeSSEUpstream(t, append([]string{ccMsgStartFrame}, append(mislabelled, ccDeltaFrame, ccStopFrame)...))
	defer server.Close()
	gw, _ := ccFineGrainedGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	body := ccSSEBody(t, gw, ccStreamRequest)

	for _, marker := range []string{"bash", "toolu_1", `"cmd"`, "input_json_delta"} {
		if strings.Contains(body, marker) {
			t.Fatalf("a denied tool_use must not ride a mismatched event line past the gate (%q found):\n%s", marker, body)
		}
	}
	if !strings.Contains(body, `"stop_reason":"end_turn"`) {
		t.Fatalf("an all-denied finish must rewrite to end_turn:\n%s", body)
	}
}

// TestMessagesNative_ToolPolicySSEUnreadableToolUseStartDropped pins the
// unreadable declaration rule: a content_block_start whose typed decode
// fails while its payload declares a tool_use is an ambiguous executable
// declaration — it drops with its trailing frames, exactly like the JSON
// surface withholds a block it cannot read.
func TestMessagesNative_ToolPolicySSEUnreadableToolUseStartDropped(t *testing.T) {
	engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)
	badStart := ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":123,"input":{"cmd":"ls"}}}`)
	g := newNativeToolGateReader(context.Background(), strings.NewReader(
		ccMsgStartFrame+badStart+
			ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"ls\"}"}}`)+
			ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`)+
			ccDeltaFrame+ccStopFrame), engine, "org-1", "*")
	out, err := io.ReadAll(g)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	for _, marker := range []string{"toolu_1", `"cmd"`, "input_json_delta"} {
		if strings.Contains(string(out), marker) {
			t.Fatalf("an unreadable tool_use declaration must drop with its run (%q found):\n%s", marker, out)
		}
	}
	if !strings.Contains(string(out), `"stop_reason":"end_turn"`) {
		t.Fatalf("a dropped declaration must repair the finish:\n%s", out)
	}
}

// TestMessagesNative_ToolGateReaderIndexShiftTracksRemovalPoint pins index
// continuity after a removal that is not the first block: only frames
// whose raw index sits ABOVE the removed block shift down; a frame below
// the removal point keeps its index instead of colliding with the block
// that already owns the shifted value.
func TestMessagesNative_ToolGateReaderIndexShiftTracksRemovalPoint(t *testing.T) {
	engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)
	late := ccFrame("vendor_ping", `{"type":"vendor_ping","index":4,"note":"LATE-MARKER"}`)
	g := newNativeToolGateReader(context.Background(), strings.NewReader(
		ccMsgStartFrame+
			ccFrame("content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"text","text":""}}`)+
			ccFrame("content_block_start", `{"type":"content_block_start","index":5,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`)+
			late+ccDeltaFrame+ccStopFrame), engine, "org-1", "*")
	out, err := io.ReadAll(g)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(out), "bash") || strings.Contains(string(out), "toolu_1") {
		t.Fatalf("the denied run must deliver nothing:\n%s", out)
	}
	if !strings.Contains(string(out), `"index":3,"content_block":{"type":"text"`) {
		t.Fatalf("the text block emitted before the removal keeps its raw index 3:\n%s", out)
	}
	if !strings.Contains(string(out), `"index":4,"note":"LATE-MARKER"`) {
		t.Fatalf("a frame below the removal point (raw 5) must keep its index 4:\n%s", out)
	}
}

func TestMessagesNative_ToolGateParseFrameDataLinesBoundedAllocs(t *testing.T) {
	// Many tiny data lines expose quadratic copying in a frame that fits the size limit.
	const lines = 60000
	frame := strings.Repeat("data: x\n", lines) + "\n"
	ev, hasData := parseNativeSSEFrame([]byte(frame))
	if !hasData || ev.Data != strings.Repeat("x\n", lines-1)+"x" {
		t.Fatalf("the joined payload must keep every data line")
	}

	// AllocsPerRun counts the entire process, including retries left by other tests.
	const child = "YABANIN_TEST_SSE_ALLOCS"
	if os.Getenv(child) != "1" {
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		// #nosec G204 -- os.Executable runs this test binary with its own test name and no shell.
		cmd := exec.CommandContext(ctx, binary, "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: "+t.Name()+" (") {
			t.Fatalf("isolated allocation test failed: %v\n%s", err, out)
		}
		return
	}

	allocs := testing.AllocsPerRun(3, func() {
		parseNativeSSEFrame([]byte(frame))
	})
	if allocs > 200 {
		t.Fatalf("joining %d data lines must take bounded allocations, took %v", lines, allocs)
	}
}

// TestMessagesNative_ToolGateReaderQuarantineBounded pins the bounded
// quarantine: an upstream that keeps declaring denied tool_use runs
// without ever stopping them must not grow the gate's quarantine without
// limit. Past the cap the gate ends the stream fail-closed and reports
// it; nothing of the denied runs or the post-cap stream is delivered.
func TestMessagesNative_ToolGateReaderQuarantineBounded(t *testing.T) {
	log, logs := ccLogger()
	engine := toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)
	var stream strings.Builder
	stream.WriteString(ccMsgStartFrame)
	for i := 0; i < 5; i++ {
		stream.WriteString(ccFrame("content_block_start", `{"type":"content_block_start","index":`+strconv.Itoa(i)+
			`,"content_block":{"type":"tool_use","id":"toolu_`+strconv.Itoa(i)+`","name":"bash","input":{}}}`))
	}
	stream.WriteString(ccDeltaFrame)
	stream.WriteString(ccStopFrame)
	g := newNativeToolGateReader(context.Background(), strings.NewReader(stream.String()), engine, "org-1", "*")
	g.log = log
	g.quarantineMax = 2
	const reason = "deny_quarantine_full"
	beforeReason, beforeFrameCap := ccStreamEndValue(reason), ccDiscardValue(nativeDiscardFrameCount)

	out, err := io.ReadAll(g)

	if err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("a denial past the quarantine cap must end the stream fail-closed, err=%v", err)
	}
	if strings.Contains(string(out), "bash") || strings.Contains(string(out), "message_stop") {
		t.Fatalf("nothing of the denied runs or the post-cap stream may deliver:\n%s", out)
	}
	if len(g.pendingDeny) != 2 {
		t.Fatalf("the quarantine must hold at most its cap, got %d entries", len(g.pendingDeny))
	}
	ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-beforeReason)
	if d := ccDiscardValue(nativeDiscardFrameCount) - beforeFrameCap; d != 0 {
		t.Fatalf("a full quarantine discards no held run and must not count under the frame-count cap, got %v", d)
	}
}
