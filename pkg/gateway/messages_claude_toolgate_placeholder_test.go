package cli

// The wire's empty argument placeholder is one placeholder however its
// interior whitespace is spelled: `{}` and `{ }` both defer the
// declared-args check to the stop, where the complete accumulated input
// is guarded. A complete document that fails the schema is still
// withheld, whether it rode the start or the deltas.

import (
	"io"
	"strings"
	"testing"
)

// ccPlaceholderStart is an allowed-tool declaration at index zero whose
// input member is input.
func ccPlaceholderStart(input string) string {
	return ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_2","name":"calculator","input":`+input+`}}`)
}

func TestMessagesNative_ToolGateReaderWhitespacePlaceholderDefersArgsCheck(t *testing.T) {
	const rules = `{"args":{"schema":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}}}`
	delta, stop := ccFrame("content_block_delta", ccAliasDelta(0, "ls")), ccToolStop(0)

	for _, input := range []string{`{}`, `{ }`, `{ 	}`} {
		t.Run(input, func(t *testing.T) {
			start := ccPlaceholderStart(input)
			g, logs := ccGateWithLog(ccMsgStartFrame+start+delta+stop+ccDeltaFrame+ccStopFrame, rulesRow("placeholder", "*", "calculator", rules))

			out, err := io.ReadAll(g)

			if err != nil || !strings.Contains(string(out), start+delta+stop) || g.removedCnt != 0 {
				t.Fatalf("an empty placeholder must defer the args check to the complete input, err=%v removed=%d:\n%s", err, g.removedCnt, out)
			}
			ccAssertNoDiscard(t, logs, 0)
		})
	}

	t.Run("denied start document stays withheld", func(t *testing.T) {
		start := ccPlaceholderStart(`{"other":1}`)
		g, _ := ccGateWithLog(ccMsgStartFrame+start+delta+stop+ccDeltaFrame+ccStopFrame, rulesRow("placeholder", "*", "calculator", rules))

		out, err := io.ReadAll(g)

		ccAssertRunSwallowed(t, out, err, "toolu_2", "ls")
	})

	t.Run("denied complete accumulation stays withheld", func(t *testing.T) {
		start := ccPlaceholderStart(`{ }`)
		other := ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"other\":1}"}}`)
		g, _ := ccGateWithLog(ccMsgStartFrame+start+other+stop+ccDeltaFrame+ccStopFrame, rulesRow("placeholder", "*", "calculator", rules))

		out, err := io.ReadAll(g)

		ccAssertRunSwallowed(t, out, err, "toolu_2", "other")
	})
}
