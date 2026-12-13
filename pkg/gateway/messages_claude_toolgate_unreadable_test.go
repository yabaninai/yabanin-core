package cli

// Unreadable-index, unreadable-payload and bounded-ledger regressions of
// the native tool gate: a tool_use declaration whose index — or whole
// payload — the gate cannot read ends the stream instead of leaking
// orphan frames or an un-gated declaration, the removed-index ledger
// stays bounded like the deny quarantine, and a policy refusal keeps the
// policy envelope that an undecodable upstream reply does not borrow.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// ccStreamEndValue reads one gate stream-end reason's silent-failure
// counter (the place is registered in pkg/metrics).
func ccStreamEndValue(reason string) float64 {
	return testutil.ToFloat64(metrics.SilentFailuresTotal.WithLabelValues("native_toolgate_stream_end", reason))
}

// ccAssertStreamEndReported pins the visibility contract of one
// gate-initiated stream end: a single Warn naming the reason and exactly
// one silent-failure increment under that stream-end reason.
func ccAssertStreamEndReported(t *testing.T, logs *ccLogCapture, reason string, delta float64) {
	t.Helper()
	warns := logs.lines("native tool gate ended the stream fail-closed")
	if len(warns) != 1 || warns[0].level != slog.LevelWarn || warns[0].attrs["reason"] != reason {
		t.Fatalf("exactly one Warn must report the stream end under %q, got %d line(s) %+v", reason, len(warns), warns)
	}
	if delta != 1 {
		t.Fatalf("the stream end must count exactly once under %q, got %v", reason, delta)
	}
}

// ccAssertStreamEnded pins the delivered bytes of a gate-ended stream:
// the read ends with an error other than EOF and none of markers reached
// the client.
func ccAssertStreamEnded(t *testing.T, out []byte, err error, markers ...string) {
	t.Helper()
	if err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("the gate must end the stream fail-closed, err=%v", err)
	}
	for _, marker := range markers {
		if strings.Contains(string(out), marker) {
			t.Fatalf("nothing past the stream end may be delivered (%q found):\n%s", marker, out)
		}
	}
}

// ccUnreadableIndexStream assembles a stream whose tool_use declaration
// carries an index the gate cannot read (index); the declaration's own
// input_json_delta (carrying ORPHAN-MARKER) and stop follow at wireIndex.
func ccUnreadableIndexStream(index, wireIndex string) string {
	return ccMsgStartFrame +
		ccFrame("content_block_start", `{"type":"content_block_start","index":`+index+`,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`) +
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":`+wireIndex+`,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"ORPHAN-MARKER\"}"}}`) +
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":`+wireIndex+`}`) +
		ccDeltaFrame + ccStopFrame
}

// ccGateWithLog builds a gate over stream under the given policies, with
// its Warn lines captured.
func ccGateWithLog(stream string, policies ...toolpolicy.Policy) (*nativeToolGateReader, *ccLogCapture) {
	log, logs := ccLogger()
	g := newNativeToolGateReader(context.Background(), strings.NewReader(stream),
		toolpolicy.NewEngine(&memLoader{policies: policies}, time.Minute), "org-1", "*")
	g.log = log
	return g, logs
}

// TestMessagesNative_ToolGateReaderUnreadableIndexEndsStream pins the
// fail-closed rule for a tool_use declaration whose index cannot be read:
// the gate cannot quarantine what it cannot identify, so the declaration's
// deltas and stops would otherwise stream as orphan frames carrying the
// tool's partial arguments. The stream ends instead, and the end is
// reported — whether or not another run was held at the time.
func TestMessagesNative_ToolGateReaderUnreadableIndexEndsStream(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	heldStream := ccMsgStartFrame + ccCalcStartFrame + strings.TrimPrefix(ccUnreadableIndexStream("1.5", "1"), ccMsgStartFrame)
	cases := []struct {
		name   string
		stream string
		held   string // a run the declaration's arrival must discard
	}{
		{"fractional index", ccUnreadableIndexStream("1.5", "1"), ""},
		{"fractional float one step from an integer", ccUnreadableIndexStream("1.0000000000000002", "1"), ""},
		{"integral number beyond int64", ccUnreadableIndexStream("1e19", "1"), ""},
		{"non-numeric string index", ccUnreadableIndexStream(`"one"`, "1"), ""},
		{"another run is held", heldStream, "calculator"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, logs := ccGateWithLog(tc.stream, denyTool("bash"))
			before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardMalformed)
			beforeEnd := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertStreamEnded(t, out, err, "ORPHAN-MARKER", "input_json_delta", "message_stop")
			ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-beforeEnd)
			if tc.held != "" {
				ccAssertDiscardReported(t, logs, tc.held, nativeDiscardMalformed,
					ccDiscardCount()-before, ccDiscardValue(nativeDiscardMalformed)-beforeReason)
			}
		})
	}
}

