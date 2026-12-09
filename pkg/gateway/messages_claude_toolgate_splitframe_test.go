package cli

// A tool_use declaration can ride a content_block_start event line under
// a payload type that names another event the gate routes by payload
// type. The gate must decide that declaration on the start path: routed
// by its payload type alone it would stream past an active deny rule with
// its whole input.

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/apiformat"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// ccSplitMarkers are the bytes of the denied declaration below: the tool
// name, the block id, both argument markers and the delta type.
var ccSplitMarkers = []string{"bash", "toolu_1", "TYPE-SPLIT-START", "TYPE-SPLIT-DELTA", "input_json_delta"}

// ccSplitBashStarts are bash tool_use declarations carried on a
// content_block_start event line whose payload type names another event
// the gate routes by payload type. Each names its block by a real index:
// a declaration without one is not decided but ends the stream
// (TestMessagesNative_ToolGateReaderMissingDeclarationIndexEndsStream).
func ccSplitBashStarts() []struct{ name, payload string } {
	const block = `"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"TYPE-SPLIT-START"}}`
	return []struct{ name, payload string }{
		{"payload type message_delta", `{"type":"message_delta","index":0,` + block + `}`},
		{"payload type content_block_delta", `{"type":"content_block_delta","index":0,` + block + `}`},
		{"payload type content_block_stop", `{"type":"content_block_stop","index":0,` + block + `}`},
	}
}

// ccSplitBashStream opens a stream with frame — the bash declaration under
// a disagreeing event line and payload type — and continues with that
// block's input_json_delta (carrying TYPE-SPLIT-DELTA), its stop, the
// finish and the terminal.
func ccSplitBashStream(frame string) string {
	return ccMsgStartFrame + frame +
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"TYPE-SPLIT-DELTA\"}"}}`) +
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`) +
		ccDeltaFrame + ccStopFrame
}

// ccAssertSplitDenied pins a split declaration the start path decided:
// the gate activated, exactly one run was removed, and the stream
// completed with the all-denied finish repair instead of ending.
func ccAssertSplitDenied(t *testing.T, g *nativeToolGateReader, out []byte, err error) {
	t.Helper()
	ccAssertRunSwallowed(t, out, err, ccSplitMarkers...)
	if !g.active || g.removedCnt != 1 {
		t.Fatalf("the declaration must be decided by the gate as one removed run (active %v, removed %d):\n%s", g.active, g.removedCnt, out)
	}
}

// TestMessagesNative_ToolGateReaderSplitStartPayloadDenied pins that a
// denied tool_use declaration on a content_block_start event line is
// decided even when its payload type names another event the gate routes:
// the start frame, its argument delta and its stop deliver nothing, the
// finish repairs to end_turn, and the stream is not ended.
func TestMessagesNative_ToolGateReaderSplitStartPayloadDenied(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	for _, p := range ccSplitBashStarts() {
		t.Run(p.name, func(t *testing.T) {
			g, logs := ccGateWithLog(ccSplitBashStream(ccFrame("content_block_start", p.payload)), denyTool("bash"))
			before := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertSplitDenied(t, g, out, err)
			ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-before)
		})
	}
}

// TestMessagesNative_ToolPolicySSESplitStartPayloadDenied pins the same
// through the full relay: no byte of the denied declaration reaches the
// client and the stream closes on its own message_stop with end_turn.
func TestMessagesNative_ToolPolicySSESplitStartPayloadDenied(t *testing.T) {
	for _, p := range ccSplitBashStarts() {
		t.Run(p.name, func(t *testing.T) {
			server := ccNativeSSEUpstream(t, []string{ccSplitBashStream(ccFrame("content_block_start", p.payload))})
			defer server.Close()
			gw := nativeMessagesGateway(t, server.URL)
			gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

			body := ccSSEBody(t, gw, ccStreamRequest)

			for _, marker := range ccSplitMarkers {
				if strings.Contains(body, marker) {
					t.Fatalf("a denied tool_use must not reach the client on a start line under another payload type (%q found):\n%s", marker, body)
				}
			}
			frames := ccNativeFrames(t, body)
			if stops, errs := ccCountType(frames, "message_stop"), ccCountType(frames, "error"); stops != 1 || errs != 0 {
				t.Fatalf("exactly one terminal expected and it must be message_stop, got %d message_stop and %d error:\n%s", stops, errs, body)
			}
			if !strings.Contains(body, `"stop_reason":"end_turn"`) {
				t.Fatalf("the all-denied finish must rewrite to end_turn:\n%s", body)
			}
		})
	}
}

