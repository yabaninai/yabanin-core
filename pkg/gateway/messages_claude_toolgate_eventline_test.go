package cli

// A streaming client reads a frame by its event line or by its payload
// type. A block delta or stop named by the event line under a payload type
// that names the finish must satisfy both readings, a removed run's late
// frames stay withheld, and a byte order mark that opens the stream must
// not hide the first record from the gate while the client still reads it.

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// ccBOM is the optional UTF-8 byte order mark: a client decoder drops one
// that opens the stream.
const ccBOM = "\xEF\xBB\xBF"

// ccDeniedDeltaPayload is a bash run's input_json_delta (it carries
// DENIED-DELTA); ccDeniedStopPayload is the same run's stop.
const (
	ccDeniedDeltaPayload = `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"DENIED-DELTA\"}"}}`
	ccDeniedStopPayload  = `{"type":"content_block_stop","index":0}`
)

// ccFinishTyped are the denied run's delta and stop under a payload type
// that names the finish: a client dispatching on the event line still
// reads the block frame. The index reaches that frame under every spelling
// the block paths read: the exact key, a case-folded key, and a second
// spelling beside another index.
var ccFinishTyped = []struct{ name, event, payload string }{
	{"delta", "content_block_delta", `{"type":"message_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"DENIED-DELTA\"}"}}`},
	{"stop", "content_block_stop", `{"type":"message_delta","index":0,"delta":{"stop_reason":"tool_use"}}`},
	{"delta under a case-folded index", "content_block_delta", `{"type":"message_delta","INDEX":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"DENIED-DELTA\"}"}}`},
	{"stop under a case-folded index", "content_block_stop", `{"type":"message_delta","Index":0,"delta":{"stop_reason":"tool_use"}}`},
	{"delta naming the run under a second index spelling", "content_block_delta", `{"type":"message_delta","index":1,"INDEX":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"DENIED-DELTA\"}"}}`},
}

// ccAssertDeniedRunWithheld pins a stream whose denied bash run at index 0
// delivered nothing: none of markers, exactly one finish repaired to
// end_turn, one terminal, and a stream that completed without being ended.
func ccAssertDeniedRunWithheld(t *testing.T, g *nativeToolGateReader, logs *ccLogCapture, out []byte, err error, markers ...string) {
	t.Helper()
	ccAssertRunSwallowed(t, out, err, append([]string{"bash", "toolu_1"}, markers...)...)
	ccAssertNoStreamEnd(t, logs, 0)
	if !g.active {
		t.Fatalf("the declaration must activate the gate:\n%s", out)
	}
}

// TestMessagesNative_ToolGateReaderFinishTypedBlockLineIsGatedAsTheBlock
// pins that a block delta or stop named by the event line takes the
// quarantine check whatever its payload type says: the denied run's frame
// delivers nothing both inside the run and after its stop closed the
// quarantine.
func TestMessagesNative_ToolGateReaderFinishTypedBlockLineIsGatedAsTheBlock(t *testing.T) {
	for _, when := range []string{"inside the denied run", "after the denied run's stop"} {
		for _, f := range ccFinishTyped {
			t.Run(when+": "+f.name, func(t *testing.T) {
				run := ccDeniedBashRun("0", "DENIED-LEAK")
				stream := ccMsgStartFrame + run[0] + ccFrame(f.event, f.payload) + run[1] + run[2]
				if when != "inside the denied run" {
					stream = ccMsgStartFrame + run[0] + run[2] + ccFrame(f.event, f.payload)
				}
				before := ccDeniedValue("bash")
				g, logs := ccGateWithLog(stream+ccDeltaFrame+ccStopFrame, denyTool("bash"))

				out, err := io.ReadAll(g)

				ccAssertDeniedRunWithheld(t, g, logs, out, err, "DENIED-DELTA", "DENIED-LEAK", "input_json_delta")
				if !g.active || ccDeniedValue("bash")-before != 1 {
					t.Fatalf("the denial must count exactly once (active %v):\n%s", g.active, out)
				}
			})
		}
	}
}

