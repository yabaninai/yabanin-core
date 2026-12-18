package builtins

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

func TestPackRuleSignedINN12Replacement(t *testing.T) {
	const digest = "752c16dcf4264a158c35f54781f083acf26c17c37e81a43d105952c2fd6730ae"
	raw, err := os.ReadFile("../../guardhooks/testdata/weighted/ru/detector.json")
	require.NoError(t, err)
	rules := strings.Replace(string(raw), `"rule_id":`, `"replaces_builtin":"ru:inn12","rule_id":`, 1)
	id := guardhooks.RuleVersion{PackID: "ru", PackVersion: "2", RuleID: "inn12", RuleVersion: "1"}
	cfg := writePackRuleFixture(t, "guardpacks.v2-preview.2", rules, id)
	require.Equal(t, digest, cfg.Digest)
	requirePackRuleRegistrationRefused(t, cfg)
	cfg = signPackRuleForTest(t, cfg)
	engine := pipeline.NewEngine()
	name, err := RegisterPackRule(engine.Steps(), cfg)
	require.NoError(t, err)
	require.Equal(t, "pack/"+digest+"/inn12", name)
	policy, err := engine.CompilePolicy(packRuleRegistrationPolicy(name, map[string]any{"action": "deny"}))
	require.NoError(t, err)

	const corrected = "ИНН 500100732259"
	const legacyOnly = "ИНН 500100732217"
	got := engine.Run(t.Context(), []pipeline.Compiled{policy}, reqPayload(corrected+" "+legacyOnly))
	assertRan(t, got)
	require.Equal(t, pipeline.ActionDeny, got.Verdict)
	want := []pipeline.Finding{{Step: "s1", Category: "innsnils", Severity: "high", Span: "7:19", Action: pipeline.ActionDeny}}
	if !slices.Equal(got.Findings, want) {
		t.Fatal("expected only the corrected INN12 byte range without raw evidence")
	}
	got = engine.Run(t.Context(), []pipeline.Compiled{policy}, reqPayload(legacyOnly))
	assertRan(t, got)
	require.Equal(t, pipeline.ActionAllow, got.Verdict)
	if len(got.Findings) != 0 {
		t.Fatal("the old checksum alone must not trigger the selected rule")
	}

	stale := cfg
	stale.Verifier = nil
	requirePackRuleRegistrationRefused(t, stale)
	stale = cfg
	stale.Digest = packRuleRegistrationDigest
	requirePackRuleRegistrationRefused(t, stale)
	stale = cfg
	stale.Rule.PackVersion = "1"
	requirePackRuleRegistrationRefused(t, stale)
	writeRuleManifest(t, filepath.Join(filepath.Dir(cfg.ManifestPath), "detector.json"), []byte(rules+" "))
	requirePackRuleRegistrationRefused(t, cfg)
}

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
