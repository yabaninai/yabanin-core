package cli

// Activation scan of the stream tool gate: the gate forwards frames
// verbatim until a payload declares a tool_use, so the scan must never
// report "no declaration" for a payload a client decodes but the scan
// itself could not read through.

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// ccOverflowStart is a bash tool_use declaration preceded by a number
// beyond float64 range: valid JSON that clients decode and the typed
// block decode reads, but that a float64-converting token walk stops on
// before it reaches the block type.
const ccOverflowStart = `{"n":1e400,"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"OVERFLOW-BYPASS"}}}`

// ccAssertDeniedStartGated pins the delivered bytes of a stream whose
// bash start frame was gated: nothing of the run, the all-denied finish
// repair, and a stream that completed normally.
func ccAssertDeniedStartGated(t *testing.T, out, err string) {
	t.Helper()
	for _, marker := range []string{"bash", "toolu_1", "OVERFLOW-BYPASS"} {
		if strings.Contains(out, marker) {
			t.Fatalf("a denied tool_use declaration must not stream un-gated (%q found)%s:\n%s", marker, err, out)
		}
	}
	if !strings.Contains(out, `"stop_reason":"end_turn"`) {
		t.Fatalf("the all-denied finish must rewrite to end_turn:\n%s", out)
	}
}

// TestMessagesNative_ToolGateScanNativeToolUse pins the activation scan
// on the payloads that decide it: it reads decoded values, keeps numbers
// exact, and reports a payload it could not read through instead of
// concluding that no declaration exists.
func TestMessagesNative_ToolGateScanNativeToolUse(t *testing.T) {
	t.Run("closing delimiter is not a declaration", assertClosingDelimiterNotToolUse)
	deep := `{"pad":` + strings.Repeat("[", 10001) + strings.Repeat("]", 10001) + `,"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash"}}`
	cases := []struct {
		name    string
		payload string
		toolUse bool
		unread  bool
	}{
		{"number beyond float64 range before the declaration", ccOverflowStart, true, false},
		{"escaped block type", `{"content_block":{"type":"tool_\u0075se"}}`, true, false},
		{"no tool_use value", `{"type":"content_block_delta","delta":{"type":"input_json_delta"}}`, false, false},
		{"truncated before the declaration", `{"type":"content_block_start","content_block":{"type":"tool_`, false, true},
		{"nesting past the decoder's depth limit before the declaration", deep, false, true},
		{"scalar payload", `"tool_use"`, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			toolUse, unread := scanNativeToolUse([]byte(tc.payload))
			if toolUse != tc.toolUse || unread != tc.unread {
				t.Fatalf("scanNativeToolUse = (tool_use %v, unread %v), want (%v, %v)", toolUse, unread, tc.toolUse, tc.unread)
			}
			if got := declaresNativeToolUse([]byte(tc.payload)); got != (tc.toolUse || tc.unread) {
				t.Fatalf("declaresNativeToolUse = %v, want %v", got, tc.toolUse || tc.unread)
			}
			if got := decodedNativeToolUse([]byte(tc.payload)); got != tc.toolUse {
				t.Fatalf("decodedNativeToolUse = %v, want %v", got, tc.toolUse)
			}
		})
	}
}

func assertClosingDelimiterNotToolUse(t *testing.T) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(`[]`))
	if _, err := dec.Token(); err != nil {
		t.Fatal(err)
	}
	if found, unread := scanToolUseValue(dec); found || unread {
		t.Fatalf("closing delimiter gave (tool_use %v, unread %v)", found, unread)
	}
}

// TestMessagesNative_ToolGateReaderOverflowNumberDoesNotHideDeclaration
// pins the reader: a number beyond float64 range ahead of the block type
// must not keep the gate inert, so the denied declaration still drops
// with its run and counts once. The same payload with an ordinary number
// is the control.
func TestMessagesNative_ToolGateReaderOverflowNumberDoesNotHideDeclaration(t *testing.T) {
	cases := []struct{ name, start string }{
		{"number beyond float64 range before the declaration", ccOverflowStart},
		{"control: ordinary number", strings.Replace(ccOverflowStart, `"n":1e400`, `"n":1`, 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := ccDeniedValue("bash")
			g, _ := ccGateWithLog("event: content_block_start\ndata: "+tc.start+"\n\n"+ccDeltaFrame+ccStopFrame, denyTool("bash"))

			out, err := io.ReadAll(g)

			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if !g.active {
				t.Fatalf("the declaration must activate the gate")
			}
			ccAssertDeniedStartGated(t, string(out), "")
			if d := ccDeniedValue("bash") - before; d != 1 {
				t.Fatalf("the denial must count exactly once, got %v", d)
			}
		})
	}
}

// TestMessagesNative_ToolPolicySSEOverflowNumberDoesNotHideDeclaration
// pins the same through the full relay: the client's stream carries no
// frame of the denied run and closes with the all-denied finish repair.
func TestMessagesNative_ToolPolicySSEOverflowNumberDoesNotHideDeclaration(t *testing.T) {
	server := ccNativeSSEUpstream(t, []string{
		ccMsgStartFrame,
		"event: content_block_start\ndata: " + ccOverflowStart + "\n\n",
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"x\":1}"}}`),
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":0}`),
		ccDeltaFrame, ccStopFrame,
	})
	defer server.Close()
	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	body := ccSSEBody(t, gw, ccStreamRequest)

	for _, marker := range []string{"bash", "toolu_1", "OVERFLOW-BYPASS", "input_json_delta"} {
		if strings.Contains(body, marker) {
			t.Fatalf("a denied tool_use declaration must not stream un-gated (%q found):\n%s", marker, body)
		}
	}
	frames := ccNativeFrames(t, body)
	ccAssertSSESingleFinish(t, frames)
	ccAssertSSEStopReason(t, frames, "end_turn")
}
