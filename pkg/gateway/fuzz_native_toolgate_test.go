package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// fuzzSeedNativeToolGateBuffered varies text independently of the tool declaration
// and checks that the HTTP response either preserves that text or withholds the
// entire reply. Malformed fixtures must not be returned as successful replies.
func fuzzSeedNativeToolGateBuffered(f *fuzzSeedRegistrar) {
	cases := []struct {
		content    string
		member     string
		byteStable bool
	}{
		{content: `"content":[%s,{"type":"tool_use","id":"denied-id","name":"fixture-denied","input":{}}]`},
		{content: `"content":[%s,{"type":"tool_use","id":"nameless-id"}]`},
		{content: `"content":[%s,{"type":"tool_use","id":"args-id","name":"fixture-guarded","input":{"value":"private-marker"}}]`},
		{content: `"Content":[%s]`, member: "content"},
		{content: `"content":[%s],"Content":[]`, member: "message envelope"},
		{content: `"content":%s`, member: "content"},
		{content: `"content":[%s,{"type":"tool_use","name":42}]`, member: "content block"},
		{content: `"content":[%s,{"type":"tool_use","name":"fixture-denied","NAME":"other"}]`, member: "content block"},
		{content: `"content":[%s,`, member: "message envelope"},
		{content: `"content":[%s]`, byteStable: true},
		{content: `"content":[%s,{"type":"tool_use","id":"allowed-id","name":"fixture-allowed"}]`, byteStable: true},
	}
	for i := range cases {
		f.Add(uint8(i), "some text")
	}
	f.Fuzz(func(t *testing.T, scenario uint8, text string) {
		t.Helper()
		text = strings.ToValidUTF8(text[:min(len(text), 256)], "\uFFFD")
		block, err := json.Marshal(map[string]string{"type": "text", "text": text})
		require.NoError(t, err)
		fixture := cases[int(scenario)%len(cases)]
		reply := `{"id":"msg_fixture","type":"message","stop_reason":"tool_use",` + strings.Replace(fixture.content, "%s", string(block), 1) + `}`
		rec, _ := ccPostNativeJSON(t, reply, denyTool("fixture-denied"), sseArgsDenyRow("fixture-guarded", "private-marker"))
		if fixture.member != "" {
			require.Equal(t, http.StatusBadGateway, rec.Code)
			require.Equal(t, "false", rec.Header().Get("X-Should-Retry"))
			require.JSONEq(t, `{"type":"error","error":{"type":"api_error","message":"upstream response undecodable (`+fixture.member+`)"}}`, rec.Body.String())
			return
		}
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		if fixture.byteStable {
			require.Equal(t, reply, rec.Body.String(), "a reply with no removals must preserve its finish and bytes")
			return
		}
		require.JSONEq(t, `{"id":"msg_fixture","type":"message","stop_reason":"end_turn","content":[`+string(block)+`]}`, rec.Body.String())
	})
}

func fuzzSeedNativeToolGateMessageEnvelope(f *fuzzSeedRegistrar) {
	f.Add(true, "fixture")
	f.Add(false, "fixture")
	f.Fuzz(func(t *testing.T, object bool, text string) {
		t.Helper()
		// A null root is not a message. A message with null content is an
		// object with no executable declarations and may pass unchanged.
		reply := "null"
		if object {
			id, err := json.Marshal(text[:min(len(text), 256)])
			require.NoError(t, err)
			reply = `{"id":` + string(id) + `,"type":"message","content":null,"stop_reason":"end_turn"}`
		}
		rec, _ := ccPostNativeJSON(t, reply, denyTool("fixture-denied"))
		if object {
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, reply, rec.Body.String())
			return
		}
		require.Equal(t, http.StatusBadGateway, rec.Code)
		require.Equal(t, "false", rec.Header().Get("X-Should-Retry"))
		require.JSONEq(t, `{"type":"error","error":{"type":"api_error","message":"upstream response undecodable (message envelope)"}}`, rec.Body.String())
	})
}