// TestMessagesNative_ToolPolicySSEUnreadableIndexClosesStream pins the
// same rule through the full relay: the client receives no orphan delta
// and the relay closes the stream with its single error terminal.
func TestMessagesNative_ToolPolicySSEUnreadableIndexClosesStream(t *testing.T) {
	server := ccNativeSSEUpstream(t, []string{ccUnreadableIndexStream("1.5", "1")})
	defer server.Close()
	gw, _ := ccFineGrainedGateway(t, server.URL)

	body := ccSSEBody(t, gw, ccStreamRequest)

	if strings.Contains(body, "ORPHAN-MARKER") || strings.Contains(body, "input_json_delta") {
		t.Fatalf("no frame of the unreadable declaration may reach the client:\n%s", body)
	}
	frames := ccNativeFrames(t, body)
	if n := ccCountType(frames, "message_stop") + ccCountType(frames, "error"); n != 1 {
		t.Fatalf("exactly one terminal expected, got %d:\n%s", n, body)
	}
}

// TestMessagesNative_ToolGateReaderNumericStringIndexRecovered is the
// control for the unreadable-index rule: an index written as a numeric
// string is still recovered, so the declaration drops and quarantines
// like any readable one — its deltas swallow, the stream completes, and
// no stream end is reported.
func TestMessagesNative_ToolGateReaderNumericStringIndexRecovered(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	g, logs := ccGateWithLog(ccUnreadableIndexStream(`"1"`, "1"), denyTool("bash"))
	before := ccStreamEndValue(reason)

	out, err := io.ReadAll(g)

	if err != nil {
		t.Fatalf("a recoverable index must not end the stream: %v", err)
	}
	for _, marker := range []string{"ORPHAN-MARKER", "input_json_delta", "bash"} {
		if strings.Contains(string(out), marker) {
			t.Fatalf("the dropped declaration's run must swallow whole (%q found):\n%s", marker, out)
		}
	}
	if !strings.Contains(string(out), "message_stop") || !strings.Contains(string(out), `"stop_reason":"end_turn"`) {
		t.Fatalf("the stream must complete with the all-denied finish repair:\n%s", out)
	}
	if d := ccStreamEndValue(reason) - before; d != 0 || len(logs.lines("native tool gate ended the stream fail-closed")) != 0 {
		t.Fatalf("a recoverable index must not report a stream end, counter delta %v", d)
	}
}

// ccUnreadBashStarts are bash tool_use start declarations whose payload
// the gate's scan cannot read through while a lenient client decoder
// still does: a NaN, Infinity or -Infinity literal, a UTF-8 byte order
// mark or a member nested past the decoder's depth limit, each placed
// before the block type.
func ccUnreadBashStarts() []struct{ name, payload string } {
	const start = `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"UNREAD-BYPASS"}}}`
	return []struct{ name, payload string }{
		{"NaN literal before the type", `{"n":NaN,` + start[1:]},
		{"Infinity literal before the type", `{"n":Infinity,` + start[1:]},
		{"-Infinity literal before the type", `{"n":-Infinity,` + start[1:]},
		{"UTF-8 byte order mark before the object", "\xEF\xBB\xBF" + start},
		{"member nested past the decoder's depth limit before the type", `{"pad":` + strings.Repeat("[", 10001) + strings.Repeat("]", 10001) + `,` + start[1:]},
	}
}

