package builtins

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

const inventoryRules = `{"rules":[
{"rule_id":"other","rule_version":"1","category":"pan","pattern":"\\b[0-9]{3}\\b","weighted_digits":[{"weights":[2,2],"modulus":11,"remainder":10}]},
{"rule_id":"lot","rule_version":"2","category":"secret","pattern":"\\b[0-9]{3}\\b","weighted_digits":[{"weights":[1,1],"modulus":11,"remainder":10}]}]}`

func inventoryPack(t *testing.T, schema, rules string) PackRule {
	t.Helper()
	return writePackRuleFixture(t, schema, rules, guardhooks.RuleVersion{
		PackID: "warehouse", PackVersion: "3", RuleID: "lot", RuleVersion: "2",
	})
}

func writePackRuleFixture(t *testing.T, schema, rules string, id guardhooks.RuleVersion) PackRule {
	t.Helper()
	dir := t.TempDir()
	data := []byte(rules)
	manifest := fmt.Sprintf(`{"schema_version":%q,"pack_id":%q,"pack_version":%q,"runtime_api":"guardrails.v1","files":[{"path":"detector.json","sha256":"%x"}]}`, schema, id.PackID, id.PackVersion, sha256.Sum256(data))
	path := filepath.Join(dir, "manifest.json")
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	require.NoError(t, root.WriteFile("detector.json", data, 0o600))
	require.NoError(t, root.WriteFile("manifest.json", []byte(manifest), 0o600))
	return PackRule{
		ManifestPath: path, Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(manifest))),
		Rule: id,
	}
}

func TestPackRuleInventory(t *testing.T) {
	cfg := inventoryPack(t, "guardpacks.v2-preview.1", inventoryRules)
	engine := pipeline.NewEngine()
	name, err := RegisterPackRule(engine.Steps(), cfg)
	require.NoError(t, err)
	require.Contains(t, name, cfg.Digest)
	other := cfg
	other.Rule.RuleID, other.Rule.RuleVersion = "other", "1"
	alternate, err := RegisterPackRule(engine.Steps(), other)
	require.NoError(t, err)
	require.NotEqual(t, name, alternate)
	require.NoError(t, os.Remove(cfg.ManifestPath))
	policy, err := engine.LoadPolicy([]byte("apiVersion: ypp/v1\nkind: Policy\nname: inventory\nmode: enforce\nhooks: [pre_upstream]\nsteps:\n  - id: check\n    detector: " + name))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(cfg.ManifestPath), "detector.json"), []byte("{}"), 0o600))

	// Only the selected lot rule accepts 123. The other rule accepts 126.
	in := &pipeline.Payload{Kind: pipeline.KindRequest, Body: []byte("Ω 123 126")}
	got := engine.Run(t.Context(), []pipeline.Compiled{policy}, in)
	assertRan(t, got)
	want := []pipeline.Finding{{Step: "check", Category: "secret", Severity: "high", Span: "3:6", Action: pipeline.ActionFlag}}
	if !slices.Equal(got.Findings, want) || got.Verdict != pipeline.ActionFlag || got.Mutated != nil {
		t.Fatal("compiled rule did not preserve the reviewed detector and default flag")
	}
	requirePackRuleRegistrationRefused(t, cfg)
}

func writeRuleManifest(t *testing.T, path string, data []byte) {
	t.Helper()
	root, err := os.OpenRoot(filepath.Dir(path))
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	require.NoError(t, root.WriteFile(filepath.Base(path), data, 0o600))
}

func signPackRuleForTest(t *testing.T, cfg PackRule) PackRule {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	verifier, err := guardhooks.NewEd25519Verifier(map[string]ed25519.PublicKey{"test": public})
	require.NoError(t, err)
	cfg.Verifier = verifier
	requirePackRuleRegistrationRefused(t, cfg)
	raw, err := os.ReadFile(filepath.Clean(cfg.ManifestPath))
	require.NoError(t, err)
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(private, raw))
	signed := strings.TrimSuffix(string(raw), "}") + fmt.Sprintf(`,"signature":{"version":"guardpack-sig.v1","key_id":"test","algorithm":"ed25519","value":%q}}`, signature)
	writeRuleManifest(t, cfg.ManifestPath, []byte(signed))
	return cfg
}

func TestPackRuleTrust(t *testing.T) {
	cfg := signPackRuleForTest(t, inventoryPack(t, "guardpacks.v2-preview.1", inventoryRules))
	_, err := RegisterPackRule(pipeline.NewRegistry(), cfg)
	require.NoError(t, err)
	cfg.Verifier = nil
	requirePackRuleRegistrationRefused(t, cfg)
}

