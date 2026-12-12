package cli

// Bounded-hold regression at the stop seam: a stop frame is one of the
// held run's frames, so the buffered-byte cap binds on it exactly as on a
// delta. A run whose complete wire size lands exactly at the cap
// delivers whole; one byte over delivers nothing and repairs the finish.

import (
	"io"
	"strings"
	"testing"
)

// ccPaddedDelta is one input_json_delta of wire index 0 whose piece of
// the argument document is piece, carrying pad bytes of padding so the
// run's frame bytes grow without arguments.
func ccPaddedDelta(piece string, pad int) string {
	return ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"`+piece+`"},"pad":"`+strings.Repeat("a", pad)+`"}`)
}

// ccCappedRunStream assembles a stream whose allowed run (start, three
// deltas, stop) buffers to exactly the frame-byte cap plus over bytes,
// and reports that run's wire length.
func ccCappedRunStream(over int) (string, int) {
	start := ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}}}`)
	stop := ccToolStop(0)
	d1, d2 := ccPaddedDelta(`{\"cmd\":`, 5000000), ccPaddedDelta(`\"CAP-MARK\"`, 5000000)
	room := nativeHoldMaxFramesBytes + over - len(stop) - len(start) - len(d1) - len(d2) - len(ccPaddedDelta(`}`, 0))
	run := start + d1 + d2 + ccPaddedDelta(`}`, room) + stop
	return ccMsgStartFrame + run + ccDeltaFrame + ccStopFrame, len(run)
}

func TestMessagesNative_ToolGateReaderStopFrameHonorsFrameByteCap(t *testing.T) {
	t.Run("exactly at the cap delivers", func(t *testing.T) {
		stream, runLen := ccCappedRunStream(0)
		g, logs := ccGateWithLog(stream, denyTool("bash"))
		before := ccDiscardCount()

		out, err := io.ReadAll(g)

		if runLen != nativeHoldMaxFramesBytes {
			t.Fatalf("fixture: the run must land exactly at the cap, got %d", runLen)
		}
		if err != nil || !strings.Contains(string(out), `\"CAP-MARK\"`) || g.removedCnt != 0 {
			t.Fatalf("a run that lands exactly at the cap must deliver whole, err=%v removed=%d", err, g.removedCnt)
		}
		ccAssertNoDiscard(t, logs, ccDiscardCount()-before)
	})

	t.Run("one byte over on the stop discards", func(t *testing.T) {
		stream, runLen := ccCappedRunStream(1)
		if runLen != nativeHoldMaxFramesBytes+1 {
			t.Fatalf("fixture: the run must land one byte past the cap, got %d", runLen)
		}
		g, logs := ccGateWithLog(stream, denyTool("bash"))
		before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardFrameBytes)

		out, err := io.ReadAll(g)

		ccAssertRunSwallowed(t, out, err, "CAP-MARK", "toolu_2")
		if g.removedCnt != 1 {
			t.Fatalf("the over-bound run must count as one removed run, got %d", g.removedCnt)
		}
		ccAssertDiscardReported(t, logs, "calculator", nativeDiscardFrameBytes, ccDiscardCount()-before, ccDiscardValue(nativeDiscardFrameBytes)-beforeReason)
	})
}

// TestMessagesNative_ToolGateReaderStopFrameHonorsFrameCount pins the
// frame-count cap at the stop seam, with the ceiling lowered so a small
// fixture reaches it: the stop is one of the run's frames, so a run of
// exactly the ceiling delivers whole and one frame past it discards under
// the count cap.
func TestMessagesNative_ToolGateReaderStopFrameHonorsFrameCount(t *testing.T) {
	start := ccToolStart(0, "calculator", "toolu_2", "{}")
	delta := ccFrame("content_block_delta", ccAliasDelta(0, "COUNT-MARK"))
	stop := ccToolStop(0)

	t.Run("stop lands on the ceiling delivers", func(t *testing.T) {
		g, logs := ccGateWithLog(ccMsgStartFrame+start+delta+stop+ccDeltaFrame+ccStopFrame, denyTool("bash"))
		g.holdMaxFrames = 3
		before := ccDiscardCount()

		out, err := io.ReadAll(g)

		if err != nil || !strings.Contains(string(out), "COUNT-MARK") || g.removedCnt != 0 {
			t.Fatalf("a run of exactly the ceiling must deliver whole, err=%v removed=%d", err, g.removedCnt)
		}
		ccAssertNoDiscard(t, logs, ccDiscardCount()-before)
	})

	t.Run("stop crosses the ceiling discards", func(t *testing.T) {
		g, logs := ccGateWithLog(ccMsgStartFrame+start+delta+stop+ccDeltaFrame+ccStopFrame, denyTool("bash"))
		g.holdMaxFrames = 2
		before, beforeReason := ccDiscardCount(), ccDiscardValue(nativeDiscardFrameCount)

		out, err := io.ReadAll(g)

		ccAssertRunSwallowed(t, out, err, "COUNT-MARK", "toolu_2")
		if g.removedCnt != 1 {
			t.Fatalf("the over-bound run must count as one removed run, got %d", g.removedCnt)
		}
		ccAssertDiscardReported(t, logs, "calculator", nativeDiscardFrameCount, ccDiscardCount()-before, ccDiscardValue(nativeDiscardFrameCount)-beforeReason)
	})
}
