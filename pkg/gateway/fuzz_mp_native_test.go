package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/apiformat"
	"github.com/stretchr/testify/require"
)

func fuzzMpGapNative(f *fuzzSeedRegistrar) {
	mpGapDispatch(f, mpGapAmbiguousEnvelope, mpGapQuarantinedDelta, mpGapHeldMalformed,
		mpGapTruncatedStop, mpGapReadableViolation, mpGapEmptyRecord, mpGapUnreadableStart,
		mpGapUnreadableBlock, mpGapUnreadablePing, mpGapUnreadableFinish, mpGapReadableFinish,
		mpGapFinishInRun, mpGapOverlappingStart, mpGapOverlappingDelta, mpGapOverlappingStop,
		mpGapMismatchedDelta, mpGapDuplicateRemoval, mpGapRedeclaration, mpGapQuarantineCap,
		mpGapFrameCount, mpGapHoldBytes, mpGapFoldedFinish, mpGapBareDelta, mpGapClosingDelimiter,
		mpGapFrameOverflow, mpGapNonObjectFinish, mpGapMetadataOnlyRecord, mpGapUnencodableMember)
}

func mpGapAmbiguousEnvelope(t *testing.T, text string) {
	t.Helper()
	doc, blocks, err := nativeMessageBlocks([]byte(`{"note":"` + text + `","content":[],"Content":[]}`))
	require.ErrorIs(t, err, errAmbiguousNativeMember)
	require.Nil(t, doc)
	require.Nil(t, blocks)
}

func mpGapSwallowed(t *testing.T, frames string, markers ...string) string {
	t.Helper()
	g, _ := ccGateWithLog(ccMsgStartFrame+frames+ccDeltaFrame+ccStopFrame, denyTool("bash"))
	out, err := io.ReadAll(g)
	ccAssertRunSwallowed(t, out, err, markers...)
	return string(out)
}

func mpGapQuarantinedDelta(t *testing.T, text string) {
	t.Helper()
	alias := ccFrame("content_block_delta", `{"type":"content_block_delta","index":1,"INDEX":0,"delta":{"type":"text_delta","text":"`+text+`"}}`)
	junk := ccFrame("content_block_delta", ccUnreadBashStarts()[0].payload)
	mpGapSwallowed(t, ccBashStartFrame+alias+junk+ccBashStopFrame, text, "bash", "UNREAD-BYPASS")
}

func mpGapHeldMalformed(t *testing.T, text string) {
	t.Helper()
	bad := ccFrame("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":5},"note":"`+text+`"}`)
	mpGapSwallowed(t, ccBashStartFrame+ccCalcStartFrame+bad+ccCalcStopFrame, text, "calculator", "bash")
}

func mpGapTruncatedStop(t *testing.T, text string) {
	t.Helper()
	bad := ccFrame("content_block_stop", `{"type":"content_block_stop","note":"`+text+`","index":2`)
	mpGapSwallowed(t, ccCalcStartFrame+bad+ccCalcStopFrame, text, "calculator")
}

func mpGapReadableViolation(t *testing.T, text string) {
	t.Helper()
	odd := ccFrame("content_block_start", `{"type":"content_block_start","index":"zero","content_block":{"type":"text","text":"`+text+`"}}`)
	out := mpGapSwallowed(t, ccBashStartFrame+ccBashStopFrame+odd, "bash", "input_json_delta")
	require.Contains(t, out, odd)
}

func mpGapEmptyRecord(t *testing.T, text string) {
	t.Helper()
	frame := "id: " + text + "\nevent: content_block_start\ndata: \n\n"
	out := mpGapSwallowed(t, ccBashStartFrame+ccBashStopFrame+frame, "bash")
	require.Contains(t, out, frame)
}

func mpGapEnded(t *testing.T, event, payload string) {
	t.Helper()
	g, logs := ccGateWithLog(ccUnreadBashStream(ccFrame(event, payload)), denyTool("bash"))
	before := ccStreamEndValue(nativeEndUnreadableIndex)
	out, err := io.ReadAll(g)
	require.ErrorIs(t, err, errNativeUntrackable)
	require.Equal(t, ccMsgStartFrame, string(out))
	ccAssertStreamEndReported(t, logs, nativeEndUnreadableIndex, ccStreamEndValue(nativeEndUnreadableIndex)-before)
}

func mpGapUnreadableStart(t *testing.T, text string) {
	t.Helper()
	mpGapEnded(t, "content_block_start", `{"content_block":{"type":"tool_use","name":"`+text+`","input":NaN}}`)
}

func mpGapUnreadableBlock(t *testing.T, text string) {
	t.Helper()
	mpGapEnded(t, "content_block_delta", `{"note":"`+text+`","number":NaN}`)
}

func mpGapUnreadablePing(t *testing.T, text string) {
	t.Helper()
	mpGapEnded(t, "ping", `{"type":"ping"} `+text)
}

func mpGapUnreadableFinish(t *testing.T, text string) {
	t.Helper()
	mpGapEnded(t, "message_delta", `{"type":"message_delta"} `+text)
}

func mpGapReadableFinish(t *testing.T, text string) {
	t.Helper()
	finish := ccFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":3},"note":"`+text+`"}`)
	g, _ := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+ccBashStopFrame+finish+ccStopFrame, denyTool("bash"))
	out, err := io.ReadAll(g)
	require.NoError(t, err)
	require.Equal(t, ccMsgStartFrame+finish+ccStopFrame, string(out))
}