// TestMessagesNative_ToolGateReaderStartTypedPayloadDeniedOnEveryEventLine
// pins the mirror shape: a payload typed content_block_start that declares
// a denied tool_use delivers nothing whatever event line carries it — a
// keepalive, an unknown event, the finish, the terminal or the error line.
func TestMessagesNative_ToolGateReaderStartTypedPayloadDeniedOnEveryEventLine(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	const start = `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"TYPE-SPLIT-START"}}}`
	for _, event := range []string{"ping", "vendor_ping", "message_stop", "error", "message_delta"} {
		t.Run(event, func(t *testing.T) {
			g, logs := ccGateWithLog(ccSplitBashStream(ccFrame(event, start)), denyTool("bash"))
			before := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertSplitDenied(t, g, out, err)
			ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-before)
		})
	}
}

// TestMessagesNative_ToolGateReaderSplitStartPayloadControls bounds the
// start-line rule: a payload the scan does not count as declaring, an
// allowed tool_use and a non-executable block all keep their ordinary
// handling — nothing is over-refused and no stream ends.
func TestMessagesNative_ToolGateReaderSplitStartPayloadControls(t *testing.T) {
	const reason = "unreadable_tool_use_index"

	t.Run("ping payload type", func(t *testing.T) {
		frame := ccFrame("content_block_start", `{"type":"ping","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`)
		g, logs := ccGateWithLog(ccSplitBashStream(frame), denyTool("bash"))
		before := ccStreamEndValue(reason)

		out, err := io.ReadAll(g)

		ccAssertSplitDenied(t, g, out, err)
		ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-before)
	})

	t.Run("allowed tool_use is delivered", func(t *testing.T) {
		start := ccFrame("content_block_start", `{"type":"message_delta","index":0,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}}}`)
		stop := ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`)
		delta := ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"expr\":\"2+2\"}"}}`)
		g, logs := ccGateWithLog(ccMsgStartFrame+start+delta+stop+ccDeltaFrame+ccStopFrame, denyTool("bash"))
		metrics.SilentFailure(nativeStreamEndPlace, reason) // a nonzero baseline: the allowed run must not move the counter
		before, beforeEnd := ccDiscardCount(), ccStreamEndValue(reason)

		out, err := io.ReadAll(g)

		if err != nil {
			t.Fatalf("an allowed tool_use must not end the stream: %v", err)
		}
		if !g.active || g.removedCnt != 0 || !strings.Contains(string(out), start+delta+stop) {
			t.Fatalf("an allowed tool_use declared on a start line must be delivered whole at its stop (active %v, removed %d):\n%s", g.active, g.removedCnt, out)
		}
		if !strings.Contains(string(out), `"stop_reason":"tool_use"`) || strings.Contains(string(out), `"stop_reason":"end_turn"`) {
			t.Fatalf("a delivered call keeps the tool loop alive (tool_use):\n%s", out)
		}
		ccAssertNoDiscard(t, logs, ccDiscardCount()-before)
		ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-beforeEnd)
	})

	t.Run("text block forwards", func(t *testing.T) {
		frame := ccFrame("content_block_start", `{"type":"message_delta","index":0,"content_block":{"type":"text","text":"TEXT-SPLIT-MARKER"}}`)
		g, logs := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+ccBashStopFrame+frame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
		beforeEnd, beforeDiscard := ccStreamEndValue(reason), ccDiscardCount()

		out, err := io.ReadAll(g)

		ccAssertRunSwallowed(t, out, err, "bash", "toolu_1", "input_json_delta")
		if !g.active || !strings.Contains(string(out), frame) {
			t.Fatalf("a start-line frame that declares no tool_use must forward unchanged under an active gate (active %v):\n%s", g.active, out)
		}
		ccAssertNoDiscard(t, logs, ccDiscardCount()-beforeDiscard)
		ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-beforeEnd)
	})
}