// fuzzSeedNativeToolGateStream exercises policy decisions and exact index/finish
// repair on the SSE wire. The generated text is in a separate visible block
// that must survive all policy outcomes unchanged.
func fuzzSeedNativeToolGateStream(f *fuzzSeedRegistrar) {
	const modes = 4
	for i := range uint8(modes) {
		f.Add(i, "visible")
	}
	f.Fuzz(func(t *testing.T, mode uint8, text string) {
		t.Helper()
		textJSON, err := json.Marshal(text[:min(len(text), 256)])
		require.NoError(t, err)
		mode %= modes
		input, want := fuzzNativeToolStream(mode, string(textJSON))
		gate, _ := ccGateWithLog(input, denyTool("fixture-denied"), sseArgsDenyRow("fixture-guarded", "private-marker"))
		got, err := io.ReadAll(gate)
		require.NoError(t, err)
		if mode == 2 {
			require.Equal(t, want, string(got), "allowed stream must be byte-identical")
			return
		}
		assertNativeToolStreamFrames(t, want, string(got))
	})
}

// A run with no argument deltas must be checked against the start's input
// (or an empty object if absent), and the stop still counts toward the hold limit.
func fuzzSeedNativeToolGateStartOnly(f *fuzzSeedRegistrar) {
	const schema = `{"args":{"schema":{"type":"object","properties":{"value":{"type":"string"}},"required":["value"]}}}`
	fixtures := [...]struct {
		input  string
		limit  int
		passes bool
	}{
		{``, 2, false},
		{`,"input":{ }`, 2, false},
		{`,"input":{"value":%s}`, 2, true},
		{`,"input":{"value":%s}`, 1, false},
		{`,"input":{"other":%s}`, 2, false},
	}
	for i := range fixtures {
		f.Add(uint8(i), "fixture")
	}
	f.Fuzz(func(t *testing.T, shape uint8, value string) {
		t.Helper()
		fixture := fixtures[int(shape)%len(fixtures)]
		encoded, err := json.Marshal(value[:min(len(value), 256)])
		require.NoError(t, err)
		input := strings.Replace(fixture.input, "%s", string(encoded), 1)
		start := ccFrame("content_block_start", `{"type":"content_block_start","index":0,`+
			`"content_block":{"type":"tool_use","name":"fixture-guarded","id":"toolu_fixture"`+input+`}}`)
		run := start + ccToolStop(0)
		wire := ccMsgStartFrame + run + ccDeltaFrame + ccStopFrame
		gate, _ := ccGateWithLog(wire, rulesRow("start-input", "*", "fixture-guarded", schema))
		gate.holdMaxFrames = fixture.limit
		got, err := io.ReadAll(gate)
		require.NoError(t, err)
		if fixture.passes {
			require.Equal(t, wire, string(got))
			return
		}
		finish := ccFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`)
		assertNativeToolStreamFrames(t, ccMsgStartFrame+finish+ccStopFrame, string(got))
	})
}

func assertNativeToolStreamFrames(t *testing.T, want, got string) {
	t.Helper()
	wantFrames := strings.Split(want, "\n\n")
	gotFrames := strings.Split(got, "\n\n")
	require.Len(t, gotFrames, len(wantFrames))
	for i, wantFrame := range wantFrames {
		if wantFrame == "" {
			require.Empty(t, gotFrames[i])
			continue
		}
		wantEvent, wantData, _ := strings.Cut(wantFrame, "\ndata: ")
		gotEvent, gotData, found := strings.Cut(gotFrames[i], "\ndata: ")
		require.True(t, found, "frame %d must have data", i)
		require.Equal(t, wantEvent, gotEvent, "frame %d event", i)
		require.JSONEq(t, wantData, gotData, "frame %d payload", i)
	}
}

func fuzzNativeToolStream(mode uint8, textJSON string) (input, want string) {
	const textStart = `,"content_block":{"type":"text","text":`
	const textFinish = `}}`
	visible := func(index string) string {
		return ccFrame("content_block_start", `{"type":"content_block_start","index":`+index+textStart+textJSON+textFinish) +
			ccFrame("content_block_stop", `{"type":"content_block_stop","index":`+index+`}`)
	}
	tool := "fixture-denied"
	if mode == 1 || mode == 2 {
		tool = "fixture-guarded"
	}
	start := ccToolStart(0, tool, "toolu_fixture", "{}")
	if mode == 3 {
		start = ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_fixture"}}`)
	}
	value := "private-marker"
	if mode == 2 {
		value = "allowed-value"
	}
	delta := ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"value\":\"`+value+`\"}"}}`)
	input = ccMsgStartFrame + start + delta + ccToolStop(0) + visible("1") + ccDeltaFrame + ccStopFrame
	if mode == 2 {
		return input, input
	}
	finish := ccFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`)
	return input, ccMsgStartFrame + visible("0") + finish + ccStopFrame
}