func mpGapFinishInRun(t *testing.T, text string) {
	t.Helper()
	g, logs := ccGateWithLog(ccMsgStartFrame+ccToolStart(2, "calculator", text, "{}")+ccToolUseFinishOnStartLine+ccCalcStopFrame+ccStopFrame, denyTool("bash"))
	out, err := io.ReadAll(g)
	ccAssertRunSwallowed(t, out, err, "calculator", text)
	warns := logs.lines("native tool gate discarded a held tool_use")
	require.Len(t, warns, 1)
	require.Equal(t, "finish_inside_run", warns[0].attrs["reason"])
}

func mpGapOverlappingStart(t *testing.T, text string) {
	t.Helper()
	start := ccFrame("content_block_start", `{"index":0,"type":"content_block_start","content_block":{"type":"text","text":"`+text+`"}}`)
	out := mpGapSwallowed(t, ccCalcStartFrame+start+ccCalcStopFrame, "calculator")
	require.Contains(t, out, start)
}

func mpGapOverlappingDelta(t *testing.T, text string) {
	t.Helper()
	delta := ccFrame("content_block_delta", `{"index":0,"delta":{"type":"text_delta","text":"`+text+`"}}`)
	out := mpGapSwallowed(t, ccCalcStartFrame+delta+ccCalcStopFrame, "calculator")
	require.Contains(t, out, delta)
}

func mpGapOverlappingStop(t *testing.T, text string) {
	t.Helper()
	stop := ccToolStop(0)
	out := mpGapSwallowed(t, ccToolStart(2, "calculator", text, "{}")+stop+ccCalcStopFrame, text, "calculator")
	require.Contains(t, out, stop)
}

func mpGapMismatchedDelta(t *testing.T, text string) {
	t.Helper()
	delta := ccFrame("content_block_delta", `{"index":2,"delta":{"type":"text_delta","text":"`+text+`"}}`)
	mpGapSwallowed(t, ccCalcStartFrame+delta+ccCalcStopFrame, text, "calculator")
}

func mpGapDuplicateRemoval(t *testing.T, text string) {
	t.Helper()
	// The same index is refused by both the held-run discard and the unreadable declaration.
	bad := ccFrame("content_block_start", `{"type":"content_block_start","index":2,"content_block":["tool_use","`+text+`"]}`)
	g, _ := ccGateWithLog(ccMsgStartFrame+ccCalcStartFrame+bad+ccCalcStopFrame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
	out, err := io.ReadAll(g)
	ccAssertRunSwallowed(t, out, err, text, "calculator")
	require.Equal(t, []int{2}, g.removedIdx)
	require.Equal(t, 1, g.removedCnt)
}

func mpGapRedeclaration(t *testing.T, text string) {
	t.Helper()
	mpGapSwallowed(t, ccBashStartFrame+ccToolStart(1, "calculator", text, "{}")+ccBashStopFrame, "bash", "calculator", text)
}

func mpGapQuarantineCap(t *testing.T, text string) {
	t.Helper()
	g, logs := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+ccToolStart(2, "bash", text, "{}")+ccStopFrame, denyTool("bash"))
	g.quarantineMax = 1
	before := ccStreamEndValue(nativeEndQuarantineFull)
	out, err := io.ReadAll(g)
	require.ErrorIs(t, err, errNativeUntrackable)
	require.Equal(t, ccMsgStartFrame, string(out))
	require.Len(t, g.pendingDeny, 1)
	ccAssertStreamEndReported(t, logs, nativeEndQuarantineFull, ccStreamEndValue(nativeEndQuarantineFull)-before)
}

