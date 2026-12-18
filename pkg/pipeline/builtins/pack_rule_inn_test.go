package builtins

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

const inn12ReplacementDigest = "330bf670fbddc3cf80bfcae85ce9852858d2495019ec4b0e8b8070db5d2a5602"

func signedINN12Pack(t *testing.T) PackRule {
	t.Helper()
	raw, err := os.ReadFile("../../guardhooks/testdata/replacement/ru/versions/2/detector.json")
	require.NoError(t, err)
	id := guardhooks.RuleVersion{PackID: "ru", PackVersion: "2", RuleID: "inn12", RuleVersion: "2"}
	cfg := writePackRuleFixture(t, "guardpacks.v2-preview.2", string(raw), id)
	require.Equal(t, inn12ReplacementDigest, cfg.Digest)
	requirePackRuleRegistrationRefused(t, cfg)
	return signPackRuleForTest(t, cfg)
}

func TestPackRuleSignedINN12Replacement(t *testing.T) {
	cfg := signedINN12Pack(t)
	engine := pipeline.NewEngine()
	name, err := RegisterPackRule(engine.Steps(), cfg)
	require.NoError(t, err)
	require.Equal(t, "pack/"+inn12ReplacementDigest+"/inn12", name)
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
	path := filepath.Join(filepath.Dir(cfg.ManifestPath), "detector.json")
	rules, err := os.ReadFile(filepath.Clean(path))
	require.NoError(t, err)
	writeRuleManifest(t, path, append(rules, ' '))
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

func TestPackRuleConflictingSelection(t *testing.T) {
	eng := testEngine(t)
	current, err := RegisterPackRule(eng.Steps(), signedINN12Pack(t))
	require.NoError(t, err)
	raw, err := os.ReadFile("../../guardhooks/testdata/replacement/ru/versions/1/detector.json")
	require.NoError(t, err)
	id := guardhooks.RuleVersion{PackID: "ru", PackVersion: "1", RuleID: "inn12", RuleVersion: "1"}
	cfg := writePackRuleFixture(t, guardhooks.ReplacementPackManifestVersion, string(raw), id)
	prior, err := RegisterPackRule(eng.Steps(), signPackRuleForTest(t, cfg))
	require.NoError(t, err)
	for _, names := range [][2]string{{current, prior}, {current, NameNationalPII}, {NameNationalPII, current}} {
		p := packRuleRegistrationPolicy(names[0], nil)
		p.Steps = append(p.Steps, pipeline.StepSpec{ID: "other", Detector: names[1]})
		_, err = eng.CompilePolicy(p)
		require.ErrorContains(t, err, "conflicting policy bindings for ru/inn12")
	}
	p := packRuleRegistrationPolicy(current, nil)
	p.Steps = append(p.Steps, pipeline.StepSpec{ID: "other", Detector: "builtin/secrets"})
	_, err = eng.CompilePolicy(p)
	require.NoError(t, err)
}
