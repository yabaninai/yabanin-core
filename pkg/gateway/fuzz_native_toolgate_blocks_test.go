package cli

// Fuzz seeds for the native Messages tool-use gate (JSON + SSE surfaces
// of pkg/gateway/messages_native_toolgate.go). A single byte in
// 1..len(ntgBCaseTable) replays frozen case NTG-B-<byte>; every other
// input (0x00, 0x40 and []byte{} included) is a generated scenario whose
// expected visible frames derive from its step labels alone.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/apiformat"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// ---- shared harness ----

// ntgBEngine builds a live policy engine over the given rows (memLoader
// ignores the org, so the rows gate every request).
func ntgBEngine(rows ...toolpolicy.Policy) *toolpolicy.Engine {
	return toolpolicy.NewEngine(&memLoader{policies: rows}, time.Minute)
}

// ntgBInactiveEngine carries rows only for org-2, so an org-1 request
// finds no response gates and the stream stays an identity passthrough.
func ntgBInactiveEngine() *toolpolicy.Engine {
	return toolpolicy.NewEngine(&orgLoader{byOrg: map[string][]toolpolicy.Policy{
		"org-2": {denyTool("bash")},
	}}, time.Minute)
}

// ntgBDrain drives one gate reader over in to a clean end.
func ntgBDrain(t *testing.T, in string, engine *toolpolicy.Engine) string {
	t.Helper()
	g := newNativeToolGateReader(context.Background(), strings.NewReader(in), engine, "org-1", "*")
	out, err := io.ReadAll(g)
	if err != nil {
		t.Fatalf("ntgB drain: %v", err)
	}
	return string(out)
}

// ntgBCalcStartShift1, ntgBCalcDeltaShift1 and ntgBCalcStopShift1 are the
// byte-exact calculator frames after one earlier removal renames wire
// index 2 to visible index 1 (member order normalizes lexicographically,
// values stay raw).
var (
	ntgBCalcStartShift1 = ccFrame("content_block_start", `{"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}},"index":1,"type":"content_block_start","vendor_hint":{"keep":true}}`)
	ntgBCalcDeltaShift1 = ccFrame("content_block_delta", `{"delta":{"type":"input_json_delta","partial_json":"{\"expr\":\"2+2\"}"},"index":1,"type":"content_block_delta"}`)
	ntgBCalcStopShift1  = ccFrame("content_block_stop", `{"index":1,"type":"content_block_stop"}`)
)

// ntgBEndTurnFinish is the rewritten shape of ccDeltaFrame (usage raw).
var ntgBEndTurnFinish = ccFrame("message_delta", `{"delta":{"stop_reason":"end_turn"},"type":"message_delta","usage":{"output_tokens":2}}`)

// ntgBBigFinishIn/Out pin that a stop_reason rewrite never touches usage
// number precision (int64 beyond float64 exactness rides verbatim).
var (
	ntgBBigFinishIn  = ccFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9007199254740993}}`)
	ntgBBigFinishOut = ccFrame("message_delta", `{"delta":{"stop_reason":"end_turn"},"type":"message_delta","usage":{"output_tokens":9007199254740993}}`)
)

// ntgBEndTurnPlain is a finish that must never be rewritten; it forwards
// raw wherever it appears.
var ntgBEndTurnPlain = ccFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)

// ntgBBigDelta renders one input_json_delta whose partial is n bytes.
func ntgBBigDelta(n int) string {
	return ccFrame("content_block_delta",
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"`+strings.Repeat("a", n)+`"}}`)
}

// ntgBPaddedDelta renders one input_json_delta whose FRAME is ~pad bytes
// (the pad rides an unknown member, so the guard input stays tiny).
func ntgBPaddedDelta(pad int) string {
	return ccFrame("content_block_delta",
		`{"type":"content_block_delta","index":2,"z":"`+strings.Repeat("a", pad)+`","delta":{"type":"input_json_delta","partial_json":"{\"n\":1}"}}`)
}

// ntgBStagedSrc hands out fixed chunks, retaining any unread suffix of a
// chunk between Reads, then cancels the request context and reports EOF —
// a client hangup at the stream's end.
type ntgBStagedSrc struct {
	chunks  [][]byte
	pending []byte
	cancel  context.CancelFunc
	i       int
}

func (s *ntgBStagedSrc) Read(p []byte) (int, error) {
	for len(s.pending) == 0 {
		if s.i >= len(s.chunks) {
			s.cancel()
			return 0, io.EOF
		}
		s.pending = s.chunks[s.i]
		s.i++
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

// ntgBStagedDrain drives the gate over chunked upstream bytes whose end
// coincides with a context cancellation.
func ntgBStagedDrain(t *testing.T, chunks []string, engine *toolpolicy.Engine) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := &ntgBStagedSrc{cancel: cancel}
	for _, c := range chunks {
		src.chunks = append(src.chunks, []byte(c))
	}
	g := newNativeToolGateReader(ctx, src, engine, "org-1", "*")
	out, err := io.ReadAll(g)
	if err != nil {
		t.Fatalf("ntgB staged drain: %v", err)
	}
	return string(out)
}

// ---- JSON-surface cases (NTG-B-01..09) ----

// NTG-B-01 gateNativeToolUseJSON passthrough arms: a nil policy engine, an
// org with no gates, a non-message body, and every malformed-content shape
// all pass byte-identically with no denials.
func ntgBJ01PassShapes(t *testing.T) {
	bodies := []string{
		`not-json{`,
		`{"content":[]}`,
		`{"content":{}}`,
		`{"content":5}`,
		`{"id":"m","content":[{"type":"text","text":"hi"}]}`,
	}
	for _, b := range bodies {
		got, denied := (&gateway{}).gateNativeToolUseJSON(context.Background(), "org-1", "*", []byte(b))
		if !bytes.Equal(got, []byte(b)) || denied != nil {
			t.Fatalf("nil-policy gateway must pass %q verbatim: %q %v", b, got, denied)
		}
		got, denied = gateWith().gateNativeToolUseJSON(context.Background(), "org-1", "*", []byte(b))
		if !bytes.Equal(got, []byte(b)) || denied != nil {
			t.Fatalf("gate-free org must pass %q verbatim: %q %v", b, got, denied)
		}
	}
}

// NTG-B-02 mixed content under a bash deny: text and the allowed
// calculator survive with id/input/order intact, the denied bash vanishes,
// a survivor keeps stop_reason tool_use, and the body is re-encoded.
func ntgBJ02MixedKeep(t *testing.T) {
	const body = `{"id":"m","type":"message","role":"assistant","model":"m","content":[` +
		`{"type":"text","text":"working"},` +
		`{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"ls"}},` +
		`{"type":"tool_use","id":"toolu_2","name":"calculator","input":{"expr":"2+2"}}],` +
		`"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":7}}`
	got, denied := gateWith(denyTool("bash")).gateNativeToolUseJSON(context.Background(), "org-1", "*", []byte(body))
	if len(denied) != 1 || denied[0] != "bash" {
		t.Fatalf("denied list: %v", denied)
	}
	ccAssertNativeSurvivors(t, string(got))
	if reason := ccNativeStopReason(t, string(got)); reason != "tool_use" {
		t.Fatalf("a surviving call keeps the finish: %q", reason)
	}
	if bytes.Equal(got, []byte(body)) {
		t.Fatalf("a removal must re-encode the envelope: %q", got)
	}
}

// ntgBJEmptyContent asserts a gated body decodes and carries exactly the
// empty content array "[]" — the removal re-encoded the envelope, and no
// content member went missing or turned null.
func ntgBJEmptyContent(t *testing.T, body string) {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("gated body must decode: %v", err)
	}
	if string(doc["content"]) != "[]" {
		t.Fatalf("content must re-encode to the empty array: %s", body)
	}
}

// NTG-B-03 all-declared-calls denied: content empties, the stranded
// tool_use finish normalizes to end_turn, denials count per tool in order.
func ntgBJ03AllDenied(t *testing.T) {
	const body = `{"id":"m","content":[{"type":"tool_use","id":"t3","name":"shell"},` +
		`{"type":"tool_use","id":"t1","name":"bash","input":{}}],"stop_reason":"tool_use"}`
	got, denied := gateWith(denyTool("shell"), denyTool("bash")).gateNativeToolUseJSON(context.Background(), "org-1", "*", []byte(body))
	if len(denied) != 2 || denied[0] != "shell" || denied[1] != "bash" {
		t.Fatalf("denied list: %v", denied)
	}
	ntgBJEmptyContent(t, string(got))
	if reason := ccNativeStopReason(t, string(got)); reason != "end_turn" {
		t.Fatalf("an empty call list must rewrite the finish: %q", reason)
	}
}