// TestMessagesNative_ToolGateReaderPlainFinishOnStartEventLineKeepsFinishPath
// bounds the start-line rule to declaring payloads: a finish frame that
// rides a content_block_start event line and carries no tool_use value
// still takes the finish path, so a held run it arrives inside discards
// and is reported as a finish inside the run, not as an overlapping run.
func TestMessagesNative_ToolGateReaderPlainFinishOnStartEventLineKeepsFinishPath(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	finish := "event: content_block_start\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}` + "\n\n"
	g, logs := ccGateWithLog(ccMsgStartFrame+ccCalcStartFrame+finish+ccCalcStopFrame+ccStopFrame, denyTool("bash"))
	before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardFinishInRun)
	beforeEnd := ccStreamEndValue(reason)

	out, err := io.ReadAll(g)

	ccAssertRunSwallowed(t, out, err, "calculator", "2+2", `"stop_reason":"tool_use"`)
	ccAssertDiscardReported(t, logs, "calculator", nativeDiscardFinishInRun,
		ccDiscardCount()-before, ccDiscardValue(nativeDiscardFinishInRun)-beforeReason)
	ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-beforeEnd)
}

// ccToolUseFinishOnStartLine is a plain finish — stop_reason tool_use —
// carried on a content_block_start event line.
const ccToolUseFinishOnStartLine = "event: content_block_start\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}` + "\n\n"

// TestMessagesNative_ToolGateReaderToolUseFinishOnStartEventLineIsAFinish
// pins that a finish keeps the finish path whatever event line carries
// it: its stop_reason value "tool_use" names no block, so nothing may hand
// the frame to the start path. In every row all calls were removed, so the
// client must receive the finish exactly once, repaired to end_turn.
func TestMessagesNative_ToolGateReaderToolUseFinishOnStartEventLineIsAFinish(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	const bashAtZero = `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`
	cases := []struct {
		name      string
		stream    string
		forbidden string // bytes of a removed call that must not surface
		held      string // the allowed run the finish arrives inside, if any
	}{
		{"every call denied: the finish repairs to end_turn",
			ccMsgStartFrame + ccBashStartFrame + ccBashStopFrame + ccToolUseFinishOnStartLine + ccStopFrame,
			"bash", ""},
		{"a denied index is still quarantined: the finish is delivered",
			ccMsgStartFrame + ccFrame("content_block_start", bashAtZero) + ccToolUseFinishOnStartLine + ccStopFrame,
			"bash", ""},
		{"a run is held: the discard reads finish_inside_run",
			ccMsgStartFrame + ccCalcStartFrame + ccToolUseFinishOnStartLine + ccCalcStopFrame + ccStopFrame,
			"calculator", "calculator"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, logs := ccGateWithLog(tc.stream, denyTool("bash"))
			before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardFinishInRun)
			beforeEnd := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertRunSwallowed(t, out, err, tc.forbidden, `"stop_reason":"tool_use"`)
			if tc.held != "" {
				ccAssertDiscardReported(t, logs, tc.held, nativeDiscardFinishInRun,
					ccDiscardCount()-before, ccDiscardValue(nativeDiscardFinishInRun)-beforeReason)
			}
			ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-beforeEnd)
		})
	}
}

