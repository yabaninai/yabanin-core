package builtins

import (
	"slices"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/pipeline"
)

func TestPackRuleINN12(t *testing.T) {
	const valid = "500100732259"
	decoy := valid[:len(valid)-1] + "8"
	if _, hits, err := guardhooks.New(guardhooks.ModeRedact).Apply("ИНН " + valid); err != nil || len(hits) != 0 {
		t.Fatal("legacy hook must accept the fixture without reporting a hit")
	}

	eng, detector := registerPackRuleForTest(t)
	wantMatch := []pipeline.Finding{{
		Step:     "pack-step",
		Category: "innsnils",
		Severity: "high",
		Span:     "12:24", // The joined prefix "До\nИНН " occupies 12 UTF-8 bytes.
		Evidence: "",
		Action:   pipeline.ActionDeny,
	}}
	for _, tc := range []struct {
		name         string
		mode         pipeline.Mode
		digits       string
		verdict      pipeline.Action
		shadow       pipeline.Action
		wantFindings []pipeline.Finding
	}{
		{"enforce", pipeline.ModeEnforce, valid, pipeline.ActionDeny, pipeline.ActionAllow, wantMatch},
		{"shadow", pipeline.ModeShadow, valid, pipeline.ActionAllow, pipeline.ActionDeny, wantMatch},
		{"changed-check-digit", pipeline.ModeEnforce, decoy, pipeline.ActionAllow, pipeline.ActionAllow, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := packRuleRegistrationPolicy(detector, map[string]any{"action": "deny"})
			spec.Mode = tc.mode
			spec.Steps[0].ID = "pack-step"
			policy, err := eng.CompilePolicy(spec)
			if err != nil {
				t.Fatalf("compile weighted INN12 policy: %v", err)
			}

			res := eng.Run(t.Context(), []pipeline.Compiled{policy}, &pipeline.Payload{
				Kind:     pipeline.KindRequest,
				Endpoint: "chat",
				Messages: []pipeline.Message{
					{Role: "user", Content: "До"},
					{Role: "assistant", Content: ""},
					{Role: "user", Content: "ИНН " + tc.digits + " — тест"},
				},
			})
			assertRan(t, res)
			if res.Verdict != tc.verdict || res.ShadowAction() != tc.shadow {
				t.Errorf("expected verdict %q and shadow verdict %q", tc.verdict, tc.shadow)
			}
			if !slices.Equal(res.Findings, tc.wantFindings) {
				t.Error("finding must report the configured step, innsnils category, high severity, byte span 12:24, empty evidence, and deny action")
			}
		})
	}
}