// NTG-B-04 a nameless tool_use fails closed without a denial label, a
// non-tool_use stop_reason stays untouched, and a surviving text block
// keeps the reply useful.
func ntgBJ04NamelessStop(t *testing.T) {
	const body = `{"id":"m","content":[{"type":"tool_use","id":"tn"},` +
		`{"type":"text","text":"kept"}],"stop_reason":"stop"}`
	got, denied := gateWith(denyTool("bash")).gateNativeToolUseJSON(context.Background(), "org-1", "*", []byte(body))
	if denied != nil {
		t.Fatalf("a nameless drop is unlabeled: %v", denied)
	}
	blocks := ccNativeContentBlocks(t, string(got))
	if len(blocks) != 1 || blocks[0]["type"] != "text" || blocks[0]["text"] != "kept" {
		t.Fatalf("text must survive the nameless drop: %s", got)
	}
	if reason := ccNativeStopReason(t, string(got)); reason != "stop" {
		t.Fatalf("non-tool_use finish stays: %q", reason)
	}
	if bytes.Equal(got, []byte(body)) {
		t.Fatalf("a removal must re-encode: %q", got)
	}
}

// ntgBEmptyInputBodies are the two declarations whose guard input is the
// empty document — a tool_use without an input member and one with an
// explicit empty object — each beside a denied bash call.
var ntgBEmptyInputBodies = map[string]string{
	"no input member": `{"id":"m","content":[{"type":"tool_use","id":"t2","name":"calculator"},` +
		`{"type":"tool_use","id":"t1","name":"bash"}],"stop_reason":"tool_use"}`,
	"empty object input": `{"id":"m","content":[{"type":"tool_use","id":"t2","name":"calculator","input":{}},` +
		`{"type":"tool_use","id":"t1","name":"bash"}],"stop_reason":"tool_use"}`,
}

// NTG-B-05 the declared-args guard on the JSON surface: a tool_use
// without an input member and one with an explicit empty object both
// reach the guard as the empty document "{}".
func ntgBJ05ArgsGuard(t *testing.T) {
	const deniedBody = `{"id":"m","content":[{"type":"tool_use","id":"t2","name":"calculator",` +
		`"input":{"expr":"SECRET-QQ5"}}],"stop_reason":"tool_use"}`
	got, denied := gateWith(sseArgsDenyRow("calculator", "SECRET-QQ5")).gateNativeToolUseJSON(context.Background(), "org-1", "*", []byte(deniedBody))
	if len(denied) != 1 || denied[0] != "calculator" {
		t.Fatalf("args-guard denial: %v", denied)
	}
	ntgBJEmptyContent(t, string(got))
	if reason := ccNativeStopReason(t, string(got)); reason != "end_turn" {
		t.Fatalf("finish must rewrite: %q", reason)
	}

	engine := gateWith(denyTool("bash"), sseArgsDenyRow("calculator", "SECRET-QQ5"))
	for name, body := range ntgBEmptyInputBodies {
		got, denied = engine.gateNativeToolUseJSON(context.Background(), "org-1", "*", []byte(body))
		if len(denied) != 1 || denied[0] != "bash" {
			t.Fatalf("%s: denial list: %v", name, denied)
		}
		blocks := ccNativeContentBlocks(t, string(got))
		if len(blocks) != 1 || blocks[0]["name"] != "calculator" {
			t.Fatalf("%s: calculator must survive: %s", name, got)
		}
		if reason := ccNativeStopReason(t, string(got)); reason != "tool_use" {
			t.Fatalf("%s: a survivor keeps the finish: %q", name, reason)
		}
	}
	ntgBPinsArgsEmptyDoc(t)
}

// ntgBPinsArgsEmptyDoc pins that both empty-input declarations reach the
// args guard as exactly "{}": a rule matching only that document denies
// each and empties the content.
func ntgBPinsArgsEmptyDoc(t *testing.T) {
	t.Helper()
	engine := gateWith(denyTool("bash"), sseArgsDenyRow("calculator", `^[{][}]$`))
	for name, body := range ntgBEmptyInputBodies {
		got, denied := engine.gateNativeToolUseJSON(context.Background(), "org-1", "*", []byte(body))
		if len(denied) != 2 || denied[0] != "calculator" || denied[1] != "bash" {
			t.Fatalf("%s: the empty document must deny the call: %v", name, denied)
		}
		ntgBJEmptyContent(t, string(got))
		if reason := ccNativeStopReason(t, string(got)); reason != "end_turn" {
			t.Fatalf("%s: an empty call list must rewrite the finish: %q", name, reason)
		}
	}
}

// NTG-B-06 blocks that do not parse as policy-visible heads pass
// byte-verbatim; the denied named call drops and the finish rewrites.
func ntgBJ06UnparseableKeep(t *testing.T) {
	const body = `{"id":"m","content":[5,{"type":"text","text":"t"},"junk",` +
		`{"type":"tool_use","name":123},{"type":"tool_use","id":"t1","name":"bash"}],"stop_reason":"tool_use"}`
	got, denied := gateWith(denyTool("bash")).gateNativeToolUseJSON(context.Background(), "org-1", "*", []byte(body))
	if len(denied) != 1 || denied[0] != "bash" {
		t.Fatalf("denied list: %v", denied)
	}
	var doc struct {
		Content    []json.RawMessage `json:"content"`
		StopReason string            `json:"stop_reason"`
	}
	if err := json.Unmarshal(got, &doc); err != nil {
		t.Fatalf("gated body must decode: %v", err)
	}
	want := []string{`5`, `{"type":"text","text":"t"}`, `"junk"`, `{"type":"tool_use","name":123}`}
	if len(doc.Content) != len(want) {
		t.Fatalf("kept blocks: %s", got)
	}
	for i := range want {
		if !bytes.Equal(doc.Content[i], []byte(want[i])) {
			t.Fatalf("unparseable block must pass verbatim: %q != %q", doc.Content[i], want[i])
		}
	}
	if doc.StopReason != "end_turn" {
		t.Fatalf("no tool_use survived: %q", doc.StopReason)
	}
}

// NTG-B-07 nothing removed = byte identity, even with a tool_use finish in
// the body and even under live args-gate rows (the guard runs, passes).
func ntgBJ07NothingRemoved(t *testing.T) {
	const textOnly = `{"id":"m","content":[{"type":"text","text":"only"}],"stop_reason":"tool_use"}`
	got, denied := gateWith(denyTool("shell")).gateNativeToolUseJSON(context.Background(), "org-1", "*", []byte(textOnly))
	if !bytes.Equal(got, []byte(textOnly)) || denied != nil {
		t.Fatalf("a tool-free body must stay byte-identical: %q %v", got, denied)
	}
	const calcOnly = `{"id":"m","content":[{"type":"tool_use","id":"t2","name":"calculator","input":{}}],"stop_reason":"tool_use"}`
	got, denied = gateWith(sseArgsDenyRow("calculator", "NOT-MARKER")).gateNativeToolUseJSON(context.Background(), "org-1", "*", []byte(calcOnly))
	if !bytes.Equal(got, []byte(calcOnly)) || denied != nil {
		t.Fatalf("a passing guard must stay byte-identical: %q %v", got, denied)
	}
}

// NTG-B-08 nativeStopReason, nativeStripToolFinish and nativeDeniedWarn
// contracts at their own entry points.
func ntgBJ08UnitPins(t *testing.T) {
	ntgBPinsStopReason(t)
	ntgBPinsStripToolFinish(t)
	ntgBPinsDeniedWarn(t)
}

// ntgBPinsStopReason pins nativeStopReason: a quoted string passes, a
// number and nil do not.
func ntgBPinsStopReason(t *testing.T) {
	t.Helper()
	if reason, ok := nativeStopReason(json.RawMessage(`"tool_use"`)); !ok || reason != "tool_use" {
		t.Fatalf(`nativeStopReason("tool_use") = %q,%v`, reason, ok)
	}
	if reason, ok := nativeStopReason(json.RawMessage(`5`)); ok || reason != "" {
		t.Fatalf(`nativeStopReason(5) = %q,%v`, reason, ok)
	}
	if reason, ok := nativeStopReason(nil); ok || reason != "" {
		t.Fatalf("nativeStopReason(nil) = %q,%v", reason, ok)
	}
}

// ntgBPinsStripToolFinish pins nativeStripToolFinish: only stop_reason
// is rewritten and a missing member is never invented.
func ntgBPinsStripToolFinish(t *testing.T) {
	t.Helper()
	doc := map[string]json.RawMessage{"stop_reason": json.RawMessage(`"tool_use"`), "max_tokens": json.RawMessage(`77`)}
	nativeStripToolFinish(doc)
	if string(doc["stop_reason"]) != `"end_turn"` || string(doc["max_tokens"]) != `77` {
		t.Fatalf("strip must rewrite only stop_reason: %v", doc)
	}
	doc = map[string]json.RawMessage{"other": json.RawMessage(`1`)}
	nativeStripToolFinish(doc)
	if _, ok := doc["stop_reason"]; ok {
		t.Fatalf("strip must not invent stop_reason: %v", doc)
	}
}

