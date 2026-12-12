package cli

// Stream-end parity between the tool gate and the relay: the relay stops
// draining on exactly the events its own classification names (the event
// field first, one leading space stripped), so a frame the gate alone
// read as the response's end must not settle the gate — a decided
// denial's later frames would then stream. The org-isolation control
// rides the same full relay.

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// ccDeniedValue reads the per-tool denial counter of the reader-level
// gate's org (org-1).
func ccDeniedValue(tool string) float64 {
	return testutil.ToFloat64(metrics.ToolPolicyDeniedTotal.WithLabelValues("org-1", tool))
}

// ccDeniedBashRun renders a bash tool_use run at wire index idx: the
// declaration, an input_json_delta carrying marker, and the block's stop.
func ccDeniedBashRun(idx, marker string) [3]string {
	return [3]string{
		ccFrame("content_block_start", `{"type":"content_block_start","index":`+idx+`,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`),
		ccFrame("content_block_delta", `{"type":"content_block_delta","index":`+idx+`,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"`+marker+`\"}"}}`),
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":`+idx+`}`),
	}
}

// ccNonTerminalFrames are frames that end the response only for a reader
// that classifies them differently from the relay: a payload type the
// event line contradicts, and an event name a whitespace-trimming reader
// would match.
func ccNonTerminalFrames() []struct{ name, frame string } {
	return []struct{ name, frame string }{
		{"payload type error under a ping event line", "event: ping\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"x\"}}\n\n"},
		{"message_stop event name with a trailing space", "event: message_stop \ndata: {\"type\":\"ping\"}\n\n"},
	}
}

// ccAssertDenialHeld pins the delivered bytes of a stream whose decided
// bash denial outlived tc.name: no frame of the run, the all-denied
// finish repair, and a completed response.
func ccAssertDenialHeld(t *testing.T, out, name string) {
	t.Helper()
	for _, marker := range []string{"bash", "toolu_1", "input_json_delta", "DENIED-LEAK"} {
		if strings.Contains(out, marker) {
			t.Fatalf("no frame of a decided-deny run may surface after %s (%q found):\n%s", name, marker, out)
		}
	}
	if !strings.Contains(out, `"stop_reason":"end_turn"`) || !strings.Contains(out, `"type":"message_stop"`) {
		t.Fatalf("the stream must complete with the all-denied finish repair:\n%s", out)
	}
}

// TestMessagesNative_ToolGateReaderDenialOutlivesNonTerminalFrame pins
// the deny quarantine against a frame the relay keeps draining past: the
// decided-deny run's later deltas and stops still swallow, the gate has
// activated, the denial counted once, and the stream completes normally.
func TestMessagesNative_ToolGateReaderDenialOutlivesNonTerminalFrame(t *testing.T) {
	for _, tc := range ccNonTerminalFrames() {
		t.Run(tc.name, func(t *testing.T) {
			run := ccDeniedBashRun("0", "DENIED-LEAK")
			before := ccDeniedValue("bash")
			g, _ := ccGateWithLog(ccMsgStartFrame+run[0]+tc.frame+run[1]+run[2]+ccDeltaFrame+ccStopFrame, denyTool("bash"))

			out, err := io.ReadAll(g)

			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if !g.active {
				t.Fatalf("the denied declaration must activate the gate")
			}
			ccAssertDenialHeld(t, string(out), tc.name)
			if !strings.Contains(string(out), tc.frame) {
				t.Fatalf("the relay forwards this frame, so the gate must forward it too:\n%s", out)
			}
			if d := ccDeniedValue("bash") - before; d != 1 {
				t.Fatalf("the denial must count exactly once, got %v", d)
			}
		})
	}
}

