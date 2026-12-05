package cli

// Index-presence, folded-member and end-event regressions of the native
// tool gate: a block-protocol frame whose index is absent or null names
// no block and must not alias index zero; a declaration the typed decode
// cannot read still refuses under every casing of its block members; and
// an explicit end event keeps the relay's end.

import (
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// ccIndexlessMembers spell an index member that names no block.
var ccIndexlessMembers = []struct{ name, member string }{
	{"absent", ""},
	{"null", `,"index":null`},
}

// ccToolStart is a content_block_start of tool at wire index idx.
func ccToolStart(idx int, tool, id, input string) string {
	return ccFrame("content_block_start", `{"type":"content_block_start","index":`+strconv.Itoa(idx)+`,"content_block":{"type":"tool_use","id":"`+id+`","name":"`+tool+`","input":`+input+`}}`)
}

// ccToolStop is the content_block_stop of wire index idx.
func ccToolStop(idx int) string {
	return ccFrame("content_block_stop", `{"type":"content_block_stop","index":`+strconv.Itoa(idx)+`}`)
}

// TestMessagesNative_ToolGateReaderMissingDeclarationIndexEndsStream pins
// that a tool_use declaration without an index ends the stream: the gate
// cannot quarantine what the wire did not address, and aliasing it to
// zero would swallow the next real block there.
func TestMessagesNative_ToolGateReaderMissingDeclarationIndexEndsStream(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	for _, m := range ccIndexlessMembers {
		t.Run(m.name, func(t *testing.T) {
			decl := ccFrame("content_block_start", `{"type":"content_block_start"`+m.member+`,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"IDX-BYPASS"}}}`)
			g, logs := ccGateWithLog(ccMsgStartFrame+decl+ccToolStart(0, "calculator", "toolu_2", "{}")+ccDeltaFrame+ccStopFrame, denyTool("bash"))
			before := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertStreamEnded(t, out, err, "IDX-BYPASS", "toolu_1", "toolu_2")
			ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-before)
		})
	}
}

// TestMessagesNative_ToolGateReaderMissingStopIndexKeepsQuarantine pins
// that a stop naming no block cannot close the deny quarantine at zero:
// the decided denial's later argument bytes keep swallowing.
func TestMessagesNative_ToolGateReaderMissingStopIndexKeepsQuarantine(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	for _, m := range ccIndexlessMembers {
		t.Run(m.name, func(t *testing.T) {
			stop := ccFrame("content_block_stop", `{"type":"content_block_stop"`+m.member+`}`)
			g, logs := ccGateWithLog(ccMsgStartFrame+ccToolStart(0, "bash", "toolu_1", "{}")+stop+
				ccFrame("content_block_delta", ccAliasDelta(0, "IDX-LEAK"))+ccToolStop(0)+ccDeltaFrame+ccStopFrame, denyTool("bash"))
			before := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertRunSwallowed(t, out, err, "IDX-LEAK", "toolu_1")
			ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-before)
		})
	}
}

// TestMessagesNative_ToolGateReaderMissingStopIndexDiscardsHeldRun pins
// that a stop naming no block cannot resolve a held run: the run discards
// fail-closed and its later frames swallow, instead of a release followed
// by unguarded argument bytes streaming as orphans.
func TestMessagesNative_ToolGateReaderMissingStopIndexDiscardsHeldRun(t *testing.T) {
	for _, m := range ccIndexlessMembers {
		t.Run(m.name, func(t *testing.T) {
			stop := ccFrame("content_block_stop", `{"type":"content_block_stop"`+m.member+`}`)
			g, logs := ccGateWithLog(ccMsgStartFrame+ccToolStart(0, "calculator", "toolu_2", "{}")+stop+
				ccFrame("content_block_delta", ccAliasDelta(0, "IDX-LATE"))+ccToolStop(0)+ccDeltaFrame+ccStopFrame, denyTool("bash"))
			before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardMalformed)

			out, err := io.ReadAll(g)

			ccAssertRunSwallowed(t, out, err, "toolu_2", "IDX-LATE", "input_json_delta")
			ccAssertDiscardReported(t, logs, "calculator", nativeDiscardMalformed, ccDiscardCount()-before, ccDiscardValue(nativeDiscardMalformed)-beforeReason)
		})
	}
}