// ntgBPinsDeniedWarn pins nativeDeniedWarn: empty denials stay silent,
// non-empty ones log the org and the tool list.
func ntgBPinsDeniedWarn(t *testing.T) {
	t.Helper()
	var buf bytes.Buffer
	warn := slog.New(slog.NewTextHandler(&buf, nil))
	nativeDeniedWarn(warn, "org-9", nil)
	if buf.Len() != 0 {
		t.Fatalf("empty denials must stay silent: %q", buf.String())
	}
	nativeDeniedWarn(warn, "org-9", []string{"bash", "shell"})
	logged := buf.String()
	for _, want := range []string{"tool policy denied native tool_use", "org=org-9", "tools=bash,shell"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("warn log missing %q: %q", want, logged)
		}
	}
}

// NTG-B-09 rewriteNativeStopReason and spliceNativeDataLine at their own
// entry points: every early-return arm passes the frame through, a
// successful rewrite stays a single spliced data line with raw values.
func ntgBJ08SplicePins(t *testing.T) {
	ntgBPinsRewriteStopReason(t)
	ntgBPinsSpliceFolds(t)
}

// ntgBPinsRewriteStopReason pins rewriteNativeStopReason at its own
// entry point: every early-return arm passes the frame through and a
// successful rewrite swaps only the stop_reason member.
func ntgBPinsRewriteStopReason(t *testing.T) {
	t.Helper()
	frame := []byte("data: " + `{"delta":5}` + "\n")
	if out, ok := rewriteNativeStopReason(frame, []byte(`{"delta":5}`)); ok || !bytes.Equal(out, frame) {
		t.Fatalf("non-object delta must pass through: ok=%v out=%q", ok, out)
	}
	if out, ok := rewriteNativeStopReason(frame, []byte(`{"delta":{"type":"text_delta"}}`)); ok || !bytes.Equal(out, frame) {
		t.Fatalf("missing stop_reason must pass through: ok=%v out=%q", ok, out)
	}
	if out, ok := rewriteNativeStopReason(frame, []byte(`not-json`)); ok || !bytes.Equal(out, frame) {
		t.Fatalf("unparseable payload must pass through: ok=%v out=%q", ok, out)
	}
	const payload = `{"delta":{"stop_reason":"tool_use"},"type":"message_delta","usage":{"x":1}}`
	out, ok := rewriteNativeStopReason([]byte(ccFrame("message_delta", payload)), []byte(payload))
	if !ok || string(out) != ccFrame("message_delta", `{"delta":{"stop_reason":"end_turn"},"type":"message_delta","usage":{"x":1}}`) {
		t.Fatalf("rewrite: ok=%v out=%q", ok, out)
	}
}

// ntgBPinsSpliceFolds pins spliceNativeDataLine: a frame without a data
// line passes through and a multi-data run folds into one spliced line.
func ntgBPinsSpliceFolds(t *testing.T) {
	t.Helper()
	noData := []byte("event: x\n\n")
	if o, ok := spliceNativeDataLine(noData, map[string]json.RawMessage{"index": json.RawMessage("9")}); ok || !bytes.Equal(o, noData) {
		t.Fatalf("frame without a data line must pass through: ok=%v out=%q", ok, o)
	}
	folded := []byte("event: x\ndata: 1\ndata: 2\n\n")
	o, ok := spliceNativeDataLine(folded, map[string]json.RawMessage{"index": json.RawMessage("9")})
	if !ok || !bytes.Equal(o, []byte("event: x\ndata: {\"index\":9}\n\n")) {
		t.Fatalf("multi-data frame must fold: ok=%v out=%q", ok, o)
	}
}

// ---- SSE-surface cases (NTG-B-10..29) ----

// NTG-B-10 an org with no response gates is a byte-identity passthrough
// for every frame shape the relay can produce: comments, LF/CRLF
// terminators, no-space and multi-line data, malformed JSON, scalars.
func ntgBS01InactiveIdentity(t *testing.T) {
	in := ccMsgStartFrame +
		": keepalive\n\n" +
		ccTextStartFrame + ccTextDeltaFrame + ccTextStopFrame +
		ccBashStartFrame + ccBashDeltaFrame + ccBashStopFrame +
		ccCalcStartFrame + ccCalcDeltaFrame + ccCalcStopFrame +
		"data: not-json\n\n" +
		"data: 5\n\n" +
		"data: {\"a\":tru\n\n" +
		"data:{\"type\":\"message_stop\"}\n\n" +
		"data: {\"a\":\ndata: 1}\n\n" +
		"event: ping\r\ndata: {\"type\":\"ping\"}\r\n\r\n" +
		ntgBEndTurnPlain +
		ccStopFrame
	if out := ntgBDrain(t, in, ntgBInactiveEngine()); out != in {
		t.Fatalf("inactive gate must stay byte-identical:\nin  %q\nout %q", in, out)
	}
}