// TestMessagesNative_ToolPolicySSEDenialOutlivesNonTerminalFrame pins
// the same through the full relay: no byte of the decided-deny run
// reaches the client after a frame the relay does not end the stream on.
func TestMessagesNative_ToolPolicySSEDenialOutlivesNonTerminalFrame(t *testing.T) {
	textAtTwo := ccFrame("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}`)
	one := ccDeniedBashRun("1", "DENIED-LEAK")
	zero := ccDeniedBashRun("0", "DENIED-LEAK")
	nonTerminal := ccNonTerminalFrames()
	cases := []struct {
		name   string
		frames []string
	}{
		{
			nonTerminal[0].name,
			[]string{ccMsgStartFrame, ccTextStartFrame, one[0], textAtTwo, nonTerminal[0].frame, one[1], one[2], ccDeltaFrame, ccStopFrame},
		},
		{
			nonTerminal[1].name,
			[]string{ccMsgStartFrame, zero[0], nonTerminal[1].frame, zero[1], zero[2], ccDeltaFrame, ccStopFrame},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := ccNativeSSEUpstream(t, tc.frames)
			defer server.Close()
			gw := nativeMessagesGateway(t, server.URL)
			gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

			body := ccSSEBody(t, gw, ccStreamRequest)

			ccAssertDenialHeld(t, body, tc.name)
			frames := ccNativeFrames(t, body)
			ccAssertSSESingleFinish(t, frames)
			ccAssertSSEStopReason(t, frames, "end_turn")
		})
	}
}

// TestMessagesNative_ToolGateReaderDenialOutlivesEndFrame pins the
// quarantine at a real end frame: the relay stops draining there (see
// TestMessagesNative_ToolPolicySSERealTerminalDeliversNothingAfter), so
// only the reader can observe what follows — and it must emit nothing of
// the decided-deny run, whatever end frame passed before.
func TestMessagesNative_ToolGateReaderDenialOutlivesEndFrame(t *testing.T) {
	run := ccDeniedBashRun("0", "DENIED-LEAK")
	g, _ := ccGateWithLog(ccMsgStartFrame+run[0]+ccStopFrame+run[1]+run[2]+ccDeltaFrame+ccStopFrame, denyTool("bash"))

	out, err := io.ReadAll(g)

	if err != nil {
		t.Fatalf("read: %v", err)
	}
	ccAssertDenialHeld(t, string(out), "a real message_stop")
	if n := strings.Count(string(out), `"type":"message_stop"`); n != 2 {
		t.Fatalf("the reader forwards the two real terminals it was given, got %d:\n%s", n, out)
	}
}

// TestMessagesNative_ToolGateReaderHeldRunSurvivesNonTerminalFrame pins
// the held run's side of the same parity: a frame the relay keeps
// draining past must not resolve an open allowed run, so the run still
// releases whole at its own stop and nothing is reported discarded.
func TestMessagesNative_ToolGateReaderHeldRunSurvivesNonTerminalFrame(t *testing.T) {
	for _, tc := range ccNonTerminalFrames() {
		t.Run(tc.name, func(t *testing.T) {
			g, logs := ccGateWithLog(ccMsgStartFrame+ccCalcStartFrame+tc.frame+ccCalcDeltaFrame+ccCalcStopFrame+ccDeltaFrame+ccStopFrame, denyTool("bash"))

			out, err := io.ReadAll(g)

			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if !strings.Contains(string(out), "calculator") || !strings.Contains(string(out), `\"expr\":\"2+2\"`) {
				t.Fatalf("a frame the relay keeps draining past must not resolve the held run:\n%s", out)
			}
			ccAssertNoDiscard(t, logs, 0)
		})
	}
}

// ccRouteDeniedOrg is the organization the route fixtures admit: a denial
// counted through the full relay lands under it.
const ccRouteDeniedOrg = "org-test"

// ccRouteDeniedValue reads the per-tool denial counter as the full relay
// counts it (the route fixtures' organization).
func ccRouteDeniedValue(tool string) float64 {
	return testutil.ToFloat64(metrics.ToolPolicyDeniedTotal.WithLabelValues(ccRouteDeniedOrg, tool))
}