// TestMessagesNative_ToolGateReaderFinishTypedBlockLineKeepsFinishReading
// is the control for the finish reading: a block-delta line whose finish
// payload names a live index is released with its index shifted and its
// all-denied stop_reason repaired, so a client dispatching on the payload
// type is gated as well. An index that reads as no block (a fraction,
// a null) names nothing for the block reading: the frame keeps the finish
// path alone, which still repairs the finish and leaves such an index as
// written. A quoted numeral still reads as a block index and is not this
// case.
func TestMessagesNative_ToolGateReaderFinishTypedBlockLineKeepsFinishReading(t *testing.T) {
	denied := ccFrame("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`) +
		ccFrame("content_block_stop", `{"type":"content_block_stop","index":1}`)
	for _, tc := range []struct{ name, index, wantIndex string }{
		{"a live block index", `2`, `1`},
		{"a fractional index", `2.5`, `2.5`},
		{"a null index", `null`, `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			split := ccFrame("content_block_delta", `{"type":"message_delta","index":`+tc.index+`,"delta":{"type":"input_json_delta","partial_json":"x","stop_reason":"tool_use"}}`)
			g, _ := ccGateWithLog(ccMsgStartFrame+denied+split+ccStopFrame, denyTool("bash"))

			out, err := io.ReadAll(g)

			if err != nil {
				t.Fatalf("read: %v", err)
			}
			want := ccMsgStartFrame + "event: content_block_delta\ndata: " +
				`{"delta":{"partial_json":"x","stop_reason":"end_turn","type":"input_json_delta"},"index":` + tc.wantIndex + `,"type":"message_delta"}` + "\n\n" + ccStopFrame
			if string(out) != want {
				t.Fatalf("the finish reading must gate what the block reading released:\nwant:\n%s\ngot:\n%s", want, out)
			}
		})
	}
}

// ccFinishTypedCalcStop is a held calculator run's own stop arriving on its
// event line under the finish type.
var ccFinishTypedCalcStop = ccFrame("content_block_stop", `{"type":"message_delta","index":2,"delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}`)

// TestMessagesNative_ToolGateReaderFinishTypedStopResolvesHeldRun pins that
// a held allowed run's own stop, arriving on its event line under the
// finish type, resolves the run like any other stop: the args guard still
// runs over the complete accumulation. An allow releases the buffered
// frames with that stop and the stream goes on; a refusal swallows the
// whole run without ending the stream.
func TestMessagesNative_ToolGateReaderFinishTypedStopResolvesHeldRun(t *testing.T) {
	held := ccMsgStartFrame + ccCalcStartFrame + ccCalcDeltaFrame + ccFinishTypedCalcStop
	t.Run("an allowed run is released and the stream goes on", func(t *testing.T) {
		g, logs := ccGateWithLog(held+ccDeltaFrame+ccStopFrame, denyTool("bash"))

		out, err := io.ReadAll(g)

		if err != nil || string(out) != held+ccDeltaFrame+ccStopFrame {
			t.Fatalf("the guarded run must be released with its own stop, unchanged (err %v):\n%s", err, out)
		}
		ccAssertNoStreamEnd(t, logs, 0)
		if n := len(logs.lines("native tool gate discarded a held tool_use")); n != 0 {
			t.Fatalf("a run resolved by its own stop is no discard, got %d discard line(s)", n)
		}
	})
	t.Run("a run the args guard refuses at that stop stays swallowed", func(t *testing.T) {
		before := ccDeniedValue(nativeLabelArgsGuard)
		g, logs := ccGateWithLog(held+ccDeltaFrame+ccStopFrame, sseArgsDenyRow("calculator", "expr"))

		out, err := io.ReadAll(g)

		ccAssertRunSwallowed(t, out, err, "calculator", "toolu_2", "2+2", "input_json_delta")
		ccAssertNoStreamEnd(t, logs, 0)
		if got := ccDeniedValue(nativeLabelArgsGuard) - before; got != 1 {
			t.Fatalf("the args refusal must count exactly once, got %v", got)
		}
	})
}

// TestMessagesNative_ToolPolicySSEFinishTypedStopReleasesHeldRun pins
// through the full relay that a held allowed run's own stop under the
// finish type releases the guarded run and the stream closes on its own
// terminal, byte for byte the stream a plain stop would deliver.
func TestMessagesNative_ToolPolicySSEFinishTypedStopReleasesHeldRun(t *testing.T) {
	server := ccNativeSSEUpstream(t, []string{ccMsgStartFrame, ccCalcStartFrame, ccCalcDeltaFrame, ccFinishTypedCalcStop, ccDeltaFrame, ccStopFrame})
	defer server.Close()
	gw := nativeMessagesGateway(t, server.URL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

	body := ccSSEBody(t, gw, ccStreamRequest)

	if want := ccMsgStartFrame + ccCalcStartFrame + ccCalcDeltaFrame + ccFinishTypedCalcStop + ccDeltaFrame + ccStopFrame; body != want {
		t.Fatalf("the guarded run must be released with its own stop\ngot:\n%s\nwant:\n%s", body, want)
	}
}

// TestMessagesNative_ToolGateReaderRemovedRunWithholdsItsLateFrames pins
// that a removed wire index stays removed once its stop closed the
// quarantine: a late delta, a late stop and a delta under an index spelled
// twice all swallow instead of surfacing under a visible index.
func TestMessagesNative_ToolGateReaderRemovedRunWithholdsItsLateFrames(t *testing.T) {
	run := ccDeniedBashRun("0", "LATE-LEAK")
	late := []struct{ name, frame string }{
		{"a late delta", run[1]},
		{"a late stop", run[2]},
		{"a late delta under an index spelled twice", ccFrame("content_block_delta",
			`{"type":"content_block_delta","index":0,"INDEX":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"LATE-LEAK\"}"}}`)},
	}
	for _, f := range late {
		t.Run(f.name, func(t *testing.T) {
			g, logs := ccGateWithLog(ccMsgStartFrame+run[0]+run[2]+f.frame+ccDeltaFrame+ccStopFrame, denyTool("bash"))

			out, err := io.ReadAll(g)

			ccAssertDeniedRunWithheld(t, g, logs, out, err, "LATE-LEAK", "input_json_delta", "content_block_stop")
		})
	}
}

// TestMessagesNative_ToolPolicySSEFinishTypedBlockLineWithholdsDeniedRun
// pins the same through the full relay: no byte of the denied run reaches
// the client on a block event line under the finish type, and the stream
// closes on its own terminal with the all-denied finish repair.
func TestMessagesNative_ToolPolicySSEFinishTypedBlockLineWithholdsDeniedRun(t *testing.T) {
	for _, when := range []string{"inside the denied run", "after the denied run's stop"} {
		for _, f := range ccFinishTyped {
			t.Run(when+": "+f.name, func(t *testing.T) {
				frames := []string{ccMsgStartFrame,
					ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}`)}
				if when == "after the denied run's stop" {
					frames = append(frames, ccFrame("content_block_stop", ccDeniedStopPayload))
				}
				frames = append(frames, ccFrame(f.event, f.payload), ccDeltaFrame, ccStopFrame)
				server := ccNativeSSEUpstream(t, frames)
				defer server.Close()
				gw := nativeMessagesGateway(t, server.URL)
				gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

				body := ccSSEBody(t, gw, ccStreamRequest)

				ccAssertNoDeniedFinishMarkers(t, body, f.name)
				parsed := ccNativeFrames(t, body)
				ccAssertSSESingleFinish(t, parsed)
				ccAssertSSEStopReason(t, parsed, "end_turn")
			})
		}
	}
}

func ccAssertNoDeniedFinishMarkers(t *testing.T, body, name string) {
	t.Helper()
	for _, marker := range []string{"bash", "toolu_1", "DENIED-DELTA", "input_json_delta"} {
		if strings.Contains(body, marker) {
			t.Fatalf("a denied run's %s must not reach the client on a block event line under the finish type (%q found):\n%s", name, marker, body)
		}
	}
}

// ccBashOpeningRecord is a bash tool_use declaration as the stream's first
// record, spelled with or without an event line.
func ccBashOpeningRecord(eventLine bool) string {
	const payload = `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"BOM-BYPASS"}}}`
	if eventLine {
		return ccFrame("content_block_start", payload)
	}
	return "data: " + payload + "\n\n"
}

// ccAssertOpeningBOMGated drives stream through the gate under the given
// policies and pins the delivered bytes against markers.
func ccAssertOpeningBOMGated(t *testing.T, stream string, markers ...string) []byte {
	t.Helper()
	g, logs := ccGateWithLog(stream, denyTool("bash"))

	out, err := io.ReadAll(g)

	ccAssertDeniedRunWithheld(t, g, logs, out, err, append([]string{"BOM-BYPASS"}, markers...)...)
	return out
}

// TestMessagesNative_ToolGateReaderOpeningBOMIsReadLikeTheClient pins that
// a byte order mark opening the stream is dropped before the first record
// is read: the declaration it preceded is gated exactly as one without the
// mark, and a stream without a removal loses only the mark itself.
func TestMessagesNative_ToolGateReaderOpeningBOMIsReadLikeTheClient(t *testing.T) {
	tail := ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"BOM-DELTA\"}"}}`) +
		ccFrame("content_block_stop", ccDeniedStopPayload) + ccDeltaFrame + ccStopFrame
	for _, eventLine := range []bool{true, false} {
		name := "data-only first record"
		if eventLine {
			name = "first record with an event line"
		}
		t.Run(name, func(t *testing.T) {
			before := ccDeniedValue("bash")
			ccAssertOpeningBOMGated(t, ccBOM+ccBashOpeningRecord(eventLine)+tail, "BOM-DELTA")
			if ccDeniedValue("bash")-before != 1 {
				t.Fatalf("the declaration behind the mark must be decided once, got %v", ccDeniedValue("bash")-before)
			}
		})
	}

	t.Run("control: nothing denied loses only the mark", func(t *testing.T) {
		stream := ccBashOpeningRecord(true) + tail
		g, _ := ccGateWithLog(ccBOM+stream, denyTool("shell"))

		out, err := io.ReadAll(g)

		if err != nil || string(out) != stream || !strings.Contains(string(out), "BOM-DELTA") {
			t.Fatalf("an allowed run must be delivered as the client decodes it, without the mark (err %v):\n%s", err, out)
		}
	})

	t.Run("control: a mark that does not open the stream is no field prefix", func(t *testing.T) {
		stream := ccBOM + ccMsgStartFrame + ccBOM + ccFrame("ping", `{"type":"ping","note":"LATER-MARK"}`)
		g, _ := ccGateWithLog(stream)

		out, err := io.ReadAll(g)

		if want := ccMsgStartFrame + ccBOM + ccFrame("ping", `{"type":"ping","note":"LATER-MARK"}`); err != nil || string(out) != want {
			t.Fatalf("only the stream-opening mark is dropped, want:\n%s\ngot:\n%s (err %v)", want, out, err)
		}
	})
}

// TestMessagesNative_ToolPolicySSEOpeningBOMDeclarationGated pins through
// the full relay that a declaration behind a stream-opening byte order mark
// is withheld: the client, whose decoder drops the mark, would otherwise
// read a tool_use the gate never saw.
func TestMessagesNative_ToolPolicySSEOpeningBOMDeclarationGated(t *testing.T) {
	for _, eventLine := range []bool{true, false} {
		name := "data-only first record"
		if eventLine {
			name = "first record with an event line"
		}
		t.Run(name, func(t *testing.T) {
			server := ccNativeSSEUpstream(t, []string{
				ccBOM + ccBashOpeningRecord(eventLine),
				ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"BOM-DELTA\"}"}}`),
				ccFrame("content_block_stop", ccDeniedStopPayload), ccDeltaFrame, ccStopFrame,
			})
			defer server.Close()
			gw := nativeMessagesGateway(t, server.URL)
			gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

			body := ccSSEBody(t, gw, ccStreamRequest)

			for _, marker := range []string{"bash", "toolu_1", "BOM-BYPASS", "BOM-DELTA", "input_json_delta"} {
				if strings.Contains(body, marker) {
					t.Fatalf("a declaration behind a stream-opening mark must not reach the client (%q found):\n%s", marker, body)
				}
			}
			parsed := ccNativeFrames(t, body)
			ccAssertSSESingleFinish(t, parsed)
			ccAssertSSEStopReason(t, parsed, "end_turn")
		})
	}
}
