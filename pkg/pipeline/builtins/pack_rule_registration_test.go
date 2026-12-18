package builtins

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/pipeline"
)

const packRuleRegistrationDigest = "111e546d7bb541adb912e4a3e67c76dfe501e8e3818351f13994a6992e58b4e5"

func packRuleRegistrationConfig() PackRule {
	return PackRule{
		ManifestPath: "../../guardhooks/testdata/weighted/ru/manifest.json",
		Digest:       packRuleRegistrationDigest,
		Rule:         guardhooks.RuleVersion{PackID: "ru", PackVersion: "1", RuleID: "inn12", RuleVersion: "1"},
	}
}

func requirePackRuleRegistrationRefused(t *testing.T, cfg PackRule) {
	t.Helper()
	e := testEngine(t)
	before := e.Steps().Names()
	if name, err := RegisterPackRule(e.Steps(), cfg); err == nil {
		t.Errorf("registration succeeded as %q, want refusal", name)
	}
	if after := e.Steps().Names(); !slices.Equal(after, before) {
		t.Errorf("registry names after refusal = %v, want %v", after, before)
	}
}

func registerPackRuleForTest(t *testing.T) (*pipeline.Engine, string) {
	t.Helper()
	e := pipeline.NewEngine()
	name, err := RegisterPackRule(e.Steps(), packRuleRegistrationConfig())
	if err != nil {
		t.Fatalf("register fixture rule: %v", err)
	}
	if got := e.Steps().Names(); name == "" || !slices.Equal(got, []string{name}) {
		t.Fatalf("registry names = %v, want only returned nonempty name %q", got, name)
	}
	return e, name
}

func packRuleRegistrationPolicy(name string, params map[string]any) pipeline.Policy {
	return pipeline.Policy{
		APIVersion: pipeline.APIVersionYPP,
		Kind:       pipeline.KindPolicy,
		Name:       "test-pack-rule",
		Mode:       pipeline.ModeEnforce,
		Hooks:      []pipeline.Hook{pipeline.HookPreUpstream},
		Steps:      []pipeline.StepSpec{{ID: "s1", Detector: name, Params: params}},
	}
}

func TestPackRuleRegistrationInvalidDigest(t *testing.T) {
	for name, digest := range map[string]string{
		"missing":   "",
		"short":     packRuleRegistrationDigest[1:],
		"non-hex":   "g" + packRuleRegistrationDigest[1:],
		"uppercase": strings.ToUpper(packRuleRegistrationDigest),
		"mismatch":  "2" + packRuleRegistrationDigest[1:],
	} {
		t.Run(name, func(t *testing.T) {
			cfg := packRuleRegistrationConfig()
			cfg.Digest = digest
			requirePackRuleRegistrationRefused(t, cfg)
		})
	}
}

func TestPackRuleRegistrationInvalidIdentity(t *testing.T) {
	for name, rule := range map[string]guardhooks.RuleVersion{
		"wrong-pack-id":        {PackID: "elsewhere", PackVersion: "1", RuleID: "inn12", RuleVersion: "1"},
		"wrong-pack-version":   {PackID: "ru", PackVersion: "2", RuleID: "inn12", RuleVersion: "1"},
		"wrong-rule-id":        {PackID: "ru", PackVersion: "1", RuleID: "other", RuleVersion: "1"},
		"wrong-rule-version":   {PackID: "ru", PackVersion: "1", RuleID: "inn12", RuleVersion: "2"},
		"missing-pack-id":      {PackVersion: "1", RuleID: "inn12", RuleVersion: "1"},
		"missing-pack-version": {PackID: "ru", RuleID: "inn12", RuleVersion: "1"},
		"missing-rule-id":      {PackID: "ru", PackVersion: "1", RuleVersion: "1"},
		"missing-rule-version": {PackID: "ru", PackVersion: "1", RuleID: "inn12"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := packRuleRegistrationConfig()
			cfg.Rule = rule
			requirePackRuleRegistrationRefused(t, cfg)
		})
	}
}