func fuzzSeedNativeToolGateRemarshalFailure(f *fuzzSeedRegistrar) {
	f.Add("visible")
	f.Fuzz(func(t *testing.T, text string) {
		t.Helper()
		ccFailNativeRemarshal(t)
		terminal, _ := ccCaptureNativeLedger(t)
		block, err := json.Marshal(map[string]string{"type": "text", "text": text[:min(len(text), 256)]})
		require.NoError(t, err)
		reply := ccToolUseReply(string(block) + `,{"type":"tool_use","id":"denied-id","name":"fixture-denied","input":{}}`)
		rec, logs := ccPostNativeJSON(t, reply, denyTool("fixture-denied"))
		ccAssertNativeWithheld(t, rec, terminal(), "fixture-denied", "denied-id")
		ccAssertRemarshalFailureLogged(t, logs, "fixture-denied")
	})
}

// fuzzSeedNativeToolGateCutStream permits a complete allowed run, even if EOF
// arrived before the separator on its stop frame. A cut without that stop
// must not release either the declaration or its arguments.
func fuzzSeedNativeToolGateCutStream(f *fuzzSeedRegistrar) {
	f.Add(uint8(0), "fixture")
	f.Add(uint8(1), "fixture")
	f.Add(uint8(2), "fixture")
	f.Fuzz(func(t *testing.T, cut uint8, value string) {
		t.Helper()
		value = value[:min(len(value), 256)]
		args, err := json.Marshal(map[string]string{"value": value})
		require.NoError(t, err)
		delta, err := json.Marshal(map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]string{"type": "input_json_delta", "partial_json": string(args)},
		})
		require.NoError(t, err)
		const head = ": heartbeat\n" // SSE keepalive must pass through independently of the hold.
		run := ccToolStart(0, "fixture-allowed", "toolu_cut", "{}") + ccFrame("content_block_delta", string(delta))
		stop := ccToolStop(0)
		input, want := nativeCutStreamFixture(cut, head, run, stop)
		gate, _ := ccGateWithLog(input, denyTool("fixture-denied"))
		got, err := io.ReadAll(gate)
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	})
}

func nativeCutStreamFixture(cut uint8, head, run, stop string) (input, want string) {
	switch cut % 3 {
	case 0:
		return head + run, head
	case 1:
		return head + run + strings.TrimSuffix(stop, "\n"), head + run + strings.TrimSuffix(stop, "\n") + "\r\n"
	default:
		return head + run + strings.SplitN(stop, "\n", 2)[0], head
	}
}

