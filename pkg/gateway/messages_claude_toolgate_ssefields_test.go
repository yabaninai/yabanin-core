package cli

// One field parser for the gate and the relay: the gate reads a frame's
// event name and joined payload exactly as the streaming relay does —
// a bare `event` line clears the explicit name and a bare `data` line is
// an empty data line — and a rewrite folds every data field, a bare one
// included, into the single line it emits.

import (
	"io"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/apiformat"
)

// ccBareFieldFrames are frames whose reading differs between a field
// parser that ignores bare `event`/`data` lines and the relay's parser,
// with the colon-empty spellings both read alike as controls.
var ccBareFieldFrames = []struct {
	name, frame, event, data string
	hasData                  bool
}{
	{"explicit event then bare event", "event: content_block_start\nevent\ndata: {\"type\":\"ping\"}\n\n", "", `{"type":"ping"}`, true},
	{"bare data then one data line", "event: ping\ndata\ndata: {\"type\":\"ping\"}\n\n", "ping", "\n{\"type\":\"ping\"}", true},
	{"bare event under CRLF", "event: content_block_start\r\nevent\r\ndata: {\"type\":\"ping\"}\r\n\r\n", "", `{"type":"ping"}`, true},
	{"colon-empty event", "event:\ndata: {\"type\":\"ping\"}\n\n", "", `{"type":"ping"}`, true},
	{"colon-empty data then one data line", "event: ping\ndata:\ndata: {\"type\":\"ping\"}\n\n", "ping", "\n{\"type\":\"ping\"}", true},
	{"event line only", "event: ping\n\n", "ping", "", false},
}

// TestMessagesNative_NativeFrameReadsLikeRelay pins the gate's frame
// reading to the relay's own parser output, member for member.
func TestMessagesNative_NativeFrameReadsLikeRelay(t *testing.T) {
	for _, tc := range ccBareFieldFrames {
		t.Run(tc.name, func(t *testing.T) {
			ev, hasData := parseNativeSSEFrame([]byte(tc.frame))
			relay := apiformat.ParseSSE([]byte(tc.frame))

			if len(relay) != 1 || ev != relay[0] {
				t.Fatalf("the gate must read the frame exactly as the relay does: gate %+v, relay %+v", ev, relay)
			}
			if ev.Event != tc.event || ev.Data != tc.data || hasData != tc.hasData {
				t.Fatalf("frame read as %+v hasData %v, want event %q data %q hasData %v", ev, hasData, tc.event, tc.data, tc.hasData)
			}
		})
	}
}

// ccBareEventPing is a frame the relay reads as a ping — its bare `event`
// line clears the block event named above it.
const ccBareEventPing = "event: content_block_start\nevent\ndata: {\"type\":\"ping\",\"index\":5}\n\n"

// TestMessagesNative_ToolGateReaderBareEventKeepsHeldRun pins that a
// stale block event name no longer reaches the gate's routing: the frame
// leaves a held run untouched and forwards, as the relay's ping would.
func TestMessagesNative_ToolGateReaderBareEventKeepsHeldRun(t *testing.T) {
	held, stop := ccToolStart(0, "calculator", "toolu_2", "{}"), ccToolStop(0)
	g, logs := ccGateWithLog(ccMsgStartFrame+held+ccBareEventPing+stop+ccDeltaFrame+ccStopFrame, denyTool("bash"))

	out, err := io.ReadAll(g)

	for _, frame := range []string{held, ccBareEventPing, stop} {
		if err != nil || !strings.Contains(string(out), frame) {
			t.Fatalf("a frame the relay reads as a ping must leave a held run alone, err=%v missing %q:\n%s", err, frame, out)
		}
	}
	ccAssertNoDiscard(t, logs, 0)
	ccAssertNoStreamEnd(t, logs, 0)
}

// TestMessagesNative_ToolGateReaderRewriteFoldsBareDataLine pins that an
// index rewrite consumes every data field of the frame, a bare `data`
// line included, instead of leaving it beside the rewritten line.
func TestMessagesNative_ToolGateReaderRewriteFoldsBareDataLine(t *testing.T) {
	bare := "event: content_block_delta\ndata\ndata: " + `{"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":"ok"}}` + "\n\n"
	g, _ := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+bare+ccDeltaFrame+ccStopFrame, denyTool("bash"))

	out, err := io.ReadAll(g)

	want := "data: " + `{"delta":{"type":"text_delta","text":"ok"},"index":2,"type":"content_block_delta"}` + "\n"
	if err != nil || !strings.Contains(string(out), want) || strings.Contains(string(out), "\ndata\n") {
		t.Fatalf("a rewrite must fold every data field, a bare one included, into one data line, err=%v:\n%s", err, out)
	}
}