// ccUnreadBashStream opens a stream with frame — the unreadable bash
// declaration under some event line — and continues with that block's
// input_json_delta (carrying UNREAD-BYPASS), its stop, the finish and
// the terminal.
func ccUnreadBashStream(frame string) string {
	return ccMsgStartFrame + frame +
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"UNREAD-BYPASS\"}"}}`) +
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`) +
		ccDeltaFrame + ccStopFrame
}

// TestMessagesNative_ToolGateReaderUnreadablePayloadEndsStream pins the
// fail-closed rule for a block-protocol frame whose payload the scan
// cannot read through: a lenient client decoder may still find the
// denied tool_use declaration in it, and the gate cannot read the frame
// well enough to quarantine the run, so with nothing held it refuses the
// frame by ending the stream and reports the end. The stream up to that
// frame is delivered.
func TestMessagesNative_ToolGateReaderUnreadablePayloadEndsStream(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	for _, p := range ccUnreadBashStarts() {
		for _, event := range []string{"content_block_start", "content_block_delta", "content_block_stop"} {
			t.Run(p.name+"/"+event, func(t *testing.T) {
				g, logs := ccGateWithLog(ccUnreadBashStream(ccFrame(event, p.payload)), denyTool("bash"))
				before := ccStreamEndValue(reason)

				out, err := io.ReadAll(g)

				ccAssertStreamEnded(t, out, err, "bash", "toolu_1", "UNREAD-BYPASS", "input_json_delta", "message_stop")
				if !strings.Contains(string(out), `"type":"message_start"`) {
					t.Fatalf("the stream before the refused frame must be delivered:\n%s", out)
				}
				ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-before)
			})
		}
	}
}

// TestMessagesNative_ToolGateReaderUnreadablePayloadRidesNoEventLine
// pins the same rule where the frame bypasses the block-protocol path:
// an undecodable payload names no type, so its event line alone routes
// it — a ping, an unknown event, or no event line at all — and it used
// to pass through untouched. A held run does not spare the stream
// either: the frame is not swallowed with a run it broke, so it must
// not be forwarded.
func TestMessagesNative_ToolGateReaderUnreadablePayloadRidesNoEventLine(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	t.Run("nothing held", func(t *testing.T) {
		shapes := []struct {
			name  string
			frame func(payload string) string
		}{
			{"ping", func(p string) string { return ccFrame("ping", p) }},
			{"unknown event", func(p string) string { return ccFrame("vendor_ping", p) }},
			{"no event line", func(p string) string { return "data: " + p + "\n\n" }},
		}
		for _, sh := range shapes {
			for _, p := range ccUnreadBashStarts() {
				t.Run(sh.name+"/"+p.name, func(t *testing.T) {
					g, logs := ccGateWithLog(ccUnreadBashStream(sh.frame(p.payload)), denyTool("bash"))
					before := ccStreamEndValue(reason)

					out, err := io.ReadAll(g)

					ccAssertStreamEnded(t, out, err, "bash", "toolu_1", "UNREAD-BYPASS", "input_json_delta", "message_stop")
					ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-before)
				})
			}
		}
	})

	t.Run("while an allowed run is held", func(t *testing.T) {
		frame := ccFrame("ping", ccUnreadBashStarts()[0].payload)
		g, logs := ccGateWithLog(ccMsgStartFrame+ccCalcStartFrame+frame+ccCalcStopFrame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
		before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardTerminalInRun)
		beforeEnd := ccStreamEndValue(reason)

		out, err := io.ReadAll(g)

		ccAssertStreamEnded(t, out, err, "bash", "toolu_1", "UNREAD-BYPASS", "calculator", "input_json_delta", "message_stop")
		ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-beforeEnd)
		ccAssertDiscardReported(t, logs, "calculator", nativeDiscardTerminalInRun,
			ccDiscardCount()-before, ccDiscardValue(nativeDiscardTerminalInRun)-beforeReason)
	})
}