func fuzzSeedNativeToolGateFoldedData(f *fuzzSeedRegistrar) {
	f.Add(false, "visible")
	f.Add(true, "visible")
	f.Fuzz(func(t *testing.T, folded bool, text string) {
		t.Helper()
		quoted, err := json.Marshal(text[:min(len(text), 256)])
		require.NoError(t, err)
		const event = "event: content_block_start\r\n"
		const textBlock = `"content_block":{"type":"text","text":`
		const metadata = "id: visible-frame\r\nretry: 3000\r\n"
		body := `{"type":"content_block_start","index":1,` + textBlock + string(quoted) + `}}`
		visible := event + metadata + "data: " + body + "\r\n\r\n"
		if folded {
			split := strings.Index(body, textBlock)
			visible = event + "data: " + body[:split] + "\r\n" + metadata + "data: " + body[split:] + "\r\n\r\n"
		}
		gate, _ := ccGateWithLog(ccToolStart(0, "fixture-denied", "denied-id", "{}")+ccToolStop(0)+visible+ccDeltaFrame+ccStopFrame,
			denyTool("fixture-denied"))
		got, err := io.ReadAll(gate)
		require.NoError(t, err)
		assertNativeFoldedData(t, string(got), event, metadata, string(quoted), folded)
	})
}

func assertNativeFoldedData(t *testing.T, output, event, metadata, textJSON string, folded bool) {
	t.Helper()
	record, tail, ok := strings.Cut(output, "\r\n\r\n")
	require.True(t, ok, "the rewritten record must retain CRLF framing")
	want := `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":` + textJSON + `}}`
	data, ok := strings.CutPrefix(record, event)
	require.True(t, ok)
	if folded {
		// The gate folds both data fields at the position of the first one.
		data, ok = strings.CutSuffix(data, "\r\n"+strings.TrimSuffix(metadata, "\r\n"))
	} else {
		data, ok = strings.CutPrefix(data, metadata)
	}
	require.True(t, ok, "the rewritten record must preserve its id and retry fields")
	data, ok = strings.CutPrefix(data, "data: ")
	require.True(t, ok)
	require.JSONEq(t, want, data)
	finish := ccFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`)
	assertNativeToolStreamFrames(t, finish+ccStopFrame, tail)
}

func fuzzSeedNativeToolGateActivationScan(f *fuzzSeedRegistrar) {
	const fixtures = 6
	for scenario := range uint8(fixtures) {
		f.Add(scenario, "visible")
	}
	f.Fuzz(func(t *testing.T, scenario uint8, text string) {
		t.Helper()
		quoted, err := json.Marshal(text[:min(len(text), 256)])
		require.NoError(t, err)
		payload, wantTool, wantUnread := nativeActivationFixture(scenario%fixtures, string(quoted))
		tool, unread := scanNativeToolUse([]byte(payload))
		require.Equal(t, wantTool, tool)
		require.Equal(t, wantUnread, unread)
		require.Equal(t, wantTool || wantUnread, declaresNativeToolUse([]byte(payload)))
		require.Equal(t, wantTool, decodedNativeToolUse([]byte(payload)))
	})
}

// A recoverable index lets the gate withhold the offending run while still
// delivering a terminal. An untrackable index must stop the stream instead.
func fuzzSeedNativeToolGateMalformedIndex(f *fuzzSeedRegistrar) {
	indices := [...]struct {
		wire      string
		canFinish bool
	}{
		{`"1"`, true},
		{`1.0`, true},
		{`1.5`, false},
		{`1e19`, false},
		{`"one"`, false},
	}
	for i := range indices {
		f.Add(uint8(i), "fixture call", false)
		f.Add(uint8(i), "fixture call", true)
	}
	f.Fuzz(func(t *testing.T, shape uint8, id string, held bool) {
		t.Helper()
		index := indices[int(shape)%len(indices)]
		idJSON, err := json.Marshal(id[:min(len(id), 256)])
		require.NoError(t, err)
		start := ccFrame("content_block_start", `{"type":"content_block_start","index":`+index.wire+
			`,"content_block":{"type":"tool_use","name":"fixture-denied","id":`+string(idJSON)+`}}`)
		delta := ccFrame("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
		input := ccMsgStartFrame
		if held {
			input += ccToolStart(0, "fixture-allowed", "held-id", "{}")
		}
		gate, _ := ccGateWithLog(input+start+delta+ccToolStop(1)+ccDeltaFrame+ccStopFrame,
			denyTool("fixture-denied"))
		got, err := io.ReadAll(gate)
		if !index.canFinish {
			require.ErrorIs(t, err, errNativeUntrackable)
			require.Equal(t, ccMsgStartFrame, string(got))
			return
		}
		require.NoError(t, err)
		finish := ccFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`)
		assertNativeToolStreamFrames(t, ccMsgStartFrame+finish+ccStopFrame, string(got))
	})
}