// TestMessagesNative_ToolPolicySSERealTerminalDeliversNothingAfter is
// the control for the non-terminal frames: after a real message_stop the
// relay ends the stream, so neither a denied run's later delta nor a ping
// that is deliverable on its own reaches the client. The same ping placed
// after a frame the relay keeps draining past does reach it.
func TestMessagesNative_ToolPolicySSERealTerminalDeliversNothingAfter(t *testing.T) {
	run := ccDeniedBashRun("0", "AFTER-TERMINAL")
	ping := ccFrame("ping", `{"type":"ping","note":"AFTER-TERMINAL"}`)
	post := func(end string) string {
		server := ccNativeSSEUpstream(t, []string{ccMsgStartFrame, run[0], end, run[1], ping})
		defer server.Close()
		gw := nativeMessagesGateway(t, server.URL)
		gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)
		return ccSSEBody(t, gw, ccStreamRequest)
	}

	t.Run("real message_stop", func(t *testing.T) {
		before := ccRouteDeniedValue("bash")
		body := post(ccStopFrame)

		for _, marker := range []string{"bash", "toolu_1", "input_json_delta", "AFTER-TERMINAL"} {
			if strings.Contains(body, marker) {
				t.Fatalf("nothing after a real terminal may reach the client (%q found):\n%s", marker, body)
			}
		}
		if n := ccCountType(ccNativeFrames(t, body), "message_stop"); n != 1 {
			t.Fatalf("exactly one message_stop expected, got %d:\n%s", n, body)
		}
		if d := ccRouteDeniedValue("bash") - before; d != 1 {
			t.Fatalf("the declared denial counts once, got %v", d)
		}
	})

	t.Run("frame the relay drains past", func(t *testing.T) {
		if body := post(ccNonTerminalFrames()[0].frame); !strings.Contains(body, ping) {
			t.Fatalf("without a real terminal ahead of it the same ping must deliver:\n%s", body)
		}
	})
}

// TestMessagesNative_ToolGateReaderRedeclaredDenialStaysSwallowed is the
// control that bounds the leak class: a denied index re-declared after a
// non-terminal frame is decided again, so the quarantine alone carries
// the denial whenever the re-declaration does not arrive.
func TestMessagesNative_ToolGateReaderRedeclaredDenialStaysSwallowed(t *testing.T) {
	run := ccDeniedBashRun("0", "DENIED-LEAK")
	g, _ := ccGateWithLog(ccMsgStartFrame+run[0]+ccNonTerminalFrames()[0].frame+run[0]+run[1]+run[2]+ccDeltaFrame+ccStopFrame, denyTool("bash"))

	out, err := io.ReadAll(g)

	if err != nil {
		t.Fatalf("read: %v", err)
	}
	ccAssertDenialHeld(t, string(out), "a re-declared denied index")
}

// TestMessagesNative_ToolPolicySSEOrgIsolated pins the tenant boundary
// on the stream gate: a deny row scoped to org-1 removes org-1's bash
// run, leaves org-2's stream byte-identical, and still gates org-1 after
// the ungated stream crossed the shared engine.
func TestMessagesNative_ToolPolicySSEOrgIsolated(t *testing.T) {
	frames := []string{ccMsgStartFrame, ccBashStartFrame, ccBashDeltaFrame, ccBashStopFrame, ccDeltaFrame, ccStopFrame}
	server := ccNativeSSEUpstream(t, frames)
	defer server.Close()
	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&orgLoader{byOrg: map[string][]toolpolicy.Policy{"org-1": {denyTool("bash")}}}, time.Minute)
	post := func(org string) string {
		gw.auth = NewAuthMiddleware(config.Gateway{AuthMode: "strict", APIKey: "test-key"}, newTestResolver(org, nil))
		return ccSSEBody(t, gw, ccStreamRequest)
	}

	if scoped := post("org-1"); strings.Contains(scoped, "bash") || strings.Contains(scoped, "toolu_1") {
		t.Fatalf("org-1 must be gated:\n%s", scoped)
	}
	if other := post("org-2"); other != strings.Join(frames, "") {
		t.Fatalf("org-2 must see the stream byte-identically:\n%s", other)
	}
	if again := post("org-1"); strings.Contains(again, "bash") || strings.Contains(again, "toolu_1") {
		t.Fatalf("org-1 must stay gated after the org-2 stream:\n%s", again)
	}
}
