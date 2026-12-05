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

// ccFoldedReplies are buffered replies whose block array or stop reason
// rides one case-folded spelling of its member. member is the exact
// spelling the client is told.
var ccFoldedReplies = []struct{ name, reply, marker, member string }{
	{"block array under Content", `{"id":"msg_1","type":"message","role":"assistant","Content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-CMD"}}],"stop_reason":"tool_use"}`, "FOLD-CMD", "content"},
	{"block array under CONTENT", `{"id":"msg_1","type":"message","role":"assistant","CONTENT":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-CMD"}}],"stop_reason":"tool_use"}`, "FOLD-CMD", "content"},
	{"stop reason under Stop_Reason", `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-CMD"}}],"Stop_Reason":"tool_use"}`, "FOLD-CMD", "stop_reason"},
}

// TestMessagesNative_ToolPolicyJSONFoldedMemberWithheld pins the buffered
// surface: a reply whose content or stop_reason rides one case-folded
// spelling is withheld as undecodable (502, no retry), never served as a
// reply that carried no block. A folded member that decides nothing
// leaves the exact-spelling decision untouched (the control).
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

	t.Run("folded member that decides nothing is filtered", func(t *testing.T) {
		rec, _ := ccPostNativeJSON(t, `{"id":"msg_1","type":"message","Role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"cmd":"FOLD-CMD"}}],"stop_reason":"tool_use"}`, denyTool("bash"))

		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "FOLD-CMD") || !strings.Contains(rec.Body.String(), `"stop_reason":"end_turn"`) {
			t.Fatalf("an exact-spelling denial must be stripped from a served reply, got %d %s", rec.Code, rec.Body.String())
		}
	})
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
