package cli

// Regressions for a decision-bearing member spelled once under a case
// fold: the tagged decode (and a key-folding client) reads it, an
// exact-key read does not — so the gate must refuse the record instead of
// deciding it under one reading.

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// ccFoldedReplies are buffered replies withheld as undecodable; member is
// the exact spelling the client is told, the first folded one in wire
// order, or the fixed envelope label for an ambiguous reply.
var ccFoldedReplies = []struct{ name, reply, member string }{
	{"block array under Content", `{"id":"msg_1","type":"message","role":"assistant","Content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-CMD"}}],"stop_reason":"tool_use"}`, "content"},
	{"block array under CONTENT", `{"id":"msg_1","type":"message","role":"assistant","CONTENT":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-CMD"}}],"stop_reason":"tool_use"}`, "content"},
	{"stop reason under Stop_Reason", `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-CMD"}}],"Stop_Reason":"tool_use"}`, "stop_reason"},
	{"both members folded", `{"id":"msg_1","type":"message","role":"assistant","Content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-CMD"}}],"Stop_Reason":"tool_use"}`, "content"},
	{"non-array under Content", `{"id":"msg_1","type":"message","role":"assistant","Content":{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-CMD"}},"stop_reason":"tool_use"}`, "content"},
	{"null under Content", `{"id":"msg_1","type":"message","role":"assistant","Content":null,"stop_reason":"tool_use"}`, "content"},
	// A control, not a pin of the fold check: nativeAmbiguous refuses the
	// two spellings before the fold check runs, so the reply is withheld
	// here without that check as well.
	{"content under two spellings, ambiguous before the fold check", `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-CMD"}}],"Content":[],"stop_reason":"tool_use"}`, "message envelope"},
}

// ccFoldedServed are buffered replies a fold leaves decidable: the denial
// is stripped and the reply served.
var ccFoldedServed = []struct{ name, reply string }{
	{"folded member that decides nothing", `{"id":"msg_1","type":"message","Role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-CMD"}}],"stop_reason":"tool_use"}`},
	{"fold confined to the block keys", `{"id":"msg_1","type":"message","role":"assistant","content":[{"TYPE":"tool_use","id":"toolu_1","NAME":"bash","input":{"cmd":"FOLD-CMD"}}],"stop_reason":"tool_use"}`},
}