// TestMessagesNative_ToolGateReaderMissingDeltaIndexDiscardsHeldRun pins
// that a delta naming no block neither accumulates into a held run at
// zero nor streams raw beside a run held elsewhere.
func TestMessagesNative_ToolGateReaderMissingDeltaIndexDiscardsHeldRun(t *testing.T) {
	cases := []struct {
		name, held, delta, stop, marker string
	}{
		{"absent index accumulates into the run at zero", ccToolStart(0, "calculator", "toolu_2", "{}"),
			ccFrame("content_block_delta", `{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"IDX-ACC\"}"}}`), ccToolStop(0), "IDX-ACC"},
		{"null index beside a run held elsewhere", ccToolStart(2, "calculator", "toolu_2", "{}"),
			ccFrame("content_block_delta", `{"type":"content_block_delta","index":null,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"IDX-STRAY\"}"}}`), ccToolStop(2), "IDX-STRAY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, logs := ccGateWithLog(ccMsgStartFrame+tc.held+tc.delta+tc.stop+ccDeltaFrame+ccStopFrame, denyTool("bash"))
			before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardMalformed)

			out, err := io.ReadAll(g)

			ccAssertRunSwallowed(t, out, err, "toolu_2", tc.marker)
			ccAssertDiscardReported(t, logs, "calculator", nativeDiscardMalformed, ccDiscardCount()-before, ccDiscardValue(nativeDiscardMalformed)-beforeReason)
		})
	}
}

// TestMessagesNative_ToolGateReaderIndexZeroControls is the control for
// the presence rule: a real index zero and its exact numeric-string
// spelling address block zero and are refused or swallowed as usual.
func TestMessagesNative_ToolGateReaderIndexZeroControls(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	for _, idx := range []string{"0", `"0"`} {
		t.Run(idx, func(t *testing.T) {
			start := ccFrame("content_block_start", `{"type":"content_block_start","index":`+idx+`,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`)
			g, logs := ccGateWithLog(ccMsgStartFrame+start+ccFrame("content_block_delta", ccAliasDelta(0, "IDX-CTRL"))+ccToolStop(0)+ccDeltaFrame+ccStopFrame, denyTool("bash"))
			before := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertRunSwallowed(t, out, err, "toolu_1", "IDX-CTRL")
			ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-before)
		})
	}
}

// ccFoldReadFrames carry a bash declaration whose block member rides a
// case-folded key next to a member the tagged decode cannot read: the
// gate must refuse it under the folded reading, not clear it because no
// exact "content_block" or "type" key exists.
var ccFoldReadFrames = []struct{ name, frame string }{
	{"case-folded content_block on an unreadable start", ccFrame("content_block_start", `{"type":"content_block_start","index":"zero","Content_Block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-BYPASS"}}}`)},
	{"case-folded block type on an unreadable start", ccFrame("content_block_start", `{"type":"content_block_start","index":"zero","content_block":{"TYPE":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-BYPASS"}}}`)},
}

// TestMessagesNative_ToolGateReaderFoldedDeclarationIsRefused is the
// reader-level pin of ccFoldReadFrames: the declaration ends the stream
// (its index is unreadable) and is reported.
func TestMessagesNative_ToolGateReaderFoldedDeclarationIsRefused(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	for _, tc := range ccFoldReadFrames {
		t.Run(tc.name, func(t *testing.T) {
			g, logs := ccGateWithLog(ccMsgStartFrame+tc.frame+ccFrame("content_block_delta", ccAliasDelta(0, "FOLD-LEAK"))+ccStopFrame, denyTool("bash"))
			before := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertStreamEnded(t, out, err, "FOLD-BYPASS", "FOLD-LEAK", "toolu_1")
			ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-before)
		})
	}
}