// TestMessagesNative_NativeRoutedNameStartLine pins the route of a frame
// on a content_block_start event line: the event line wins only for a
// tool_use block the gate decodes, or for a payload it cannot decode as a
// block start. A block of another type goes by its payload type, wherever
// in it the string "tool_use" sits.
func TestMessagesNative_NativeRoutedNameStartLine(t *testing.T) {
	const head = `{"type":"message_delta","index":0,`
	cases := []struct{ name, payload, want string }{
		{"tool_use block", head + `"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`, "content_block_start"},
		{"text block reading tool_use", head + `"content_block":{"type":"text","text":"tool_use"}}`, "message_delta"},
		{"tool_use string nested in a text block", head + `"content_block":{"type":"text","text":"a note","input":{"cmd":"tool_use"}}}`, "message_delta"},
		{"thinking block", head + `"content_block":{"type":"thinking","thinking":"tool_use"}}`, "message_delta"},
		{"server_tool_use block", head + `"content_block":{"type":"server_tool_use","name":"tool_use"}}`, "message_delta"},
		{"redacted_thinking block", head + `"content_block":{"type":"redacted_thinking","data":"tool_use"}}`, "message_delta"},
		{"unknown block type", head + `"content_block":{"type":"vendor_block","detail":"tool_use"}}`, "message_delta"},
		{"finish whose stop_reason is tool_use", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`, "message_delta"},
		{"readable frame, unreadable index, no tool_use", `{"type":"message_delta","index":"zero","delta":{"stop_reason":"end_turn"}}`, "message_delta"},
		{"undecodable payload", `{"type":"message_delta","delta":{"stop_reason":"tool_use"`, "content_block_start"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nativeRoutedName(apiformat.SSEEvent{Event: "content_block_start", Data: tc.payload}); got != tc.want {
				t.Fatalf("a start event line must route this payload as %q, got %q", tc.want, got)
			}
		})
	}
}

// TestMessagesNative_ToolGateReaderStartLineDeclarationControls bounds the
// start-line rule by what the gate reads: a block of another type is no
// declaration, an undecodable payload still ends the stream, and a
// tool_use block is still decided on the start path.
func TestMessagesNative_ToolGateReaderStartLineDeclarationControls(t *testing.T) {
	const reason = "unreadable_tool_use_index"

	t.Run("a text block reading tool_use forwards", func(t *testing.T) {
		frame := ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"tool_use"}}`)
		g, logs := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+ccBashStopFrame+frame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
		before, beforeEnd := ccDiscardCount(), ccStreamEndValue(reason)

		out, err := io.ReadAll(g)

		ccAssertRunSwallowed(t, out, err, "bash", "toolu_1", "input_json_delta")
		if !g.active || g.removedCnt != 1 || !strings.Contains(string(out), frame) {
			t.Fatalf("a block of another type declares nothing: it must forward, and only the bash call count as removed (active %v, removed %d):\n%s", g.active, g.removedCnt, out)
		}
		ccAssertNoDiscard(t, logs, ccDiscardCount()-before)
		ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-beforeEnd)
	})

	t.Run("an undecodable payload ends the stream", func(t *testing.T) {
		// The string "tool_use" decoded before the undecodable bytes: the scan stops at it,
		// so only the typed decode's failure keeps the frame a declaration.
		const toolUseFirst = `{"type":"message_delta","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"UNREAD-BYPASS","pad":NaN}}}`
		for _, p := range append(ccUnreadBashStarts(), struct{ name, payload string }{"NaN literal after the type, payload type message_delta", toolUseFirst}) {
			g, logs := ccGateWithLog(ccUnreadBashStream(ccFrame("content_block_start", p.payload)), denyTool("bash"))
			before := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertStreamEnded(t, out, err, "bash", "toolu_1", "UNREAD-BYPASS", "input_json_delta", "message_stop")
			ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-before)
		}
	})

	t.Run("a tool_use block is decided", func(t *testing.T) {
		const payload = `{"type":"message_delta","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"TOOLUSE-BLOCK"}}}`
		g, logs := ccGateWithLog(ccSplitBashStream(ccFrame("content_block_start", payload)), denyTool("bash"))
		before := ccStreamEndValue(reason)

		out, err := io.ReadAll(g)

		ccAssertRunSwallowed(t, out, err, "bash", "toolu_1", "TOOLUSE-BLOCK", "input_json_delta")
		if !g.active || g.removedCnt != 1 {
			t.Fatalf("a tool_use block on a start event line must be decided by the gate as one removed run (active %v, removed %d):\n%s", g.active, g.removedCnt, out)
		}
		ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-before)
	})
}

// ccStrayToolUseStartLine are readable start-line frames the typed block
// decode rejects on a member of the wrong type while the scan still
// counts a "tool_use" string: a finish whose index cannot be read, which
// names no block, and a text block reading "tool_use".
func ccStrayToolUseStartLine() []struct{ name, data string } {
	return []struct{ name, data string }{
		{"a finish that names no block", `{"type":"message_delta","index":"zero","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}`},
		{"a text block reading tool_use", `{"type":"message_delta","index":"zero","content_block":{"type":"text","text":"tool_use"}}`},
	}
}