// TestMessagesNative_ToolPolicyJSONFoldedMemberWithheld pins the buffered
// surface: a reply whose content or stop_reason rides one case-folded
// spelling is withheld as undecodable (502, no retry), never served as a
// reply that carried no block.
func TestMessagesNative_ToolPolicyJSONFoldedMemberWithheld(t *testing.T) {
	for _, tc := range ccFoldedReplies {
		t.Run(tc.name, func(t *testing.T) {
			rec, _ := ccPostNativeJSON(t, tc.reply, denyTool("bash"))

			want := `{"type":"error","error":{"type":"api_error","message":"upstream response undecodable (` + tc.member + `)"}}`
			if rec.Code != http.StatusBadGateway || rec.Body.String() != want || rec.Header().Get("X-Should-Retry") != "false" {
				t.Fatalf("a case-folded member must withhold the reply as undecodable (502), got %d %q", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestMessagesNative_ToolPolicyJSONFoldedServed are the controls of the
// withheld test: a folded member that decides nothing, or a fold confined
// to block keys the tagged decode decides anyway, leaves the reply served
// with the denial stripped.
func TestMessagesNative_ToolPolicyJSONFoldedServed(t *testing.T) {
	for _, tc := range ccFoldedServed {
		t.Run(tc.name, func(t *testing.T) {
			rec, _ := ccPostNativeJSON(t, tc.reply, denyTool("bash"))

			if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "FOLD-CMD") || !strings.Contains(rec.Body.String(), `"stop_reason":"end_turn"`) {
				t.Fatalf("the denial must be stripped from a served reply, got %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// ccFoldedFinishes are finish frames after a denied run with one of the two
// members the finish rewrite reads spelled only under a case fold.
var ccFoldedFinishes = []struct{ name, payload string }{
	{"delta under a fold, exact stop_reason", `{"type":"message_delta","Delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":2}}`},
	{"exact delta, stop_reason under a fold", `{"type":"message_delta","delta":{"Stop_Reason":"tool_use"},"usage":{"output_tokens":2}}`},
}

// TestMessagesNative_ToolGateReaderFoldedFinishForwardedAsItCame pins the
// finish after a denied run when delta or stop_reason is spelled only
// under a case fold: the rewrite reads both by the exact key, misses one,
// and forwards the frame as it came — not repaired to end_turn, and the
// stream is not ended.
func TestMessagesNative_ToolGateReaderFoldedFinishForwardedAsItCame(t *testing.T) {
	for _, tc := range ccFoldedFinishes {
		t.Run(tc.name, func(t *testing.T) {
			finish := ccFrame("message_delta", tc.payload)
			g, _ := ccGateWithLog(ccMsgStartFrame+ccBashStartFrame+ccBashStopFrame+finish+ccStopFrame, denyTool("bash"))

			out, err := io.ReadAll(g)

			if err != nil || g.removedCnt != 1 || g.keptCnt != 0 {
				t.Fatalf("the finish must arrive after a denied run with no call kept, err=%v removed=%d kept=%d", err, g.removedCnt, g.keptCnt)
			}
			if want := ccMsgStartFrame + finish + ccStopFrame; string(out) != want {
				t.Fatalf("a finish spelled only under a case fold must be forwarded as it came, want:\n%s\ngot:\n%s", want, out)
			}
		})
	}
}

// TestMessagesNative_ToolGateReaderFoldedIndexAndNameReads pins the two
// lenient reads on a frame the gate refused: a folded-only index is not
// read, so the declaration ends the stream instead of entering the
// quarantine, and a folded name reaches only the clipped Warn attribute.
func TestMessagesNative_ToolGateReaderFoldedIndexAndNameReads(t *testing.T) {
	const reason = "unreadable_tool_use_index"
	start := ccFrame("content_block_start", `{"type":"content_block_start","TYPE":"ping","INDEX":0,"content_block":{"type":"tool_use","id":"toolu_1","NAME":"FOLDED-NAME","input":{}}}`)
	g, logs := ccGateWithLog(ccMsgStartFrame+start+ccToolStop(0)+ccDeltaFrame+ccStopFrame, denyTool("bash"))
	before := ccStreamEndValue(reason)

	out, err := io.ReadAll(g)

	ccAssertStreamEnded(t, out, err, "FOLDED-NAME", "toolu_1")
	ccAssertStreamEndReported(t, logs, reason, ccStreamEndValue(reason)-before)
	dropped := logs.lines("native tool gate dropped an unreadable tool_use declaration")
	if len(dropped) != 1 || dropped[0].level != slog.LevelWarn || dropped[0].attrs["tool"] != "FOLDED-NAME" || dropped[0].attrs["index_readable"] != "false" {
		t.Fatalf("the Warn must name the folded declaration and its unreadable index, got %+v", dropped)
	}
}

// TestMessagesNative_ToolPolicySSEAliasedIndexSwallowsUnderQuarantine
// pins that an aliased frame whose exact index is not the quarantined one
// still swallows while a decided denial is quarantined: a key-folding
// client may read the other spelling, which names the denied run.
func TestMessagesNative_ToolPolicySSEAliasedIndexSwallowsUnderQuarantine(t *testing.T) {
	frames := []struct{ name, frame, marker string }{
		{"delta fragment of the denied run", ccFrame("content_block_delta", `{"type":"content_block_delta","index":0,"INDEX":1,"delta":{"type":"input_json_delta","partial_json":"{\"cmd\":\"ALIAS-LEAK\"}"}}`), "ALIAS-LEAK"},
		{"stop of the denied run", ccFrame("content_block_stop", `{"type":"content_block_stop","index":0,"INDEX":1}`), "content_block_stop"},
	}
	for _, tc := range frames {
		t.Run(tc.name, func(t *testing.T) {
			server := ccNativeSSEUpstream(t, []string{ccMsgStartFrame + ccBashStartFrame + tc.frame + ccBashStopFrame + ccDeltaFrame + ccStopFrame})
			defer server.Close()
			gw := nativeMessagesGateway(t, server.URL)
			gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("bash")}}, time.Minute)

			body := ccSSEBody(t, gw, ccStreamRequest)

			if strings.Contains(body, tc.marker) {
				t.Fatalf("an index spelled twice may not surface while a decided denial is quarantined (%q found):\n%s", tc.marker, body)
			}
			parsed := ccNativeFrames(t, body)
			ccAssertSSESingleFinish(t, parsed)
			ccAssertSSEStopReason(t, parsed, "end_turn")
		})
	}
}

// TestMessagesNative_ToolGateNamelessRefusalCounted pins that a nameless
// tool_use declaration, dropped fail-closed on both surfaces, counts like
// a declaration the gate could not read: the refusal is visible on the
// counter under a fixed label.
func TestMessagesNative_ToolGateNamelessRefusalCounted(t *testing.T) {
	const label = "unreadable_tool_use"
	count := func(org string) float64 {
		return testutil.ToFloat64(metrics.ToolPolicyDeniedTotal.WithLabelValues(org, label))
	}

	t.Run("buffered", func(t *testing.T) {
		before := count("org-test")
		rec, _ := ccPostNativeJSON(t, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","input":{"cmd":"NAMELESS-CMD"}}],"stop_reason":"tool_use"}`, denyTool("bash"))

		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "NAMELESS-CMD") || !strings.Contains(rec.Body.String(), `"stop_reason":"end_turn"`) {
			t.Fatalf("a nameless tool_use must be dropped from a served reply, got %d %s", rec.Code, rec.Body.String())
		}
		if got := count("org-test") - before; got != 1 {
			t.Fatalf("a nameless refusal must count once under %q, got %v", label, got)
		}
	})

	t.Run("stream", func(t *testing.T) {
		start := ccFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","input":{}}}`)
		before := count("org-1")
		g, _ := ccGateWithLog(ccMsgStartFrame+start+ccToolStop(0)+ccDeltaFrame+ccStopFrame, denyTool("bash"))

		out, err := io.ReadAll(g)

		if err != nil || strings.Contains(string(out), "toolu_1") || g.removedCnt != 1 {
			t.Fatalf("a nameless declaration must be swallowed with its run, err=%v:\n%s", err, out)
		}
		if got := count("org-1") - before; got != 1 {
			t.Fatalf("a nameless refusal must count once under %q, got %v", label, got)
		}
	})
}