func mpGapFrameCount(t *testing.T, text string) {
	t.Helper()
	g, logs := ccGateWithLog(ccMsgStartFrame+ccCalcStartFrame+ccFrame("content_block_delta", ccAliasDelta(2, text))+ccCalcStopFrame+ccDeltaFrame+ccStopFrame, denyTool("bash"))
	g.holdMaxFrames = 1
	out, err := io.ReadAll(g)
	ccAssertRunSwallowed(t, out, err, text, "calculator")
	warns := logs.lines("native tool gate discarded a held tool_use")
	require.Len(t, warns, 1)
	require.Equal(t, "cap_frame_count", warns[0].attrs["reason"])
}

func mpGapHoldBytes(t *testing.T, text string) {
	t.Helper()
	g, _ := ccGateWithLog("", denyTool("bash"))
	g.route([]byte(ccToolStart(0, "calculator", text, "{}")))
	require.NotNil(t, g.hold)
	ok, reason := g.holdAccepts(nativeHoldMaxArgsBytes, nativeHoldMaxFramesBytes-g.hold.framesLen)
	require.True(t, ok)
	require.Empty(t, reason)
	ok, reason = g.holdAccepts(nativeHoldMaxArgsBytes+1, 0)
	require.False(t, ok)
	require.Equal(t, nativeDiscardArgsBytes, reason)
	ok, reason = g.holdAccepts(0, nativeHoldMaxFramesBytes-g.hold.framesLen+1)
	require.False(t, ok)
	require.Equal(t, nativeDiscardFrameBytes, reason)
}

func mpGapFoldedFinish(t *testing.T, text string) {
	t.Helper()
	for _, tc := range ccFoldedFinishes {
		finish := "id: " + text + "\n" + ccFrame("message_delta", tc.payload)
		g, _ := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+ccBashStopFrame+finish+ccStopFrame, denyTool("bash"))
		out, err := io.ReadAll(g)
		require.NoError(t, err)
		require.Equal(t, ccMsgStartFrame+finish+ccStopFrame, string(out))
	}
}

func mpGapBareDelta(t *testing.T, text string) {
	t.Helper()
	bare := "event: content_block_delta\ndata\ndata: " + `{"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":"` + text + `"}}` + "\n\n"
	out := mpGapSwallowed(t, ccBashStartFrame+bare+ccBashStopFrame, "bash", "\ndata\n")
	require.Contains(t, out, `"index":2`)
	require.Contains(t, out, `"text":"`+text+`"`)
}

func mpGapClosingDelimiter(t *testing.T, text string) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(`["` + text + `"]`))
	_, err := dec.Token()
	require.NoError(t, err)
	value, err := dec.Token()
	require.NoError(t, err)
	require.Equal(t, text, value)
	found, unread := scanToolUseValue(dec)
	require.False(t, found)
	require.False(t, unread)
}

func mpGapFrameOverflow(t *testing.T, text string) {
	t.Helper()
	g, _ := ccGateWithLog("id: "+text+"\n\n", denyTool("bash"))
	// Prefill one legal field up to the frame limit; no individual line overflows.
	line := bytes.Repeat([]byte(" "), apiformat.SSEStreamLineLimit)
	copy(line, `data: {"note":"`+text+`"}`)
	line[len(line)-1] = '\n'
	blank, overflow := g.frames.Add(line, apiformat.SSEStreamLineLimit)
	require.False(t, blank)
	require.False(t, overflow)
	out, err := io.ReadAll(g)
	require.ErrorIs(t, err, apiformat.ErrSSELineLimit)
	require.Empty(t, out)
	require.Empty(t, g.frames.Take())
}

func mpGapNonObjectFinish(t *testing.T, text string) {
	t.Helper()
	payload := `["` + text + `"]`
	frame := ccFrame("message_delta", payload)
	out, changed := rewriteNativeStopReason([]byte(frame), []byte(payload))
	require.False(t, changed)
	require.Equal(t, frame, string(out))
}

func mpGapMetadataOnlyRecord(t *testing.T, text string) {
	t.Helper()
	frame := "id: " + text + "\r\nretry: 500\r\n\r\n"
	out, changed := spliceNativeDataLine([]byte(frame), map[string]json.RawMessage{})
	require.False(t, changed)
	require.Equal(t, frame, string(out))
}

func mpGapUnencodableMember(t *testing.T, text string) {
	t.Helper()
	// A member that cannot be encoded leaves the record byte-verbatim.
	frame := "id: " + text + "\r\ndata: {\"type\":\"ping\"}\r\n\r\n"
	out, changed := spliceNativeDataLine([]byte(frame), map[string]json.RawMessage{"k": json.RawMessage("{")})
	require.False(t, changed)
	require.Equal(t, frame, string(out))
}