// ccAssertStrayToolUseForwards pins data — a readable start-line frame
// carrying a stray "tool_use" string — with nothing held or quarantined:
// it forwards unchanged, counts as no refusal and ends nothing.
func ccAssertStrayToolUseForwards(t *testing.T, data string) {
	t.Helper()
	const reason = "unreadable_tool_use_index"
	frame := ccFrame("content_block_start", data)
	g, logs := ccGateWithLog(ccMsgStartFrame+frame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
	before, beforeEnd := ccDiscardCount(), ccStreamEndValue(reason)

	out, err := io.ReadAll(g)

	if err != nil {
		t.Fatalf("a readable frame that names no tool_use block must not end the stream: %v", err)
	}
	if !g.active || g.removedCnt != 0 {
		t.Fatalf("a stray tool_use string must count as no refusal (active %v, removed %d):\n%s", g.active, g.removedCnt, out)
	}
	if !strings.Contains(string(out), frame) || len(logs.lines("native tool gate dropped an unreadable tool_use declaration")) != 0 {
		t.Fatalf("a stray tool_use string declares nothing: the frame must forward and be dropped as no declaration:\n%s", out)
	}
	ccAssertNoDiscard(t, logs, ccDiscardCount()-before)
	ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-beforeEnd)
}

// TestMessagesNative_ToolGateReaderStrayToolUseStringOnStartLineIsNoDeclaration
// pins that a readable start-line frame carrying a "tool_use" string is no
// declaration once the typed decode fails on another member: it is not
// refused as a nameless one, which ended the stream under an empty tool
// label. A run held at its arrival discards as a malformed frame and the
// frame swallows with it; a live quarantine still takes it, as it takes
// any frame it cannot attribute. A tool_use block the same member breaks
// is still refused, and the end carries the tool's own label.
func TestMessagesNative_ToolGateReaderStrayToolUseStringOnStartLineIsNoDeclaration(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	const finish = `{"type":"message_delta","index":"zero","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}`

	for _, p := range ccStrayToolUseStartLine() {
		t.Run("nothing held: "+p.name+" forwards", func(t *testing.T) { ccAssertStrayToolUseForwards(t, p.data) })
	}

	t.Run("a run is held: the frame swallows with it", func(t *testing.T) {
		g, logs := ccGateWithLog(ccMsgStartFrame+ccCalcStartFrame+ccFrame("content_block_start", finish)+ccCalcStopFrame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
		before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardMalformed)
		beforeEnd := ccStreamEndValue(reason)

		out, err := io.ReadAll(g)

		ccAssertRunSwallowed(t, out, err, "calculator", "2+2", `"index":"zero"`)
		if !g.active || g.removedCnt != 1 {
			t.Fatalf("only the run the frame broke must count as removed (active %v, removed %d):\n%s", g.active, g.removedCnt, out)
		}
		ccAssertDiscardReported(t, logs, "calculator", nativeDiscardMalformed,
			ccDiscardCount()-before, ccDiscardValue(nativeDiscardMalformed)-beforeReason)
		ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-beforeEnd)
	})

	t.Run("a denied index is still quarantined: the frame swallows", func(t *testing.T) {
		g, logs := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+ccFrame("content_block_start", finish)+ccBashStopFrame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
		before, beforeEnd := ccDiscardCount(), ccStreamEndValue(reason)

		out, err := io.ReadAll(g)

		ccAssertRunSwallowed(t, out, err, "bash", "toolu_1", `"index":"zero"`)
		ccAssertNoDiscard(t, logs, ccDiscardCount()-before)
		ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-beforeEnd)
	})

	t.Run("a tool_use block the same member breaks is still refused", func(t *testing.T) {
		const data = `{"type":"message_delta","index":"zero","content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"STRAY-CONTROL"}}}`
		g, logs := ccGateWithLog(ccSplitBashStream(ccFrame("content_block_start", data)), denyTool("bash"))
		beforeEnd := ccStreamEndValue(reason)

		out, err := io.ReadAll(g)

		ccAssertStreamEnded(t, out, err, "bash", "toolu_1", "STRAY-CONTROL", "TYPE-SPLIT-DELTA", "input_json_delta", "message_stop")
		ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-beforeEnd)
		if tool := logs.lines("native tool gate ended the stream fail-closed")[0].attrs["tool"]; tool != "bash" {
			t.Fatalf("the end must carry the refused tool's own label, got %q", tool)
		}
	})
}