// NTG-B-11 one denied run: its frames never surface, later indices shift
// down by exact splices (member order normalizes, values stay raw), a
// surviving call keeps the tool_use finish verbatim.
func ntgBS02DeniedShiftExact(t *testing.T) {
	in := ccMsgStartFrame +
		ccTextStartFrame + ccTextDeltaFrame + ccTextStopFrame +
		ccBashStartFrame + ccBashDeltaFrame + ccBashStopFrame +
		ccCalcStartFrame + ccCalcDeltaFrame + ccCalcStopFrame +
		ccDeltaFrame + ccStopFrame
	want := ccMsgStartFrame +
		ccTextStartFrame + ccTextDeltaFrame + ccTextStopFrame +
		ntgBCalcStartShift1 + ntgBCalcDeltaShift1 + ntgBCalcStopShift1 +
		ccDeltaFrame + ccStopFrame
	out := ntgBDrain(t, in, ntgBEngine(denyTool("bash")))
	if out != want {
		t.Fatalf("denied-run shift mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-12 every declared call denied: the stream reduces to the envelope
// frames and a rewritten finish whose usage keeps raw int64 precision.
func ntgBS03AllDeniedFinish(t *testing.T) {
	in := ccMsgStartFrame +
		ccBashStartFrame + ccBashDeltaFrame + ccBashStopFrame +
		ccCalcStartFrame + ccCalcDeltaFrame + ccCalcStopFrame +
		ntgBBigFinishIn + ccStopFrame
	want := ccMsgStartFrame + ntgBBigFinishOut + ccStopFrame
	if out := ntgBDrain(t, in, ntgBEngine(denyTool("bash"), denyTool("calculator"))); out != want {
		t.Fatalf("all-denied stream mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-13 message_delta frames that do not parse (or carry no tool_use
// finish while nothing was removed) forward raw.
func ntgBS04MalformedFinishRaw(t *testing.T) {
	in := ccMsgStartFrame +
		ccFrame("message_delta", `{"delta":5}`) +
		ccFrame("message_delta", `{"type":"message_delta","delta":{}}`) +
		ccDeltaFrame +
		ccFrame("message_delta", `{"delta":`) + // unparseable finish under the active gate
		ccStopFrame
	if out := ntgBDrain(t, in, ntgBEngine(denyTool("bash"))); out != in {
		t.Fatalf("malformed finish shapes must pass raw:\nout %q\nwant %q", out, in)
	}
}

// NTG-B-14 a finish inside an unresolved run discards the run fail-closed
// and rewrites the stranded tool_use finish to end_turn.
func ntgBS05FinishWhileHold(t *testing.T) {
	in := ccMsgStartFrame + ccCalcStartFrame + ccDeltaFrame + ccStopFrame
	want := ccMsgStartFrame + ntgBEndTurnFinish + ccStopFrame
	out := ntgBDrain(t, in, ntgBEngine(denyTool("bash")))
	if out != want {
		t.Fatalf("finish-while-hold mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-15 unknown events never touch gate state: index renumbering and
// the tolerant integer reader apply (exact int64, integral float, string /
// fractional / out-of-range / missing / unparseable raw), and no-data
// frames pass through.
func ntgBS06UnknownEvents(t *testing.T) {
	v4out := ccFrame("vendor_ping", `{"index":2,"note":"FLOATIDX","type":"vendor_ping"}`)
	v7out := ccFrame("vendor_ping", `{"index":8,"note":"SHIFTED","type":"vendor_ping"}`)
	in := ccMsgStartFrame + ccBashStartFrame +
		ccFrame("vendor_ping", `{"type":"vendor_ping","note":"NOIDX"}`) +
		ccFrame("vendor_ping", `{"type":"vendor_ping","index":0,"note":"ZEROIDX"}`) +
		ccFrame("vendor_ping", `{"type":"vendor_ping","index":"7","note":"STRIDX"}`) +
		ccFrame("vendor_ping", `{"type":"vendor_ping","index":3.0,"note":"FLOATIDX"}`) +
		ccFrame("vendor_ping", `{"type":"vendor_ping","index":3.5,"note":"FRACIDX"}`) +
		ccFrame("vendor_ping", `{"type":"vendor_ping","index":1e400,"note":"HUGEIDX"}`) +
		ccFrame("vendor_ping", `{"type":"vendor_ping","index":9,"note":"SHIFTED"}`) +
		ccFrame("vendor_ping", `{"zz":"BADJSON"`) +
		"event: vendor_ping\n\n" +
		ntgBEndTurnPlain + ccStopFrame
	want := ccMsgStartFrame +
		ccFrame("vendor_ping", `{"type":"vendor_ping","note":"NOIDX"}`) +
		ccFrame("vendor_ping", `{"type":"vendor_ping","index":0,"note":"ZEROIDX"}`) +
		// numeric-string indices coerce through the tolerant reader and shift
		ccFrame("vendor_ping", `{"index":6,"note":"STRIDX","type":"vendor_ping"}`) +
		v4out +
		ccFrame("vendor_ping", `{"type":"vendor_ping","index":3.5,"note":"FRACIDX"}`) +
		ccFrame("vendor_ping", `{"type":"vendor_ping","index":1e400,"note":"HUGEIDX"}`) +
		v7out +
		ccFrame("vendor_ping", `{"zz":"BADJSON"`) +
		"event: vendor_ping\n\n" +
		ntgBEndTurnPlain + ccStopFrame
	out := ntgBDrain(t, in, ntgBEngine(denyTool("bash")))
	if out != want {
		t.Fatalf("vendor_ping routing mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-16 a nameless tool_use fails closed; a re-declared quarantined
// index cannot resurrect the denial; a second nameless start removes
// again; every trailing frame of both quarantines swallows.
func ntgBS07NamelessRedeclare(t *testing.T) {
	start3 := ccFrame("content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"toolu_x"}}`)
	start4 := ccFrame("content_block_start", `{"type":"content_block_start","index":4,"content_block":{"type":"tool_use","id":"toolu_y"}}`)
	delta3 := ccFrame("content_block_delta", `{"type":"content_block_delta","index":3,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
	stop3 := ccFrame("content_block_stop", `{"type":"content_block_stop","index":3}`)
	delta4 := ccFrame("content_block_delta", `{"type":"content_block_delta","index":4,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
	stop4 := ccFrame("content_block_stop", `{"type":"content_block_stop","index":4}`)
	in := ccMsgStartFrame + start3 + start3 + start4 + delta3 + stop3 + delta4 + stop4 + ccDeltaFrame + ccStopFrame
	want := ccMsgStartFrame + ntgBEndTurnFinish + ccStopFrame
	out := ntgBDrain(t, in, ntgBEngine(denyTool("bash")))
	if out != want {
		t.Fatalf("nameless redeclare mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-17 a content_block_start that declares tool_use but fails its own
// decode is a protocol violation with nothing held: it forwards raw (and
// so do the well-formed frames behind it while nothing was removed).
func ntgBS08StartViolation(t *testing.T) {
	bad := ccFrame("content_block_start", `{"type":"content_block_start","index":"NaN","content_block":{"type":"tool_use","id":"toolu_b"}}`)
	in := ccMsgStartFrame + bad + ccDeltaFrame + ccStopFrame
	if out := ntgBDrain(t, in, ntgBEngine(denyTool("bash"))); out != in {
		t.Fatalf("unparseable start must forward raw:\nout %q\nwant %q", out, in)
	}
}

// NTG-B-18 quarantine junk handling: mangled deltas swallow while the
// decided index is quarantined (parse failure, quarantined index,
// unrecoverable no-index shape), a junk delta of a NON-quarantined index
// still forwards through the shifted splice, and after the quarantine
// closes the same shapes pass raw.
func ntgBS09QuarantineJunk(t *testing.T) {
	badDelta1 := ccFrame("content_block_delta", `{"type":"content_block_delta","index":1,"zz":"JUNKQ1"`)
	badDelta2 := ccFrame("content_block_delta", `{"type":"content_block_delta","index":1,"delta":5,"zz":"JUNKQ2"}`)
	keepDelta := ccFrame("content_block_delta", `{"type":"content_block_delta","index":2,"delta":5,"zz":"JUNKKEEP"}`)
	noIdxDelta := ccFrame("content_block_delta", `{"zz":"JUNKQ4","delta":5}`)
	junk3 := ccFrame("content_block_delta", `{"type":"content_block_delta","delta":5,"zz":"JUNKQ3"}`)
	keepOut := ccFrame("content_block_delta", `{"delta":5,"index":1,"type":"content_block_delta","zz":"JUNKKEEP"}`)
	in := ccMsgStartFrame + ccBashStartFrame + badDelta1 + badDelta2 + keepDelta + noIdxDelta +
		ccBashDeltaFrame + ccBashStopFrame + junk3 + ntgBEndTurnPlain + ccStopFrame
	want := ccMsgStartFrame + keepOut + junk3 + ntgBEndTurnPlain + ccStopFrame
	out := ntgBDrain(t, in, ntgBEngine(denyTool("bash")))
	if out != want {
		t.Fatalf("quarantine junk mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-19 a malformed delta inside a held run discards the run and
// swallows with it; the finish rewrites to end_turn.
func ntgBS10HoldBroken(t *testing.T) {
	broken := ccFrame("content_block_delta", `{"index":2,"zz":"HOLDBREAK","delta":{"type":`)
	in := ccMsgStartFrame + ccCalcStartFrame + broken + ccDeltaFrame + ccStopFrame
	want := ccMsgStartFrame + ntgBEndTurnFinish + ccStopFrame
	if out := ntgBDrain(t, in, ntgBEngine(denyTool("bash"))); out != want {
		t.Fatalf("hold-broken mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-20 protocol mismatches fail closed and keep the visible stream
// contiguous: a wrong-type delta discards its own run silently, a
// mismatched delta discards the held run and forwards shifted, and later
// stops shift with the accumulated removals.
func ntgBS11MismatchTrio(t *testing.T) {
	dtWrong := ccFrame("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"WRONGTYPE"}}`)
	stop2 := ccFrame("content_block_stop", `{"type":"content_block_stop","index":2}`)
	dtA := ccFrame("content_block_delta", `{"type":"content_block_delta","index":5,"delta":{"type":"input_json_delta","partial_json":"{\"x\":\"MISMATCH-A\"}"}}`)
	dtAout := ccFrame("content_block_delta", `{"delta":{"type":"input_json_delta","partial_json":"{\"x\":\"MISMATCH-A\"}"},"index":3,"type":"content_block_delta"}`)
	stop5 := ccFrame("content_block_stop", `{"type":"content_block_stop","index":5}`)
	stop5out := ccFrame("content_block_stop", `{"index":3,"type":"content_block_stop"}`)
	stop9 := ccFrame("content_block_stop", `{"type":"content_block_stop","index":9}`)
	stop9out := ccFrame("content_block_stop", `{"index":7,"type":"content_block_stop"}`)
	in := ccMsgStartFrame + ccCalcStartFrame + dtWrong + stop2 +
		ccCalcStartFrame + dtA + stop5 + stop9 + ntgBEndTurnPlain + ccStopFrame
	want := ccMsgStartFrame + dtAout + stop5out + stop9out + ntgBEndTurnPlain + ccStopFrame
	if out := ntgBDrain(t, in, ntgBEngine(denyTool("bash"))); out != want {
		t.Fatalf("mismatch trio mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-21 a cleanly resolved allowed run releases byte-verbatim when no
// removal ever happened (shift zero), finish included.
func ntgBS12ReleaseVerbatim(t *testing.T) {
	in := ccMsgStartFrame + ccCalcStartFrame + ccCalcDeltaFrame + ccCalcStopFrame + ccDeltaFrame + ccStopFrame
	if out := ntgBDrain(t, in, ntgBEngine(denyTool("bash"))); out != in {
		t.Fatalf("verbatim release mismatch:\nout %q\nwant %q", out, in)
	}
}

// NTG-B-22 every declared-input shape of an allowed run resolves and
// releases byte-verbatim: a complete input, a whitespace-only object
// (raw-preserved), and a start without any input member.
func ntgBS13StartInputVariants(t *testing.T) {
	starts := []string{
		ccFrame("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{"expr":"9+9"}}}`),
		ccFrame("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{ }}}`),
		ccFrame("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator"}}`),
	}
	for _, start := range starts {
		in := ccMsgStartFrame + start + ccCalcStopFrame + ccDeltaFrame + ccStopFrame
		if out := ntgBDrain(t, in, ntgBEngine(denyTool("bash"))); out != in {
			t.Fatalf("declared-input release must stay verbatim:\nin  %q\nout %q", in, out)
		}
	}
}

// NTG-B-23 the args guard on the SSE surface: an accumulation split across
// partials denies at the stop, a complete declaration denies at the start;
// both reduce the stream to the rewritten envelope.
func ntgBS14ArgsDenyRuns(t *testing.T) {
	dtSe := ccFrame("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"SE"}}`)
	dtCret := ccFrame("content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"CRET"}}`)
	in := ccMsgStartFrame + ccCalcStartFrame + dtSe + dtCret + ccCalcStopFrame + ccDeltaFrame + ccStopFrame
	want := ccMsgStartFrame + ntgBEndTurnFinish + ccStopFrame
	engine := ntgBEngine(sseArgsDenyRow("calculator", "SECRET"))
	if out := ntgBDrain(t, in, engine); out != want {
		t.Fatalf("args deny at stop mismatch:\nout %q\nwant %q", out, want)
	}

	startSecret := ccFrame("content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{"expr":"SECRET"}}}`)
	in = ccMsgStartFrame + startSecret + ccCalcDeltaFrame + ccCalcStopFrame + ccDeltaFrame + ccStopFrame
	if out := ntgBDrain(t, in, engine); out != want {
		t.Fatalf("args deny at declaration mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-24 the bounded-hold caps each discard an allowed run fail-closed:
// the frame-count ceiling, the accumulated-args ceiling, and the buffered
// frame-bytes ceiling. Every discarded run reduces to the rewritten
// envelope.
func ntgBS15HoldCaps(t *testing.T) {
	want := ccMsgStartFrame + ntgBEndTurnFinish + ccStopFrame
	engine := ntgBEngine(denyTool("bash"))

	var frames strings.Builder
	frames.WriteString(ccMsgStartFrame)
	frames.WriteString(ccCalcStartFrame)
	for i := 0; i < nativeHoldMaxFrames; i++ { // the 4096th delta crosses the frame-count cap
		frames.WriteString(ccFrame("content_block_delta",
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"n\":`+strconv.Itoa(i)+`}"}}`))
	}
	frames.WriteString(ccCalcStopFrame + ccDeltaFrame + ccStopFrame)
	if out := ntgBDrain(t, frames.String(), engine); out != want {
		t.Fatalf("frame-count cap mismatch:\nout %q", out)
	}

	big := ccMsgStartFrame + ccCalcStartFrame +
		ntgBBigDelta(nativeHoldMaxArgsBytes/2+1) + // first half accepted
		ntgBBigDelta(nativeHoldMaxArgsBytes/2+1) + // second half crosses the args cap
		ccCalcStopFrame + ccDeltaFrame + ccStopFrame
	if out := ntgBDrain(t, big, engine); out != want {
		t.Fatalf("args cap mismatch:\nout %q", out)
	}

	padded := ccMsgStartFrame + ccCalcStartFrame +
		ntgBPaddedDelta(nativeHoldMaxFramesBytes/3) +
		ntgBPaddedDelta(nativeHoldMaxFramesBytes/3) +
		ntgBPaddedDelta(nativeHoldMaxFramesBytes/3+1) + // third frame crosses the bytes cap
		ccCalcStopFrame + ccDeltaFrame + ccStopFrame
	if out := ntgBDrain(t, padded, engine); out != want {
		t.Fatalf("frame-bytes cap mismatch:\nout %q", out)
	}
}

// NTG-B-25 a frame whose buffered lines cross the frame-buffer limit fails
// the stream with ErrSSELineLimit, keeping only the already-delivered
// prefix.
func ntgBS16LineLimit(t *testing.T) {
	in := ccMsgStartFrame + "event: ping\ndata: " + strings.Repeat("a", apiformat.SSEStreamLineLimit/2) +
		"\ndata: " + strings.Repeat("b", apiformat.SSEStreamLineLimit/2) + "\n\n"
	g := newNativeToolGateReader(context.Background(), strings.NewReader(in), ntgBEngine(denyTool("bash")), "org-1", "*")
	out, err := io.ReadAll(g)
	if !errors.Is(err, apiformat.ErrSSELineLimit) {
		t.Fatalf("oversized frame must fail with ErrSSELineLimit: %v", err)
	}
	if string(out) != ccMsgStartFrame {
		t.Fatalf("only the delivered prefix must survive: %q", out)
	}
}

// NTG-B-26 the salvage rule at a boundary-aligned cut: a cut that lands
// exactly after a data line routes the held frame — a denied start still
// drops, a salvaged allowed start holds and discards fail-closed at the
// clean end, and a salvaged ordinary block surfaces through the shifted
// path (visible renumbering, the salvage separator after its data line).
func ntgBS17SalvageTails(t *testing.T) {
	bashTail := ccMsgStartFrame + "event: content_block_start\ndata: " +
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash","input":{}}}` + "\n"
	if out := ntgBDrain(t, bashTail, ntgBEngine(denyTool("bash"))); out != ccMsgStartFrame {
		t.Fatalf("salvaged denied start must still drop: %q", out)
	}
	calcTail := ccMsgStartFrame + "event: content_block_start\ndata: " +
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":{}}}` + "\n"
	if out := ntgBDrain(t, calcTail, ntgBEngine(denyTool("bash"))); out != ccMsgStartFrame {
		t.Fatalf("salvaged allowed start must discard at the clean end: %q", out)
	}

	textTail := ccMsgStartFrame + ccBashStartFrame + ccBashDeltaFrame + ccBashStopFrame +
		"event: content_block_start\ndata: " +
		`{"type":"content_block_start","index":3,"content_block":{"type":"text","text":"tail"}}` + "\n"
	want := ccMsgStartFrame + "event: content_block_start\ndata: " +
		`{"content_block":{"type":"text","text":"tail"},"index":2,"type":"content_block_start"}` + "\n\r\n"
	out := ntgBDrain(t, textTail, ntgBEngine(denyTool("bash")))
	if out != want {
		t.Fatalf("salvaged ordinary block must surface shifted:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-27 a torn tail cut mid-line forwards raw at the clean end.
func ntgBS18TornTail(t *testing.T) {
	in := ccMsgStartFrame + `data: {"type":"me`
	if out := ntgBDrain(t, in, ntgBEngine(denyTool("bash"))); out != in {
		t.Fatalf("torn tail must forward raw:\nout %q\nwant %q", out, in)
	}
}

// NTG-B-28 a cancelled context fails open (D-15): held allowed frames
// release through the shifted path after earlier removals, and decided
// denials stay dropped.
func ntgBS19CancelFails(t *testing.T) {
	chunks := []string{
		ccMsgStartFrame, ccBashStartFrame, ccBashDeltaFrame, ccBashStopFrame,
		ccCalcStartFrame, ccCalcDeltaFrame,
	}
	want := ccMsgStartFrame + ntgBCalcStartShift1 + ntgBCalcDeltaShift1
	out := ntgBStagedDrain(t, chunks, ntgBEngine(denyTool("bash")))
	if out != want {
		t.Fatalf("D-15 release mismatch:\nout %q\nwant %q", out, want)
	}

	out = ntgBStagedDrain(t, []string{ccMsgStartFrame, ccBashStartFrame}, ntgBEngine(denyTool("bash")))
	if out != ccMsgStartFrame {
		t.Fatalf("a decided denial stays dropped across the cancel: %q", out)
	}
}

// NTG-B-29 a nil policy engine never activates (fail-open arms) and a
// message_stop with an open held run discards it at the protocol end.
func ntgBS20NilEngine(t *testing.T) {
	in := ccMsgStartFrame +
		ccBashStartFrame + ccBashDeltaFrame + ccBashStopFrame +
		ccCalcStartFrame + ccCalcDeltaFrame + ccCalcStopFrame +
		ccDeltaFrame + ccStopFrame
	if out := ntgBDrain(t, in, nil); out != in {
		t.Fatalf("a nil engine must pass everything verbatim:\nout %q", out)
	}

	in = ccMsgStartFrame + ccCalcStartFrame + ccStopFrame
	want := ccMsgStartFrame + ccStopFrame
	if out := ntgBDrain(t, in, ntgBEngine(denyTool("bash"))); out != want {
		t.Fatalf("message_stop with a held run must discard it:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-30 the JSON surface passes bodies that never shape into a native
// message byte-verbatim: non-object envelopes, objects whose content is
// not a block array, and objects with no content at all.
func ntgBJ10UnshapedBodies(t *testing.T) {
	for _, body := range []string{`[1,2,3]`, `not json`, `{"content":{}}`, `{"content":[]}`, `{}`} {
		got, denied := gateWith(denyTool("bash")).gateNativeToolUseJSON(context.Background(), "org-1", "*", []byte(body))
		if denied != nil || !bytes.Equal(got, []byte(body)) {
			t.Fatalf("unshaped body must pass byte-verbatim: %q -> %q %v", body, got, denied)
		}
	}
}

// NTG-B-31 a start over an open allowed run discards it fail-closed; the
// denied index's trailing frames swallow and the stranded finish rewrites.
func ntgBS21HoldStartOverlap(t *testing.T) {
	in := ccMsgStartFrame +
		ccCalcStartFrame + // hold opens for calculator
		ccBashStartFrame + // overlapping declaration: discard the hold, deny bash
		ccCalcDeltaFrame + ccCalcStopFrame + // discarded run's frames swallow
		ccDeltaFrame + ccStopFrame
	want := ccMsgStartFrame + ntgBEndTurnFinish + ccStopFrame
	out := ntgBDrain(t, in, ntgBEngine(denyTool("bash")))
	if out != want {
		t.Fatalf("hold-overlap mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-32 while the gate is active: another block's stop discards an open
// hold and rides the shifted path, text frames pass through the empty-hold
// delta path, and a block-protocol stop whose payload does not parse hits
// the violation path with no quarantine left and forwards raw.
func ntgBS33ActiveGateShapes(t *testing.T) {
	junkStop := ccFrame("content_block_stop", `{"type":"content_block_stop","index":"NaN"}`)
	in := ccMsgStartFrame +
		ccBashStartFrame + // deny bash, shift 1, quarantine index 1
		ccTextStartFrame + ccTextDeltaFrame + // text block passes the active gate
		ccBashStopFrame + // denied index's stop closes the swallow
		junkStop + // unparseable index: violation with no quarantine left
		ccDeltaFrame + ccStopFrame
	want := ccMsgStartFrame +
		ccTextStartFrame + ccTextDeltaFrame +
		junkStop +
		ntgBEndTurnFinish + ccStopFrame
	out := ntgBDrain(t, in, ntgBEngine(denyTool("bash")))
	if out != want {
		t.Fatalf("active-gate shape mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-33 a stop for a different index than the held run discards it
// fail-closed and forwards through the shifted path.
func ntgBS32HoldStopMismatch(t *testing.T) {
	in := ccMsgStartFrame +
		ccCalcStartFrame + // hold opens for calculator (index 2)
		ccBashStopFrame + // another block's stop: discard the hold, forward shifted
		ccCalcDeltaFrame + ccCalcStopFrame + // discarded run's frames swallow
		ccDeltaFrame + ccStopFrame
	want := ccMsgStartFrame +
		ccFrame("content_block_stop", `{"index":0,"type":"content_block_stop"}`) +
		ntgBEndTurnFinish + ccStopFrame
	out := ntgBDrain(t, in, ntgBEngine(denyTool("bash")))
	if out != want {
		t.Fatalf("hold-stop mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-34 a delta for another index than the held run discards it
// fail-closed and rides the shifted path; a re-declared discarded index
// swallows; a later allowed hold discarded by a mismatched stop shifts
// twice, and a shifted-below index passes unrenumbered.
func ntgBS34DeltaMismatchSplice(t *testing.T) {
	in := ccMsgStartFrame +
		ccCalcStartFrame + // hold opens for calculator (index 2)
		ccBashDeltaFrame + // another block's delta: discard the hold, splice to index 0
		ccBashStopFrame + // hold already discarded: shifted splice to index 0
		ccCalcDeltaFrame + ccCalcStopFrame + // discarded run's frames swallow, quarantine closes
		ccCalcStartFrame + // re-declared index holds anew (quarantine cleared)
		ccTextStopFrame + // another block's stop: discard again (shift 2)
		ccDeltaFrame + ccStopFrame
	want := ccMsgStartFrame +
		ccFrame("content_block_delta", `{"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"ls\"}"},"index":0,"type":"content_block_delta"}`) +
		ccFrame("content_block_stop", `{"index":0,"type":"content_block_stop"}`) +
		ccTextStopFrame +
		ntgBEndTurnFinish + ccStopFrame
	out := ntgBDrain(t, in, ntgBEngine(denyTool("bash")))
	if out != want {
		t.Fatalf("delta-mismatch splice mismatch:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-39 the deny quarantine outranks every hold-mismatch arm: a
// quarantined index's delta or stop arriving inside another tool's open
// hold swallows without discarding the hold, so the survivor releases at
// its own stop through the shifted splice and keeps the finish raw.
func ntgBS39QuarantineInsideHold(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			"quarantined delta inside the hold",
			ccMsgStartFrame + ccBashStartFrame + ccCalcStartFrame + ccBashDeltaFrame + ccCalcDeltaFrame + ccCalcStopFrame + ccDeltaFrame + ccStopFrame,
			ccMsgStartFrame + ntgBCalcStartShift1 + ntgBCalcDeltaShift1 + ntgBCalcStopShift1 + ccDeltaFrame + ccStopFrame,
		},
		{
			"quarantined stop inside the hold",
			ccMsgStartFrame + ccBashStartFrame + ccCalcStartFrame + ccBashStopFrame + ccCalcStopFrame + ccDeltaFrame + ccStopFrame,
			ccMsgStartFrame + ntgBCalcStartShift1 + ntgBCalcStopShift1 + ccDeltaFrame + ccStopFrame,
		},
	}
	for _, c := range cases {
		if out := ntgBDrain(t, c.in, ntgBEngine(denyTool("bash"))); out != c.want {
			t.Fatalf("%s:\nout %q\nwant %q", c.name, out, c.want)
		}
	}
}

// NTG-B-35 a finish whose stop_reason only matches case-insensitively
// decodes into the reader struct but misses the exact-key re-decode, so
// the stranded-finish rewrite declines and the frame rides raw.
func ntgBJ11CaseInsensitiveFinish(t *testing.T) {
	deltaCase := ccFrame("message_delta", `{"type":"message_delta","delta":{"STOP_REASON":"tool_use"}}`)
	in := ccMsgStartFrame + ccBashStartFrame + deltaCase + ccStopFrame
	want := ccMsgStartFrame + deltaCase + ccStopFrame
	out := ntgBDrain(t, in, ntgBEngine(denyTool("bash")))
	if out != want {
		t.Fatalf("case-insensitive finish must ride raw:\nout %q\nwant %q", out, want)
	}
}

// NTG-B-36 spliceNativeDataLine's defensive contract: a caller-supplied
// member map carrying malformed raw JSON fails the marshal and the frame
// passes back verbatim with ok=false.
func ntgBS36SpliceMarshalGuard(t *testing.T) {
	frame := []byte(ccFrame("vendor_ping", `{"n":1}`))
	members := map[string]json.RawMessage{"n": json.RawMessage(`{invalid`)}
	out, ok := spliceNativeDataLine(frame, members)
	if ok || !bytes.Equal(out, frame) {
		t.Fatalf("malformed members must fail the splice verbatim: ok=%v out=%q", ok, out)
	}
	noData := []byte("event: x\n\n")
	if out, ok := spliceNativeDataLine(noData, map[string]json.RawMessage{"n": json.RawMessage(`1`)}); ok || !bytes.Equal(out, noData) {
		t.Fatalf("a frame without a data line must pass verbatim: ok=%v out=%q", ok, out)
	}
}

// ---- generated protocol scenarios ----

// ntgBGenStep labels one well-formed protocol piece a generated stream
// composes; input bytes map to steps by value%5.
type ntgBGenStep byte

const (
	ntgBGenMsgStart   ntgBGenStep = iota // message_start envelope
	ntgBGenTextRun                       // one ordinary text block run
	ntgBGenDeniedRun                     // one bash run the deny row removes
	ntgBGenAllowedRun                    // one calculator run that resolves as a keep
	ntgBGenFinish                        // a tool_use finish + message_stop pair
)

// ntgBGenSeed encodes one generated scenario: the first byte carries the
// ungated-org (0x40) and torn-tail (0x80) flags, every later byte one
// step.
func ntgBGenSeed(flags byte, steps ...ntgBGenStep) []byte {
	data := []byte{flags}
	for _, s := range steps {
		data = append(data, byte(s))
	}
	return data
}

// ntgBGenText renders the text run's wire frames at wire index i.
func ntgBGenText(i int) []string {
	return []string{
		ccFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"text","text":"gen"}}`, i)),
		ccFrame("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"text_delta","text":"gen"}}`, i)),
		ccFrame("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i)),
	}
}

// ntgBGenTextVis renders the text run's visible frames at visible slot i —
// the member-sorted re-encode an index rewrite produces.
func ntgBGenTextVis(i int) []string {
	return []string{
		ccFrame("content_block_start", fmt.Sprintf(`{"content_block":{"type":"text","text":"gen"},"index":%d,"type":"content_block_start"}`, i)),
		ccFrame("content_block_delta", fmt.Sprintf(`{"delta":{"type":"text_delta","text":"gen"},"index":%d,"type":"content_block_delta"}`, i)),
		ccFrame("content_block_stop", fmt.Sprintf(`{"index":%d,"type":"content_block_stop"}`, i)),
	}
}

// ntgBGenBash renders the denied bash run's wire frames at wire index i;
// a denied run contributes no visible frames.
func ntgBGenBash(i int) []string {
	return []string{
		ccFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"toolu_d","name":"bash","input":{}}}`, i)),
		ccFrame("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"ls\"}"}}`, i)),
		ccFrame("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i)),
	}
}

// ntgBGenCalc renders the allowed calculator run's wire frames at wire
// index i; ntgBGenCalcVis renders its visible form at visible slot i.
func ntgBGenCalc(i int) []string {
	return []string{
		ccFrame("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"toolu_c","name":"calculator","input":{}}}`, i)),
		ccFrame("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":"{\"expr\":\"1+1\"}"}}`, i)),
		ccFrame("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i)),
	}
}

func ntgBGenCalcVis(i int) []string {
	return []string{
		ccFrame("content_block_start", fmt.Sprintf(`{"content_block":{"type":"tool_use","id":"toolu_c","name":"calculator","input":{}},"index":%d,"type":"content_block_start"}`, i)),
		ccFrame("content_block_delta", fmt.Sprintf(`{"delta":{"type":"input_json_delta","partial_json":"{\"expr\":\"1+1\"}"},"index":%d,"type":"content_block_delta"}`, i)),
		ccFrame("content_block_stop", fmt.Sprintf(`{"index":%d,"type":"content_block_stop"}`, i)),
	}
}

// ntgBTornTail is the partial data line a torn-tail scenario appends.
const ntgBTornTail = `data: {"type":"me`

// ntgBGenRun folds one run label into a scenario: the wire frames enter
// the stream; the visible frames follow the shift rule — verbatim while
// no removal preceded the run, re-encoded at the visible slot otherwise.
func ntgBGenRun(in, want []string, wire, vis []string, removed bool) ([]string, []string) {
	if removed {
		return append(in, wire...), append(want, vis...)
	}
	return append(in, wire...), append(want, wire...)
}

// ntgBGenStream renders the wire frames a scenario encodes and the visible
// frames the gate contract derives from its labels alone: a denied run
// contributes nothing and shifts every later block down, and a finish
// rewrites to end_turn exactly while a removal happened and no call
// survived.
func ntgBGenStream(data []byte) (in, want []string) {
	if len(data) == 0 {
		return nil, nil // no flag byte: no steps either
	}
	runs, removed, kept := 0, 0, 0
	for _, b := range data[1:] {
		switch ntgBGenStep(b % 5) {
		case ntgBGenMsgStart:
			in, want = append(in, ccMsgStartFrame), append(want, ccMsgStartFrame)
		case ntgBGenTextRun:
			in, want = ntgBGenRun(in, want, ntgBGenText(runs), ntgBGenTextVis(runs-removed), removed > 0)
			runs++
		case ntgBGenDeniedRun:
			in = append(in, ntgBGenBash(runs)...)
			runs, removed = runs+1, removed+1
		case ntgBGenAllowedRun:
			in, want = ntgBGenRun(in, want, ntgBGenCalc(runs), ntgBGenCalcVis(runs-removed), removed > 0)
			runs, kept = runs+1, kept+1
		case ntgBGenFinish:
			fin := ccDeltaFrame
			if removed > 0 && kept == 0 {
				fin = ntgBEndTurnFinish
			}
			in, want = append(in, ccDeltaFrame, ccStopFrame), append(want, fin, ccStopFrame)
		}
	}
	return in, want
}

// ntgBCheckVisible checks the visible-frame contract: the gate must
// deliver exactly the expected frames in order — nothing missing, leaked,
// duplicated or out of order.
func ntgBCheckVisible(want []string, actual string) error {
	pos := 0
	for i, frame := range want {
		if !strings.HasPrefix(actual[pos:], frame) {
			if pos == len(actual) {
				return fmt.Errorf("visible frame %d of %d missing: output ended after %d bytes", i+1, len(want), pos)
			}
			return fmt.Errorf("visible frame %d of %d unexpected at byte %d: want %q, got %q", i+1, len(want), pos, ntgBHead(frame), ntgBHead(actual[pos:]))
		}
		pos += len(frame)
	}
	if pos != len(actual) {
		return fmt.Errorf("%d bytes beyond the %d expected frames: %q", len(actual)-pos, len(want), ntgBHead(actual[pos:]))
	}
	return nil
}

// ntgBHead clips a string to its opening bytes for failure messages.
func ntgBHead(s string) string {
	const max = 120
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}

// ntgBGenCheck drives one generated scenario through the gate and checks
// the ordered visible frames: an ungated org is byte identity, and a torn
// tail forwards raw at the stream's end.
func ntgBGenCheck(t *testing.T, data []byte) {
	t.Helper()
	var flags byte
	if len(data) > 0 {
		flags = data[0]
	}
	in, want := ntgBGenStream(data)
	engine := ntgBEngine(denyTool("bash"))
	if flags&0x40 != 0 {
		engine, want = ntgBInactiveEngine(), in
	}
	wire := strings.Join(in, "")
	if flags&0x80 != 0 {
		wire, want = wire+ntgBTornTail, append(want, ntgBTornTail)
	}
	out := ntgBDrain(t, wire, engine)
	if err := ntgBCheckVisible(want, out); err != nil {
		t.Fatalf("generated scenario: %v\nwant %q\ngot  %q", err, ntgBHead(strings.Join(want, "")), ntgBHead(out))
	}
}

// ntgBStepSrc hands out only the chunks offered so far and keeps an unread
// suffix of a chunk between Reads. A Read that needs a chunk the test has
// not offered yet fails at once: a withheld or early delivery is reported
// by the Read that expected it, not by the package timeout.
type ntgBStepSrc struct {
	chunks  [][]byte
	pending []byte
	i       int
	closed  bool
}

// errNTgBReadAhead is what the step source reports when the gate asks for
// more than the test offered. The gate latches it as its end error, so a
// reader that hit it cannot continue.
var errNTgBReadAhead = errors.New("ntgBStepSrc: read past the offered chunks")

func (s *ntgBStepSrc) offer(chunk string) {
	s.chunks = append(s.chunks, []byte(chunk))
}

func (s *ntgBStepSrc) Read(p []byte) (int, error) {
	for len(s.pending) == 0 {
		if s.i == len(s.chunks) {
			if s.closed {
				return 0, io.EOF
			}
			return 0, errNTgBReadAhead
		}
		s.pending = s.chunks[s.i]
		s.i++
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

// ntgBReadExactly collects g across Reads until it holds want's bytes: a
// delivery that stops short, runs past want or reorders within it fails,
// whatever the Read boundaries. What a later Read yields is not its claim.
func ntgBReadExactly(t *testing.T, g io.Reader, want string) {
	t.Helper()
	var got []byte
	buf := make([]byte, 8192)
	for len(got) < len(want) {
		n, err := g.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			t.Fatalf("delivery of %q stopped after %q: %v", want, got, err)
		}
	}
	if string(got) != want {
		t.Fatalf("delivery must be exactly %q, got %q", want, got)
	}
}

// ntgBS38HeldStep is one held stage of the NTG-B-38 scenario: the upstream
// chunk offered, then the bytes that alone may be readable afterwards.
type ntgBS38HeldStep struct {
	offer, readable string
}

// ntgBS38HeldSteps declares the calculator run's start, then one of its
// deltas, each followed by a keepalive: only the keepalive may come through.
var ntgBS38HeldSteps = []ntgBS38HeldStep{
	{ccMsgStartFrame + ccCalcStartFrame + ": keepalive\n", ccMsgStartFrame + ": keepalive\n"},
	{ccCalcDeltaFrame + ": keepalive\n", ": keepalive\n"},
}

// ntgBS38Held drives a fresh gate through the first stages of the held
// steps and returns it with the calculator run still held.
func ntgBS38Held(t *testing.T, stages int) (*nativeToolGateReader, *ntgBStepSrc) {
	t.Helper()
	src := &ntgBStepSrc{}
	g := newNativeToolGateReader(context.Background(), src, ntgBEngine(denyTool("bash")), "org-1", "*")
	for _, step := range ntgBS38HeldSteps[:stages] {
		src.offer(step.offer)
		ntgBReadExactly(t, g, step.readable)
	}
	return g, src
}

// ntgBAssertNothingReadable requires one Read to deliver nothing and to
// report the read-ahead sentinel: the gate asked its source for more
// instead of releasing held bytes.
func ntgBAssertNothingReadable(t *testing.T, g io.Reader) {
	t.Helper()
	buf := make([]byte, 8192)
	n, err := g.Read(buf)
	if n != 0 || !errors.Is(err, errNTgBReadAhead) {
		t.Fatalf("held bytes must stay unreadable before the stop: Read returned %d bytes %q, err %v", n, ntgBHead(string(buf[:n])), err)
	}
}

// NTG-B-38 incremental delivery: a completed comment line reaches the
// client while an allowed run holds, and the held frames stay unreadable
// until the run's stop exists upstream — after the start, and again after
// an absorbed delta, one more Read delivers nothing but the read-ahead
// sentinel. A fresh reader then releases the run whole at its stop.
func ntgBS38StepTiming(t *testing.T) {
	for stages := 1; stages <= len(ntgBS38HeldSteps); stages++ {
		g, _ := ntgBS38Held(t, stages)
		ntgBAssertNothingReadable(t, g)
	}
	g, src := ntgBS38Held(t, len(ntgBS38HeldSteps))
	src.offer(ccCalcStopFrame)
	ntgBReadExactly(t, g, ccCalcStartFrame+ccCalcDeltaFrame+ccCalcStopFrame)
	src.closed = true
	rest, err := io.ReadAll(g)
	if err != nil || len(rest) != 0 {
		t.Fatalf("clean end must add nothing: %d bytes %v", len(rest), err)
	}
}

// NTG-B-37 oracle negative controls: every wrong observation in the
// table must fail the visible-frame check and the matching one pass. The
// bare denied delta carries neither the tool name nor its id: rejecting
// it takes more than an identifier search.
func ntgBS37OracleControls(t *testing.T) {
	_, allowed := ntgBGenStream(ntgBGenSeed(0x01, ntgBGenMsgStart, ntgBGenAllowedRun))
	deniedIn, denied := ntgBGenStream(ntgBGenSeed(0x01, ntgBGenMsgStart, ntgBGenDeniedRun))
	_, doubled := ntgBGenStream(ntgBGenSeed(0x01, ntgBGenMsgStart, ntgBGenDeniedRun, ntgBGenFinish, ntgBGenFinish))
	_, fates := ntgBGenStream(ntgBGenSeed(0x01, ntgBGenDeniedRun, ntgBGenFinish, ntgBGenAllowedRun, ntgBGenFinish))
	if strings.Contains(deniedIn[2], "bash") || strings.Contains(deniedIn[2], "toolu_") {
		t.Fatalf("the bare-delta control must carry neither identifier: %q", deniedIn[2])
	}
	controls := []struct {
		name  string
		want  []string
		wrong []string
	}{
		{"vanished allowed run", allowed, []string{ccMsgStartFrame}},
		{"leaked denied run", denied, deniedIn},
		{"bare denied delta leaked", denied, []string{ccMsgStartFrame, deniedIn[2]}}, // [2] is the run's delta: no name, no id
		{"one finish of a rewritten pair", doubled, doubled[:3]},
		{"finish fates reversed", fates, []string{fates[5], fates[1], fates[2], fates[3], fates[4], fates[0], fates[6]}},
		{"duplicated frame", allowed, []string{ccMsgStartFrame, allowed[1], allowed[1], allowed[2], allowed[3]}},
		{"out-of-order frames", allowed, []string{ccMsgStartFrame, allowed[2], allowed[1], allowed[3]}},
	}
	for _, c := range controls {
		if err := ntgBCheckVisible(c.want, strings.Join(c.want, "")); err != nil {
			t.Fatalf("%s: matching observation must pass: %v", c.name, err)
		}
		if err := ntgBCheckVisible(c.want, strings.Join(c.wrong, "")); err == nil {
			t.Fatalf("%s: check accepted a wrong observation: %q", c.name, strings.Join(c.wrong, ""))
		}
	}
}

// ntgBCaseTable is the frozen regression corpus: seed byte b (1-based)
// dispatches to entry b-1.
var ntgBCaseTable = []func(*testing.T){
	ntgBJ01PassShapes,            // NTG-B-01
	ntgBJ02MixedKeep,             // NTG-B-02
	ntgBJ03AllDenied,             // NTG-B-03
	ntgBJ04NamelessStop,          // NTG-B-04
	ntgBJ05ArgsGuard,             // NTG-B-05
	ntgBJ06UnparseableKeep,       // NTG-B-06
	ntgBJ07NothingRemoved,        // NTG-B-07
	ntgBJ08UnitPins,              // NTG-B-08
	ntgBJ08SplicePins,            // NTG-B-09
	ntgBS01InactiveIdentity,      // NTG-B-10
	ntgBS02DeniedShiftExact,      // NTG-B-11
	ntgBS03AllDeniedFinish,       // NTG-B-12
	ntgBS04MalformedFinishRaw,    // NTG-B-13
	ntgBS05FinishWhileHold,       // NTG-B-14
	ntgBS06UnknownEvents,         // NTG-B-15
	ntgBS07NamelessRedeclare,     // NTG-B-16
	ntgBS08StartViolation,        // NTG-B-17
	ntgBS09QuarantineJunk,        // NTG-B-18
	ntgBS10HoldBroken,            // NTG-B-19
	ntgBS11MismatchTrio,          // NTG-B-20
	ntgBS12ReleaseVerbatim,       // NTG-B-21
	ntgBS13StartInputVariants,    // NTG-B-22
	ntgBS14ArgsDenyRuns,          // NTG-B-23
	ntgBS15HoldCaps,              // NTG-B-24
	ntgBS16LineLimit,             // NTG-B-25
	ntgBS17SalvageTails,          // NTG-B-26
	ntgBS18TornTail,              // NTG-B-27
	ntgBS19CancelFails,           // NTG-B-28
	ntgBS20NilEngine,             // NTG-B-29
	ntgBJ10UnshapedBodies,        // NTG-B-30
	ntgBS21HoldStartOverlap,      // NTG-B-31
	ntgBS33ActiveGateShapes,      // NTG-B-32
	ntgBS32HoldStopMismatch,      // NTG-B-33
	ntgBS34DeltaMismatchSplice,   // NTG-B-34
	ntgBJ11CaseInsensitiveFinish, // NTG-B-35
	ntgBS36SpliceMarshalGuard,    // NTG-B-36
	ntgBS37OracleControls,        // NTG-B-37
	ntgBS38StepTiming,            // NTG-B-38
	ntgBS39QuarantineInsideHold,  // NTG-B-39
}

// FuzzNativeToolGateBlocks replays the frozen cases and generated
// scenarios described at the top of this file.
func FuzzNativeToolGateBlocks(f *testing.F) {
	for id := 1; id <= len(ntgBCaseTable); id++ {
		f.Add([]byte{byte(id)}) // one seed per frozen case
	}
	f.Add([]byte{})                                                                                               // no flags, no steps: an empty stream yields nothing
	f.Add([]byte{0x00})                                                                                           // empty scenario, active engine
	f.Add([]byte{0x40})                                                                                           // empty scenario, ungated org
	f.Add(ntgBGenSeed(0x41, ntgBGenMsgStart, ntgBGenTextRun, ntgBGenDeniedRun, ntgBGenAllowedRun, ntgBGenFinish)) // ungated identity
	f.Add(ntgBGenSeed(0x81, ntgBGenMsgStart, ntgBGenTextRun))                                                     // torn tail after verbatim frames
	f.Add(ntgBGenSeed(0x01, ntgBGenMsgStart, ntgBGenAllowedRun, ntgBGenFinish))                                   // a keep keeps the finish raw
	f.Add(ntgBGenSeed(0x01, ntgBGenMsgStart, ntgBGenDeniedRun, ntgBGenFinish))                                    // a removal rewrites the finish
	f.Add(ntgBGenSeed(0x01, ntgBGenMsgStart, ntgBGenDeniedRun, ntgBGenAllowedRun, ntgBGenFinish))                 // a keep after a removal
	f.Add(ntgBGenSeed(0x01, ntgBGenMsgStart, ntgBGenAllowedRun, ntgBGenDeniedRun, ntgBGenFinish))                 // a removal after a keep
	f.Add(ntgBGenSeed(0x01, ntgBGenDeniedRun, ntgBGenFinish, ntgBGenAllowedRun, ntgBGenFinish))                   // rewrite, then a keep's raw finish
	f.Add(ntgBGenSeed(0x01, ntgBGenMsgStart, ntgBGenDeniedRun, ntgBGenFinish, ntgBGenFinish))                     // rewrite persists past message_stop
	f.Add(ntgBGenSeed(0x01, ntgBGenFinish, ntgBGenDeniedRun, ntgBGenFinish))                                      // pre-removal finish rides raw, later one rewrites
	f.Add(ntgBGenSeed(0x01, ntgBGenMsgStart, ntgBGenTextRun, ntgBGenDeniedRun, ntgBGenAllowedRun))                // text verbatim, calculator re-encoded
	f.Add(ntgBGenSeed(0x01, ntgBGenMsgStart, ntgBGenDeniedRun, ntgBGenDeniedRun, ntgBGenFinish))                  // two removals
	f.Add(ntgBGenSeed(0x01, ntgBGenMsgStart, ntgBGenAllowedRun, ntgBGenAllowedRun, ntgBGenFinish))                // two keeps
	f.Add(ntgBGenSeed(0xC1, ntgBGenMsgStart, ntgBGenDeniedRun, ntgBGenFinish))                                    // ungated org with a torn tail
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 1 && data[0] >= 1 && int(data[0]) <= len(ntgBCaseTable) {
			ntgBCaseTable[data[0]-1](t)
			return
		}
		ntgBGenCheck(t, data)
	})
}