func fuzzSeedNativeToolGateTerminalType(f *fuzzSeedRegistrar) {
	for scenario := range uint8(4) {
		f.Add(scenario, "fixture")
	}
	f.Fuzz(func(t *testing.T, scenario uint8, marker string) {
		t.Helper()
		quoted, err := json.Marshal(marker[:min(len(marker), 256)])
		require.NoError(t, err)
		frame, keep, unread := nativeTerminalTypeFrame(scenario, string(quoted))
		// A pending allowed call must not escape when its terminal arrives
		// with no stop for the call itself.
		input := ccMsgStartFrame + ccToolStart(0, "fixture-allowed", "held-id", "{}")
		gate, _ := ccGateWithLog(input+frame+ccStopFrame, denyTool("fixture-denied"))
		got, err := io.ReadAll(gate)
		if unread {
			require.ErrorIs(t, err, errNativeUntrackable)
			require.Equal(t, ccMsgStartFrame, string(got))
			return
		}
		require.NoError(t, err)
		want := ccMsgStartFrame
		if keep {
			want += frame
		}
		require.Equal(t, want+ccStopFrame, string(got))
	})
}

func nativeTerminalTypeFrame(scenario uint8, marker string) (frame string, keep, unread bool) {
	switch scenario % 4 {
	case 0:
		return ccFrame("message_stop", `{"type":"content_block_delta","Type":"message_stop","marker":`+marker+`}`), true, false
	case 1:
		return ccFrame("message_stop", `{"type":"message_stop","Type":"content_block_start","index":1,`+
			`"content_block":{"type":"tool_use","name":"fixture-denied","id":`+marker+`}}`), false, false
	case 2:
		return ccFrame("message_stop", `{"type":"message_stop","marker":`+marker+`} !`), false, true
	default:
		return ccFrame("message_stop", `{"type":42,"marker":`+marker+`}`), true, false
	}
}

func fuzzSeedNativeToolGateLogName(f *fuzzSeedRegistrar) {
	f.Add("short")
	f.Add(strings.Repeat("a", 64))
	f.Add(strings.Repeat("a", 65))
	f.Add(strings.Repeat("€", 22)) // The byte limit splits the final rune.
	f.Fuzz(func(t *testing.T, name string) {
		t.Helper()
		// Tool names have already been decoded from JSON when they reach the logger.
		name = strings.ToValidUTF8(name[:min(len(name), 1024)], "�")
		want := name
		if len(name) > 64 {
			for boundary := range name {
				if boundary > 64 {
					break
				}
				want = name[:boundary] + "..."
			}
		}
		require.Equal(t, want, nativeNameLabel(name))
	})
}

func nativeActivationFixture(scenario uint8, textJSON string) (payload string, tool, unread bool) {
	// Prefix the generated string so it never doubles as a declaration.
	const prefix = `{"padding":"text:`
	base := prefix + textJSON[1:] + `,"count":1e400`
	switch scenario {
	case 0:
		return base + `}`, false, false
	case 1:
		return base + `,"content_block":{"type":"tool_\u0075se"}}`, true, false
	case 2:
		return base + `,"blocks":[{"type":"tool_use"},!`, true, true
	case 3:
		return base + `,"blocks":[!`, false, true
	case 4:
		return `!` + base, false, true
	default:
		return base + `} {}`, false, true
	}
}

