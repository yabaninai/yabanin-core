package cli

// Regressions for two readings of one wire record: a payload the scan
// cannot read through to its end is never forwarded, and a decision-bearing
// member spelled more than once (case-insensitively) is refused instead of
// gated under the one reading the tagged decode picks while a client reads
// another.

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// ccHostileTailFrames are records the scan must not vouch for, each on a
// route that forwards a payload it read through: a legal prefix followed by
// illegal trailing bytes, and a decoded "tool_use" string ahead of an
// invalid literal.
var ccHostileTailFrames = []struct{ name, event, payload, marker string }{
	{"ping: legal prefix then illegal tail", "ping", `{"type":"ping"} TAIL-MARKER`, "TAIL-MARKER"},
	{"unknown event: legal prefix then illegal tail", "weird_event", `{"type":"ping"} TAIL-MARKER`, "TAIL-MARKER"},
	{"finish: legal prefix then illegal tail", "message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}} TAIL-MARKER`, "TAIL-MARKER"},
	{"terminal: legal prefix then illegal tail", "message_stop", `{"type":"message_stop"} TAIL-MARKER`, "TAIL-MARKER"},
	{"ping: tool_use string before an invalid literal", "ping", `{"type":"ping","note":"tool_use","pad":NaN}`, "NaN"},
	{"finish: tool_use string before an invalid literal", "message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"pad":NaN}`, "NaN"},
	{"terminal: tool_use string before an invalid literal", "message_stop", `{"type":"message_stop","note":"tool_use","pad":NaN}`, "NaN"},
}

// TestMessagesNative_ToolGateReaderUnreadThroughTailEndsStream pins that
// the unreadable-payload rule covers the WHOLE record: bytes past the
// first top-level value, and bytes past the first decoded "tool_use"
// string, are still unread bytes. On the ping, unknown, finish and
// terminal routes such a frame ends the stream instead of forwarding.
func TestMessagesNative_ToolGateReaderUnreadThroughTailEndsStream(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	for _, tc := range ccHostileTailFrames {
		t.Run(tc.name, func(t *testing.T) {
			stream := ccMsgStartFrame + ccBashStartFrame + ccBashStopFrame + ccFrame(tc.event, tc.payload)
			g, logs := ccGateWithLog(stream, denyTool("bash"))
			before := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertStreamEnded(t, out, err, tc.marker)
			ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-before)
		})
	}
}

// TestMessagesNative_ToolGateReaderReadableTailControl is the control: a
// payload the scan reads through to its end forwards on the same routes
// even when it carries a harmless "tool_use" string. The stream-end
// counter is seeded first, so a passing read cannot lean on a zero
// baseline.
func TestMessagesNative_ToolGateReaderReadableTailControl(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	frames := []struct{ event, payload string }{
		{"ping", `{"type":"ping","note":"tool_use"}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"note":"tool_use"}`},
		{"message_stop", `{"type":"message_stop","note":"tool_use"}`},
	}
	for _, tc := range frames {
		t.Run(tc.event, func(t *testing.T) {
			frame := ccFrame(tc.event, tc.payload)
			g, logs := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+ccBashStopFrame+frame, denyTool("bash"))
			metrics.SilentFailure(nativeStreamEndPlace, reason)
			before := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			if err != nil || !strings.Contains(string(out), frame) {
				t.Fatalf("a payload the scan read through must forward unchanged, err=%v:\n%s", err, out)
			}
			ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-before)
		})
	}
}

// ccAliasedStartBlocks spell a tool_use declaration so that the tagged
// decode reads an allowed or non-executable member while an exact-key or
// first-wins client reads a denied tool_use.
var ccAliasedStartBlocks = []struct{ name, block string }{
	{"case-folded name shadows a denied name", `{"type":"tool_use","id":"toolu_1","name":"bash","NAME":"calculator","input":{}}`},
	{"case-folded type shadows tool_use", `{"type":"tool_use","TYPE":"text","id":"toolu_1","name":"bash","input":{}}`},
	{"duplicate name, denied first", `{"type":"tool_use","id":"toolu_1","name":"bash","name":"calculator","input":{}}`},
}

