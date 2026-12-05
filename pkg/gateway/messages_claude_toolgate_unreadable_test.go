package cli

// Unreadable-index and bounded-ledger regressions of the native tool
// gate: an unreadable tool_use index ends the stream instead of leaking
// orphan frames, the removed-index ledger stays bounded like the deny
// quarantine, and a policy refusal keeps the policy envelope that an
// undecodable upstream reply does not borrow.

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