// ccAssertUnreadableRelayEnded pins the client-visible result of a
// stream the gate ended at an unreadable declaration, read through the
// full relay: no byte of the declaration reaches the client, the stream
// before it is delivered, and the relay closes the stream with its
// single error terminal.
func ccAssertUnreadableRelayEnded(t *testing.T, body string) {
	t.Helper()
	for _, marker := range []string{"bash", "toolu_1", "UNREAD-BYPASS", "input_json_delta"} {
		if strings.Contains(body, marker) {
			t.Fatalf("a denied tool_use declaration the gate cannot read must not reach the client (%q found):\n%s", marker, body)
		}
	}
	frames := ccNativeFrames(t, body)
	if ccCountType(frames, "message_start") != 1 || ccCountType(frames, "error") != 1 || ccCountType(frames, "message_stop") != 0 {
		t.Fatalf("the stream before the declaration and one error terminal expected, got:\n%s", body)
	}
}

// TestMessagesNative_ToolPolicySSEUnreadablePayloadClosesStream pins the
// same rule through the full relay: no byte of the declaration reaches
// the client, the stream before it is delivered, and the relay closes
// the stream with its single error terminal.
func TestMessagesNative_ToolPolicySSEUnreadablePayloadClosesStream(t *testing.T) {
	type unread struct{ name, frame string }
	var cases []unread
	for _, p := range ccUnreadBashStarts() {
		cases = append(cases, unread{p.name, ccFrame("content_block_start", p.payload)})
	}
	cases = append(cases, unread{"NaN literal before the type under a ping event line", ccFrame("ping", ccUnreadBashStarts()[0].payload)})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := ccNativeSSEUpstream(t, []string{
				ccMsgStartFrame, tc.frame,
				ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"UNREAD-BYPASS\"}"}}`),
				ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
				ccDeltaFrame, ccStopFrame,
			})
			defer server.Close()
			gw := nativeMessagesGateway(t, server.URL)
			gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

			ccAssertUnreadableRelayEnded(t, ccSSEBody(t, gw, ccStreamRequest))
		})
	}
}

// ccAssertUnreadableEndsOnEvent runs the unreadable bash declaration
// through the full relay under event — the declaration rides that event
// line — for every unreadable payload, and pins that the stream ends at
// the frame: the client receives the gateway's error terminal and
// nothing of the declaration.
func ccAssertUnreadableEndsOnEvent(t *testing.T, event string) {
	t.Helper()
	for _, p := range ccUnreadBashStarts() {
		t.Run(p.name, func(t *testing.T) {
			server := ccNativeSSEUpstream(t, []string{ccUnreadBashStream(ccFrame(event, p.payload))})
			defer server.Close()
			gw := nativeMessagesGateway(t, server.URL)
			gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

			ccAssertUnreadableRelayEnded(t, ccSSEBody(t, gw, ccStreamRequest))
		})
	}
}

// TestMessagesNative_ToolPolicySSEUnreadablePayloadEndsOnMessageDelta pins
// the unreadable-payload rule through the full relay for the finish event
// line: an undecodable payload there used to forward verbatim in the
// relay's view (no stop_reason to rewrite), so the gate must end the
// stream before the frame and the client must see the error terminal
// instead.
func TestMessagesNative_ToolPolicySSEUnreadablePayloadEndsOnMessageDelta(t *testing.T) {
	ccAssertUnreadableEndsOnEvent(t, "message_delta")
}

// TestMessagesNative_ToolPolicySSEUnreadablePayloadEndsOnMessageStop pins
// the same rule for the message_stop event line: the upstream terminal
// is withheld with the declaration it carries, and the client sees the
// gateway's error terminal, never that message_stop.
func TestMessagesNative_ToolPolicySSEUnreadablePayloadEndsOnMessageStop(t *testing.T) {
	ccAssertUnreadableEndsOnEvent(t, "message_stop")
}

// TestMessagesNative_ToolPolicySSEUnreadablePayloadEndsOnError pins the
// same rule for the error event line: the upstream error frame is
// withheld with the declaration it carries, and the client sees the
// gateway's single error terminal.
func TestMessagesNative_ToolPolicySSEUnreadablePayloadEndsOnError(t *testing.T) {
	ccAssertUnreadableEndsOnEvent(t, "error")
}

// ccUnreadableEndEvents are the event lines that route an undecodable
// payload where no run state can swallow it: the finish, the terminal
// and the upstream error line.
var ccUnreadableEndEvents = []string{"message_delta", "message_stop", "error"}

// TestMessagesNative_ToolGateReaderUnreadablePayloadEndsOnEndEvent pins
// the unreadable-payload rule on the end-shaped event lines, at the
// reader: without the guard the finish forwarded a frame its typed decode
// could not read and the terminal lines forwarded unconditionally, so
// with nothing held the unreadable declaration must end the stream there
// too, and the end is reported. The stream up to that frame is delivered.
func TestMessagesNative_ToolGateReaderUnreadablePayloadEndsOnEndEvent(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	for _, event := range ccUnreadableEndEvents {
		for _, p := range ccUnreadBashStarts() {
			t.Run(event+"/"+p.name, func(t *testing.T) {
				g, logs := ccGateWithLog(ccUnreadBashStream(ccFrame(event, p.payload)), denyTool("bash"))
				before := ccStreamEndValue(reason)

				out, err := io.ReadAll(g)

				ccAssertStreamEnded(t, out, err, "bash", "toolu_1", "UNREAD-BYPASS", "input_json_delta", "message_stop")
				ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-before)
			})
		}
	}
}

// TestMessagesNative_ToolGateReaderUnreadableEndEventDropsHeldRun pins
// that a held allowed run does not spare the stream on an end-shaped
// event line: unlike a content block event the frame is not swallowed
// with the run it breaks, so the stream ends, the held run discards and
// reports once as ended inside the run, and nothing of either call is
// delivered.
func TestMessagesNative_ToolGateReaderUnreadableEndEventDropsHeldRun(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	payload := ccUnreadBashStarts()[0].payload
	for _, event := range ccUnreadableEndEvents {
		t.Run(event, func(t *testing.T) {
			g, logs := ccGateWithLog(ccMsgStartFrame+ccCalcStartFrame+ccFrame(event, payload)+ccCalcStopFrame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
			before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardTerminalInRun)
			beforeEnd := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertStreamEnded(t, out, err, "bash", "toolu_1", "UNREAD-BYPASS", "calculator", "input_json_delta", "message_stop")
			ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-beforeEnd)
			ccAssertDiscardReported(t, logs, "calculator", nativeDiscardTerminalInRun,
				ccDiscardCount()-before, ccDiscardValue(nativeDiscardTerminalInRun)-beforeReason)
		})
	}
}

// TestMessagesNative_ToolGateReaderUnreadableEndEventUnderLiveQuarantine
// pins that a live deny quarantine does not swallow the frame on an
// end-shaped event line either: the stream ends and the end is reported,
// unlike on a content block event where the quarantine takes the frame.
func TestMessagesNative_ToolGateReaderUnreadableEndEventUnderLiveQuarantine(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	payload := ccUnreadBashStarts()[0].payload
	for _, event := range ccUnreadableEndEvents {
		t.Run(event, func(t *testing.T) {
			g, logs := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+ccFrame(event, payload)+ccBashStopFrame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
			before := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertStreamEnded(t, out, err, "bash", "toolu_1", "UNREAD-BYPASS", "input_json_delta", "message_stop")
			ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-before)
		})
	}
}

// ccAssertNoStreamEnd pins that the gate ended nothing: no stream-end Warn
// line and no move of the stream-end counter.
func ccAssertNoStreamEnd(t *testing.T, logs *ccLogCapture, endDelta float64) {
	t.Helper()
	if endDelta != 0 || len(logs.lines("native tool gate ended the stream fail-closed")) != 0 {
		t.Fatalf("the gate must neither end the stream nor report an end, counter delta %v", endDelta)
	}
}

// ccAssertRunSwallowed pins a stream in which a run was refused or
// discarded without ending the stream: the read completes, none of
// markers surfaced, and exactly one finish reaches the client, carrying
// the all-denied end_turn repair.
func ccAssertRunSwallowed(t *testing.T, out []byte, err error, markers ...string) {
	t.Helper()
	if err != nil {
		t.Fatalf("a swallowed run must not end the stream: %v", err)
	}
	for _, marker := range markers {
		if strings.Contains(string(out), marker) {
			t.Fatalf("nothing of a swallowed run may surface (%q found):\n%s", marker, out)
		}
	}
	if n := strings.Count(string(out), `"stop_reason":`); !strings.Contains(string(out), `"type":"message_stop"`) || n != 1 {
		t.Fatalf("the stream must complete with exactly one finish (%d found) and one terminal:\n%s", n, out)
	}
	if !strings.Contains(string(out), `"stop_reason":"end_turn"`) {
		t.Fatalf("the stream must complete with the all-denied finish repair:\n%s", out)
	}
}

// TestMessagesNative_ToolGateReaderReadableViolationForwards is a control
// for the unreadable-payload rule: a typed decode failure whose payload the
// scan reads through hides no declaration, so under an active gate it still
// forwards unchanged and the stream completes without an end.
func TestMessagesNative_ToolGateReaderReadableViolationForwards(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	odd := ccFrame("content_block_start", `{"type":"content_block_start","index":"zero","content_block":{"type":"text","text":"FORWARDED-MARKER"}}`)
	g, logs := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+ccBashStopFrame+odd+ccDeltaFrame+ccStopFrame, denyTool("bash"))
	before := ccStreamEndValue(reason)

	out, err := io.ReadAll(g)

	if err != nil {
		t.Fatalf("a violation the scan read through must not end the stream: %v", err)
	}
	if !g.active || !strings.Contains(string(out), odd) {
		t.Fatalf("under an active gate a violation with nothing hidden must forward unchanged (active %v):\n%s", g.active, out)
	}
	ccAssertRunSwallowed(t, out, err, "bash", "toolu_1", "input_json_delta")
	ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-before)
}

// TestMessagesNative_ToolGateReaderEmptyDataLineKeepsStream is a control
// for the unreadable-payload rule's empty-payload exemption: an empty data
// line scans as unread and so activates the gate, on a ping line and on a
// block event alike, but it carries nothing a client could decode — it
// forwards unchanged, the stream completes, and no end is reported.
func TestMessagesNative_ToolGateReaderEmptyDataLineKeepsStream(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	for _, event := range []string{"ping", "content_block_start"} {
		frame := "event: " + event + "\ndata: \n\n"
		g, logs := ccGateWithLog(ccMsgStartFrame+frame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
		before := ccStreamEndValue(reason)

		out, err := io.ReadAll(g)

		if want := ccMsgStartFrame + frame + ccDeltaFrame + ccStopFrame; err != nil || !g.active || string(out) != want {
			t.Fatalf("an empty %s data line must activate the gate (active %v), forward unchanged and complete the stream (err %v):\ngot:\n%s\nwant:\n%s", event, g.active, err, out, want)
		}
		ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-before)
	}
}

// TestMessagesNative_ToolGateReaderUnreadablePayloadInsideHeldRunSwallows is
// a control for the unreadable-payload rule: a content block event the scan
// cannot read through arrives while an allowed run is held, so it breaks
// that run and swallows with its discard — the stream completes, the
// discard is reported as a malformed frame, and no end is reported.
func TestMessagesNative_ToolGateReaderUnreadablePayloadInsideHeldRunSwallows(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	frame := ccFrame("content_block_start", ccUnreadBashStarts()[0].payload)
	g, logs := ccGateWithLog(ccMsgStartFrame+ccCalcStartFrame+frame+ccCalcStopFrame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
	before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardMalformed)
	beforeEnd := ccStreamEndValue(reason)

	out, err := io.ReadAll(g)

	ccAssertRunSwallowed(t, out, err, "bash", "toolu_1", "UNREAD-BYPASS", "calculator", "input_json_delta")
	ccAssertDiscardReported(t, logs, "calculator", nativeDiscardMalformed,
		ccDiscardCount()-before, ccDiscardValue(nativeDiscardMalformed)-beforeReason)
	ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-beforeEnd)
}

// TestMessagesNative_ToolGateReaderUnreadablePayloadUnderLiveQuarantineSwallows
// is a control for the unreadable-payload rule: while a decided-deny run
// awaits its stop, a content block event the scan cannot read through
// swallows under that quarantine instead of ending the stream.
func TestMessagesNative_ToolGateReaderUnreadablePayloadUnderLiveQuarantineSwallows(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	frame := ccFrame("content_block_delta", ccUnreadBashStarts()[0].payload)
	g, logs := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+frame+ccBashStopFrame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
	before := ccStreamEndValue(reason)

	out, err := io.ReadAll(g)

	ccAssertRunSwallowed(t, out, err, "bash", "toolu_1", "UNREAD-BYPASS", "input_json_delta")
	ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-before)
}

// ccDeniedRunsStream assembles n denied bash runs, each fully stopped (so
// the deny quarantine never fills), closed by a marker frame and the
// message terminal.
func ccDeniedRunsStream(n int) string {
	var stream strings.Builder
	stream.WriteString(ccMsgStartFrame)
	for i := 0; i < n; i++ {
		idx := strconv.Itoa(i)
		stream.WriteString(ccFrame("content_block_start", `{"type":"content_block_start","index":`+idx+`,"content_block":{"type":"tool_use","id":"toolu_`+idx+`","name":"bash","input":{}}}`))
		stream.WriteString(ccFrame("content_block_delta", `{"type":"content_block_delta","index":`+idx+`,"delta":{"type":"input_json_delta","partial_json":"{}"}}`))
		stream.WriteString(ccFrame("content_block_stop", `{"type":"content_block_stop","index":`+idx+`}`))
	}
	stream.WriteString(ccFrame("vendor_ping", `{"type":"vendor_ping","note":"AFTER-CAP-MARKER"}`))
	stream.WriteString(ccDeltaFrame)
	stream.WriteString(ccStopFrame)
	return stream.String()
}

// TestMessagesNative_ToolGateReaderRemovedIndexBounded pins the bound of
// the removed-index ledger: it renumbers every later frame, so an upstream
// that keeps removing tool_use blocks must not grow it without limit. Past
// the deny quarantine's cap the stream ends fail-closed and the end is
// reported; under the cap the stream completes untouched by the bound.
func TestMessagesNative_ToolGateReaderRemovedIndexBounded(t *testing.T) {
	const cap = 2

	t.Run("under the cap completes", func(t *testing.T) {
		g, _ := ccGateWithLog(ccDeniedRunsStream(cap), denyTool("bash"))
		g.quarantineMax = cap
		out, err := io.ReadAll(g)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if len(g.removedIdx) != cap || !strings.Contains(string(out), "AFTER-CAP-MARKER") || !strings.Contains(string(out), "message_stop") {
			t.Fatalf("removals under the cap must complete the stream:\n%s", out)
		}
	})

	t.Run("past the cap ends the stream", func(t *testing.T) {
		const reason = "removed_index_cap"
		g, logs := ccGateWithLog(ccDeniedRunsStream(cap+1), denyTool("bash"))
		g.quarantineMax = cap
		before := ccStreamEndValue(reason)

		out, err := io.ReadAll(g)

		ccAssertStreamEnded(t, out, err, "AFTER-CAP-MARKER", "message_stop")
		if len(g.removedIdx) != cap {
			t.Fatalf("the removed-index ledger must hold at most its cap, got %d entries", len(g.removedIdx))
		}
		ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-before)
	})
}

// TestMessagesNative_ToolPolicyRefusalKeepsPolicyEnvelope pins the other
// branch of the withheld-reply mapping: a reply the policy refused — a
// removal the filter could not re-encode — keeps the policy-deny envelope
// and ledger text, and never reads as an upstream failure.
func TestMessagesNative_ToolPolicyRefusalKeepsPolicyEnvelope(t *testing.T) {
	ccFailNativeRemarshal(t)
	terminal, _ := ccCaptureNativeLedger(t)
	const reply = `{"id":"msg_refused","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"ls"}}],"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":4}}`
	const blocked = "response blocked by organization policy"
	rec, _ := ccPostNativeJSON(t, reply, denyTool("bash"))
	body := rec.Body.String()

	if rec.Code != http.StatusBadRequest || !strings.Contains(body, policyDenyErrorCode) || !strings.Contains(body, blocked) {
		t.Fatalf("a policy refusal must keep the policy-deny envelope, got %d %s", rec.Code, body)
	}
	if strings.Contains(body, "undecodable") {
		t.Fatalf("a policy refusal must not read as an upstream failure: %s", body)
	}
	ccAssertNativeFailedLedger(t, terminal(), http.StatusBadRequest, blocked)
}