// TestMessagesNative_ToolPolicySSEFoldedDeclarationRefused pins the same
// refusal through the full relay: no byte of the folded declaration or
// its arguments reaches the client, and the relay closes with one error
// terminal.
func TestMessagesNative_ToolPolicySSEFoldedDeclarationRefused(t *testing.T) {
	for _, tc := range ccFoldReadFrames {
		t.Run(tc.name, func(t *testing.T) {
			server := ccNativeSSEUpstream(t, []string{
				ccMsgStartFrame, tc.frame,
				ccFrame("content_block_delta", ccAliasDelta(0, "UNREAD-BYPASS")),
				ccToolStop(0), ccDeltaFrame, ccStopFrame,
			})
			defer server.Close()
			gw := nativeMessagesGateway(t, server.URL)
			gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

			body := ccSSEBody(t, gw, ccStreamRequest)

			if strings.Contains(body, "FOLD-BYPASS") {
				t.Fatalf("a folded declaration must not reach the client:\n%s", body)
			}
			ccAssertUnreadableRelayEnded(t, body)
		})
	}
}

// TestMessagesNative_ToolPolicySSEUnreadTailClosesStream pins the scan's
// whole-record rule through the full relay: a record whose legal prefix
// is followed by illegal bytes, or that carries a decoded "tool_use"
// string ahead of an invalid literal, ends the stream on the ping,
// unknown, finish and terminal routes, and the relay closes with one
// error terminal.
func TestMessagesNative_ToolPolicySSEUnreadTailClosesStream(t *testing.T) {
	for _, tc := range ccHostileTailFrames {
		t.Run(tc.name, func(t *testing.T) {
			server := ccNativeSSEUpstream(t, []string{ccMsgStartFrame, ccBashStartFrame, ccBashStopFrame, ccFrame(tc.event, tc.payload), ccStopFrame})
			defer server.Close()
			gw := nativeMessagesGateway(t, server.URL)
			gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

			body := ccSSEBody(t, gw, ccStreamRequest)
			frames := ccNativeFrames(t, body)

			if strings.Contains(body, tc.marker) || ccCountType(frames, "error") != 1 || ccCountType(frames, "message_stop") != 0 {
				t.Fatalf("an unreadable tail must end the stream before any of its bytes, marker %q:\n%s", tc.marker, body)
			}
		})
	}
}

// TestMessagesNative_ToolGateReaderAmbiguousTypeOnEndEventKeepsTerminal
// pins how a frame whose type spellings disagree rides an explicit end
// event: the relay ends its drain there, so the gate forwards the end and
// resolves an open run fail-closed instead of hiding it; a declaration on
// that line is still refused.
func TestMessagesNative_ToolGateReaderAmbiguousTypeOnEndEventKeepsTerminal(t *testing.T) {
	const reason = "unreadable_tool_use_index"

	t.Run("end forwards", func(t *testing.T) {
		terminal := ccFrame("message_stop", `{"type":"content_block_delta","Type":"message_stop","tag":"TERM-MARKER"}`)
		g, logs := ccGateWithLog(ccMsgStartFrame+ccToolStart(0, "calculator", "toolu_2", "{}")+terminal, denyTool("bash"))
		before, beforeReason, beforeEnd := ccDiscardCount(), ccDiscardValue(nativeDiscardTerminalInRun), ccStreamEndValue(reason)

		out, err := io.ReadAll(g)

		if err != nil || !strings.Contains(string(out), terminal) {
			t.Fatalf("an explicit end event must reach the relay as sent, err=%v:\n%s", err, out)
		}
		ccAssertDiscardReported(t, logs, "calculator", nativeDiscardTerminalInRun, ccDiscardCount()-before, ccDiscardValue(nativeDiscardTerminalInRun)-beforeReason)
		ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-beforeEnd)
	})

	t.Run("declaration refused", func(t *testing.T) {
		terminal := ccFrame("message_stop", `{"type":"message_stop","Type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"TERM-BYPASS"}}}`)
		g, _ := ccGateWithLog(ccMsgStartFrame+terminal+ccStopFrame, denyTool("bash"))

		out, err := io.ReadAll(g)

		if !strings.Contains(string(out), ccStopFrame) || strings.Contains(string(out), "TERM-BYPASS") || strings.Contains(string(out), "toolu_1") {
			t.Fatalf("a declaration on an end event line must be refused while the stream goes on, err=%v:\n%s", err, out)
		}
	})
}
