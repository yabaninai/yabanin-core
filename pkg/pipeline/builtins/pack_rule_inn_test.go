package builtins

import (
	"slices"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/pipeline"
)

func TestPackRuleINN12(t *testing.T) {
	const (
		valid  = "500100732259"
		stepID = "check-inn12"
	)
	decoy := valid[:len(valid)-1] + "8"
	if _, hits, err := guardhooks.New(guardhooks.ModeRedact).Apply("ИНН " + valid); err != nil || len(hits) != 0 {
		t.Fatal("legacy hook must accept the fixture without reporting a hit")
	}

	eng := pipeline.NewEngine()
	detector, err := RegisterPackRule(eng.Steps(), PackRule{
		ManifestPath: "../../guardhooks/testdata/weighted/ru/manifest.json",
		Digest:       "111e546d7bb541adb912e4a3e67c76dfe501e8e3818351f13994a6992e58b4e5",
		Rule:         guardhooks.RuleVersion{PackID: "ru", PackVersion: "1", RuleID: "inn12", RuleVersion: "1"},
	})
	if err != nil {
		t.Fatalf("register weighted INN12 rule: %v", err)
	}

	wantMatch := []pipeline.Finding{{
		Step:     stepID,
		Category: "innsnils",
		Severity: "high",
		Span:     "12:24", // The joined prefix "До\nИНН " occupies 12 UTF-8 bytes.
		Evidence: "",
		Action:   pipeline.ActionDeny,
	}}
	for _, tc := range []struct {
		name         string
		shadowMode   bool
		digits       string
		verdict      pipeline.Action
		shadow       pipeline.Action
		wantFindings []pipeline.Finding
	}{
		{"enforce", false, valid, pipeline.ActionDeny, pipeline.ActionAllow, wantMatch},
		{"shadow", true, valid, pipeline.ActionAllow, pipeline.ActionDeny, wantMatch},
		{"changed-check-digit", false, decoy, pipeline.ActionAllow, pipeline.ActionAllow, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := pipeline.Policy{
				APIVersion: pipeline.APIVersionYPP,
				Kind:       pipeline.KindPolicy,
				Name:       "pack-inn12-test",
				Mode:       pipeline.ModeEnforce,
				Hooks:      []pipeline.Hook{pipeline.HookPreUpstream},
				Steps: []pipeline.StepSpec{{
					ID: stepID, Detector: detector, Params: map[string]any{"action": "deny"},
				}},
			}
			if tc.shadowMode {
				spec.Mode = pipeline.ModeShadow
			}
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
			if len(res.Trace) != 1 || res.Trace[0].Outcome != pipeline.StepRan {
				t.Fatal("expected exactly one successful step execution")
			}
			if res.Verdict != tc.verdict || res.ShadowAction() != tc.shadow {
				t.Errorf("expected verdict %q and shadow verdict %q", tc.verdict, tc.shadow)
			}
			if len(res.Findings) != len(tc.wantFindings) {
				t.Fatalf("got %d findings, want %d", len(res.Findings), len(tc.wantFindings))
			}
			if !slices.Equal(res.Findings, tc.wantFindings) {
				t.Error("finding must report the configured step, innsnils category, high severity, byte span 12:24, empty evidence, and deny action")
			}
		})
	}
}