// Cancellation releases a held allowed start through the shifted path, but
// never releases a previously denied start (including when nothing is held).
func fuzzSeedNativeToolGateCancelAfterPing(f *fuzzSeedRegistrar) {
	f.Add(false, "fixture")
	f.Add(true, "fixture")
	f.Fuzz(func(t *testing.T, holdAllowed bool, value string) {
		t.Helper()
		args, err := json.Marshal(map[string]string{"value": value[:min(len(value), 256)]})
		require.NoError(t, err)
		ping := ccFrame("ping", `{"type":"ping"}`)
		input := ccMsgStartFrame + ccToolStart(0, "fixture-denied", "denied-id", "{}")
		if holdAllowed {
			input += ccToolStart(1, "fixture-allowed", "allowed-id", string(args))
		}
		gate, _ := ccGateWithLog(input+ping, denyTool("fixture-denied"))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		gate.ctx = ctx
		require.Equal(t, ccMsgStartFrame+ping, ccReadGateUntil(t, gate, ping))
		cancel()
		got, err := io.ReadAll(gate)
		require.NoError(t, err)
		if !holdAllowed {
			require.Empty(t, got)
			return
		}
		want := ccToolStart(0, "fixture-allowed", "allowed-id", string(args))
		assertNativeToolStreamFrames(t, want, string(got))
	})
}

// The event line addresses a block while the payload declares a finish.
// A late frame cannot resurrect a removed run. A live frame still needs
// index and stop-reason repair, and a held run settles exactly once.
func fuzzSeedNativeToolGateDualReading(f *fuzzSeedRegistrar) {
	const modes = 7
	for mode := range uint8(modes) {
		f.Add(mode, "marker")
	}
	f.Fuzz(func(t *testing.T, mode uint8, text string) {
		t.Helper()
		mode %= modes
		raw, err := json.Marshal(text[:min(len(text), 128)])
		require.NoError(t, err)
		input, want := nativeDualReadingFrames(mode, string(raw))
		policy := denyTool("bash")
		if mode == 6 {
			policy = sseArgsDenyRow("calculator", "expr")
		}
		gate, logs := ccGateWithLog(ccMsgStartFrame+input+ccStopFrame, policy)
		got, err := io.ReadAll(gate)
		require.NoError(t, err)
		require.Equal(t, ccMsgStartFrame+want+ccStopFrame, string(got))
		ccAssertNoStreamEnd(t, logs, 0)
	})
}

func nativeDualReadingFrames(mode uint8, marker string) (input, want string) {
	end := ccFrame("message_delta", `{"delta":{"stop_reason":"end_turn"},"type":"message_delta","usage":{"output_tokens":2}}`)
	if mode >= 5 {
		held := ccCalcStartFrame + ccCalcDeltaFrame + ccFinishTypedCalcStop + ccDeltaFrame
		if mode == 5 {
			return held, held
		}
		return held, end
	}

	denied := ccToolStart(0, "bash", "denied", "{}") + ccToolStop(0)
	if mode < 3 {
		index := [...]string{`"index":0`, `"INDEX":0`, `"index":1,"INDEX":0`}[mode]
		event := "content_block_delta"
		if mode == 1 {
			event = "content_block_stop"
		}
		late := ccFrame(event, `{"type":"message_delta",`+index+`,"delta":{"stop_reason":"tool_use","note":`+marker+`}}`)
		return denied + late + ccDeltaFrame, end
	}

	wire, visible := "2", "1"
	if mode == 4 {
		wire, visible = "2.5", "2.5"
	}
	frame := ccFrame("content_block_delta", `{"type":"message_delta","index":`+wire+`,"delta":{"note":`+marker+`,"stop_reason":"tool_use"}}`)
	repaired := ccFrame("content_block_delta", `{"delta":{"note":`+marker+`,"stop_reason":"end_turn"},"index":`+visible+`,"type":"message_delta"}`)
	return denied + frame, repaired
}