// TestMessagesNative_ToolGateReaderAliasedStartMemberRefused pins that a
// start whose decision-bearing members carry more than one spelling is
// refused as a declaration: nothing of the run reaches the client, the
// stream completes, and no stream end is reported.
func TestMessagesNative_ToolGateReaderAliasedStartMemberRefused(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	for _, tc := range ccAliasedStartBlocks {
		t.Run(tc.name, func(t *testing.T) {
			g, logs := ccGateWithLog(ccMsgStartFrame+
				ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":`+tc.block+`}`)+
				ccFrame("content_block_delta", ccAliasDelta(0, "ALIAS-MARKER"))+
				ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`)+
				ccDeltaFrame+ccStopFrame, denyTool("bash"))
			before := ccStreamEndValue(reason)

			out, err := io.ReadAll(g)

			ccAssertRunSwallowed(t, out, err, "toolu_1", "ALIAS-MARKER", "input_json_delta")
			ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-before)
		})
	}
}

// ccAliasDelta is one input_json_delta for wire index idx.
func ccAliasDelta(idx int, marker string) string {
	return `{"type":"content_block_delta","index":` + strconv.Itoa(idx) + `,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"` + marker + `\"}"}}`
}

// TestMessagesNative_ToolGateReaderSingleSpellingStartControl is the
// control for the alias rule: each decision-bearing member spelled once,
// the allowed run delivers whole and the denied one swallows.
func TestMessagesNative_ToolGateReaderSingleSpellingStartControl(t *testing.T) {
	start := ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}}}`)
	delta := ccFrame("content_block_delta", ccAliasDelta(0, "ALLOWED-MARKER"))
	stop := ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`)

	t.Run("allowed", func(t *testing.T) {
		g, logs := ccGateWithLog(ccMsgStartFrame+start+delta+stop+ccDeltaFrame+ccStopFrame, denyTool("bash"))
		out, err := io.ReadAll(g)

		if err != nil || !strings.Contains(string(out), start+delta+stop) || g.removedCnt != 0 {
			t.Fatalf("a single-spelling allowed run must deliver whole, err=%v:\n%s", err, out)
		}
		ccAssertNoStreamEnd(t, logs, 0)
	})

	t.Run("denied", func(t *testing.T) {
		g, logs := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
		out, err := io.ReadAll(g)

		if err != nil || g.removedCnt != 1 || strings.Contains(string(out), "toolu_1") {
			t.Fatalf("a single-spelling denied run must drop once, err=%v:\n%s", err, out)
		}
		ccAssertNoStreamEnd(t, logs, 0)
	})
}

// TestMessagesNative_ToolGateReaderAliasedDeltaIndexSwallows pins that a
// delta whose index carries two spellings cannot ride past a decided
// denial: the tagged decode reads the later index (0, not quarantined),
// the quarantine holds the earlier one (1), and the frame's argument
// bytes must not surface.
func TestMessagesNative_ToolGateReaderAliasedDeltaIndexSwallows(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	delta := ccFrame("content_block_delta", `{"type":"content_block_delta","index":1,"INDEX":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"ALIAS-LEAK\"}"}}`)
	g, logs := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+delta+ccBashStopFrame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
	before := ccStreamEndValue(reason)

	out, err := io.ReadAll(g)

	if err != nil || strings.Contains(string(out), "ALIAS-LEAK") {
		t.Fatalf("a delta the quarantine must hold may not surface, err=%v:\n%s", err, out)
	}
	ccAssertNoStreamEnd(t, logs, ccStreamEndValue(reason)-before)
}

// ccAliasedReplies are buffered replies whose decision-bearing members
// carry more than one spelling: the tagged decode reads an allowed name
// (or no block at all) where an exact-key or first-wins client reads a
// denied bash call.
var ccAliasedReplies = []struct{ name, reply, marker string }{
	{"block name shadowed by a case-folded alias", `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"bash","NAME":"calculator","input":{"cmd":"ALIAS-CMD"}}],"stop_reason":"tool_use"}`, "ALIAS-CMD"},
	{"duplicate content", `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"ALIAS-CMD"}}],"content":[],"stop_reason":"end_turn"}`, "ALIAS-CMD"},
}

// TestMessagesNative_ToolPolicyJSONAliasedMemberWithheld pins the JSON
// surface of the alias rule: a reply with a decision-bearing member
// spelled more than once is withheld as undecodable, never filtered under
// one reading and released with bytes a client reads under another.
func TestMessagesNative_ToolPolicyJSONAliasedMemberWithheld(t *testing.T) {
	for _, tc := range ccAliasedReplies {
		t.Run(tc.name, func(t *testing.T) {
			rec, _ := ccPostNativeJSON(t, tc.reply, denyTool("bash"))

			if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), tc.marker) {
				t.Fatalf("an aliased reply must be withheld as undecodable (502), got %d %s", rec.Code, rec.Body.String())
			}
		})
	}

	t.Run("single spelling is filtered", func(t *testing.T) {
		rec, _ := ccPostNativeJSON(t, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"ALIAS-CMD"}}],"stop_reason":"tool_use"}`, denyTool("bash"))

		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "ALIAS-CMD") || !strings.Contains(rec.Body.String(), `"stop_reason":"end_turn"`) {
			t.Fatalf("a single-spelling denied call must be stripped from a served reply, got %d %s", rec.Code, rec.Body.String())
		}
	})
}

// TestMessagesNative_ToolPolicySSEAliasedMemberRefused pins the alias rule
// through the full relay: no byte of a start whose decision-bearing
// members carry two spellings reaches the client, nor of a delta whose two
// index spellings straddle a decided denial, and each stream completes
// with the all-denied finish repair.
func TestMessagesNative_ToolPolicySSEAliasedMemberRefused(t *testing.T) {
	streams := []struct{ name, stream, marker string }{
		{"delta index straddling the denial", ccMsgStartFrame + ccBashStartFrame +
			ccFrame("content_block_delta", `{"type":"content_block_delta","index":1,"INDEX":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"ALIAS-LEAK\"}"}}`) +
			ccBashStopFrame + ccDeltaFrame + ccStopFrame, "ALIAS-LEAK"},
	}
	for _, tc := range ccAliasedStartBlocks {
		streams = append(streams, struct{ name, stream, marker string }{tc.name, ccMsgStartFrame +
			ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":`+tc.block+`}`) +
			ccFrame("content_block_delta", ccAliasDelta(0, "ALIAS-MARKER")) + ccToolStop(0) + ccDeltaFrame + ccStopFrame, "ALIAS-MARKER"})
	}
	for _, tc := range streams {
		t.Run(tc.name, func(t *testing.T) {
			server := ccNativeSSEUpstream(t, []string{tc.stream})
			defer server.Close()
			gw := nativeMessagesGateway(t, server.URL)
			gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

			body := ccSSEBody(t, gw, ccStreamRequest)

			for _, marker := range []string{"bash", "toolu_1", tc.marker} {
				if strings.Contains(body, marker) {
					t.Fatalf("a member spelled twice must not reach the client (%q found):\n%s", marker, body)
				}
			}
			frames := ccNativeFrames(t, body)
			ccAssertSSESingleFinish(t, frames)
			ccAssertSSEStopReason(t, frames, "end_turn")
		})
	}
}