func TestPackRuleRegistrationMissingManifest(t *testing.T) {
	cfg := packRuleRegistrationConfig()
	cfg.ManifestPath = filepath.Join(t.TempDir(), "missing.json")
	requirePackRuleRegistrationRefused(t, cfg)
}

func TestPackRuleRegistrationMissingDetector(t *testing.T) {
	cfg := packRuleRegistrationConfig()
	manifest, err := os.ReadFile(filepath.Clean(cfg.ManifestPath))
	if err != nil {
		t.Fatalf("read fixture manifest: %v", err)
	}
	cfg.ManifestPath = filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(cfg.ManifestPath, manifest, 0o600); err != nil {
		t.Fatalf("copy fixture manifest: %v", err)
	}
	requirePackRuleRegistrationRefused(t, cfg)
}

func TestPackRuleRegistrationDuplicate(t *testing.T) {
	if _, err := RegisterPackRule(nil, packRuleRegistrationConfig()); err == nil {
		t.Fatal("registration without a registry succeeded")
	}
	e, name := registerPackRuleForTest(t)
	if _, err := RegisterPackRule(e.Steps(), packRuleRegistrationConfig()); err == nil {
		t.Error("duplicate registration succeeded")
	}
	if got := e.Steps().Names(); !slices.Equal(got, []string{name}) {
		t.Errorf("registry names after duplicate = %v, want [%s]", got, name)
	}
	if _, err := e.CompilePolicy(packRuleRegistrationPolicy(name, nil)); err != nil {
		t.Errorf("compile original step after duplicate refusal: %v", err)
	}
}

func TestPackRuleRegistrationValidActions(t *testing.T) {
	e, name := registerPackRuleForTest(t)
	if _, err := testEngine(t).CompilePolicy(packRuleRegistrationPolicy(name, nil)); err == nil {
		t.Error("pack rule compiled without explicit registration")
	}
	for action, params := range map[string]map[string]any{
		"omitted": nil,
		"flag":    {"action": "flag"},
		"deny":    {"action": "deny"},
	} {
		t.Run(action, func(t *testing.T) {
			if _, err := e.CompilePolicy(packRuleRegistrationPolicy(name, params)); err != nil {
				t.Fatalf("compile registered step: %v", err)
			}
		})
	}
}

func TestPackRuleRegistrationForbiddenParams(t *testing.T) {
	e, name := registerPackRuleForTest(t)
	for key, value := range map[string]any{
		"manifest_path": packRuleRegistrationConfig().ManifestPath,
		"detector_path": "detector.json",
		"pattern":       `\b[0-9]{12}\b`,
		"trust_keys":    []string{"test-key"},
		"kinds":         []any{"request"},
		"selectors":     map[string]any{"rule_id": "inn12"},
		"pack_id":       "ru",
		"pack_version":  "1",
		"rule_id":       "inn12",
		"rule_version":  "1",
		"digest":        packRuleRegistrationDigest,
	} {
		t.Run(key, func(t *testing.T) {
			params := map[string]any{"action": "deny", key: value}
			if _, err := e.CompilePolicy(packRuleRegistrationPolicy(name, params)); err == nil {
				t.Fatalf("compile accepted forbidden param %q", key)
			}
		})
	}
}

func TestPackRuleRegistrationInvalidActions(t *testing.T) {
	e, name := registerPackRuleForTest(t)
	for label, action := range map[string]any{
		"mask":      "mask",
		"allow":     "allow",
		"empty":     "",
		"uppercase": "DENY",
		"boolean":   true,
		"null":      nil,
	} {
		t.Run(label, func(t *testing.T) {
			params := map[string]any{"action": action}
			if _, err := e.CompilePolicy(packRuleRegistrationPolicy(name, params)); err == nil {
				t.Fatalf("compile accepted action %#v", action)
			}
		})
	}
}
