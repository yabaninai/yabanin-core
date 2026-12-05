package cli

// Regressions for a decision-bearing member spelled once under a case
// fold: the tagged decode (and a key-folding client) reads it, an
// exact-key read does not — so the gate must refuse the record instead of
// deciding it under one reading.

import (
	"net/http"
	"strings"
	"testing"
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