func TestPackRuleRejectsAmbiguousOrLegacyRule(t *testing.T) {
	ambiguous := strings.Replace(inventoryRules, `"other"`, `"lot"`, 1)
	requirePackRuleRegistrationRefused(t, inventoryPack(t, "guardpacks.v2-preview.1", ambiguous))
	const legacy = `{"detectors":[{"rule_id":"lot","rule_version":"2","category":"secret","pattern":"[0-9]+"}]}`
	cfg := inventoryPack(t, "guardpacks.v1", legacy)
	_, _, err := guardhooks.LoadDetectorPackPreview(cfg.ManifestPath, nil)
	require.NoError(t, err)
	requirePackRuleRegistrationRefused(t, cfg)
}

func TestPackRuleBudget(t *testing.T) {
	cfg := inventoryPack(t, "guardpacks.v2-preview.1", inventoryRules)
	engine := pipeline.NewEngine()
	name, err := RegisterPackRule(engine.Steps(), cfg)
	require.NoError(t, err)
	policy, err := engine.CompilePolicy(packRuleRegistrationPolicy(name, nil))
	require.NoError(t, err)
	full := "123 " + strings.Repeat("124 ", 9999)
	for _, text := range []string{full, "123 " + strings.Repeat("x", (1<<20)-4)} {
		got := engine.Run(t.Context(), []pipeline.Compiled{policy}, reqPayload(text))
		assertRan(t, got)
		require.Len(t, got.Findings, 1)
	}
	for _, text := range []string{full + "124", "123 " + strings.Repeat("x", (1<<20)-3), "123 \xff", "123 \x00"} {
		got := engine.Run(t.Context(), []pipeline.Compiled{policy}, reqPayload(text))
		require.Equal(t, pipeline.ActionDeny, got.Verdict)
		require.Empty(t, got.Findings)
		require.Nil(t, got.Mutated)
		require.Len(t, got.Trace, 1)
		require.Equal(t, pipeline.StepError, got.Trace[0].Outcome)
		require.NotEmpty(t, got.Trace[0].Error)
		require.NotContains(t, got.Trace[0].Error, "123")
	}

	factory, ok := engine.Steps().Factory(name)
	require.True(t, ok)
	step, err := factory(nil)
	require.NoError(t, err)
	require.Equal(t, name, step.Name())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := pipeline.Finding{Step: "prior"}
	out := &pipeline.Result{Findings: []pipeline.Finding{before}}
	for _, in := range []*pipeline.Payload{
		reqPayload(full + "124"),
		{Kind: pipeline.KindRequest, Body: make([]byte, (1<<20)+1)},
		{Kind: pipeline.KindRequest, Messages: []pipeline.Message{{Content: "123"}, {Content: strings.Repeat("x", (1<<20)-3)}}},
	} {
		require.Error(t, step.Run(t.Context(), &pipeline.Pipeline{}, in, out))
		require.Equal(t, []pipeline.Finding{before}, out.Findings)
	}
	require.ErrorIs(t, step.Run(ctx, &pipeline.Pipeline{}, reqPayload("123"), out), context.Canceled)
	require.Equal(t, []pipeline.Finding{before}, out.Findings)
}

func TestPackRuleRequestProjection(t *testing.T) {
	cfg := inventoryPack(t, "guardpacks.v2-preview.1", inventoryRules)
	engine := pipeline.NewEngine()
	name, err := RegisterPackRule(engine.Steps(), cfg)
	require.NoError(t, err)
	params := map[string]any{"action": "deny"}
	policy, err := engine.CompilePolicy(packRuleRegistrationPolicy(name, params))
	require.NoError(t, err)
	params["action"] = "flag"
	for _, in := range []*pipeline.Payload{
		{Kind: pipeline.KindResponse, Body: []byte("123")},
		{Kind: pipeline.KindToolArgs, Body: []byte("123")},
		{Kind: pipeline.KindStreamFinal, StreamChunk: "123"},
		{Kind: pipeline.KindRequest, Messages: []pipeline.Message{{Content: "clear"}}, Body: []byte("123")},
		{Kind: pipeline.KindRequest, Headers: map[string]string{"example": "123"}, Meta: &pipeline.RequestMeta{Key: "123"}},
	} {
		got := engine.Run(t.Context(), []pipeline.Compiled{policy}, in)
		assertRan(t, got)
		require.Empty(t, got.Findings)
	}
	for _, in := range []*pipeline.Payload{
		reqPayload("123"),
		{Kind: pipeline.KindRequest, StreamChunk: "123"},
	} {
		got := engine.Run(t.Context(), []pipeline.Compiled{policy}, in)
		assertRan(t, got)
		require.Equal(t, pipeline.ActionDeny, got.Verdict)
	}
}
