package guardhooks

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReplacementTrustPolicy(t *testing.T) {
	key := newSigningFixture(t)
	v := testVerifier(t, key)
	digest := strings.Repeat("ab", 32)
	for _, raw := range []string{" ", "abc", strings.Repeat("g", 64), strings.ToUpper(digest), digest + " ", "," + digest, digest + ",", digest + "," + digest} {
		if _, err := WithReplacementPins(v, raw); err == nil {
			t.Error("accepted invalid digest list")
		}
	}
}
func TestReplacementVerifierSettings(t *testing.T) {
	key := newSigningFixture(t)
	digest := strings.Repeat("ab", 32)
	if _, _, err := NewVerifierWithReplacementPins("", nil, digest); err == nil {
		t.Error("configured pins without trust keys")
	}
	if _, _, err := NewVerifierWithReplacementPins("", []string{"broken"}, digest); err == nil {
		t.Error("configured pins with invalid trust keys")
	}
	inline := testSignKeyID + "=" + base64.StdEncoding.EncodeToString(key.pub)
	if verified, ok, err := NewVerifierWithReplacementPins("", []string{inline}, digest); err != nil || !ok || verified == nil {
		t.Fatalf("valid configuration: %v", err)
	}
	if empty, ok, err := NewVerifierWithReplacementPins("", nil, ""); err != nil || ok || empty != nil {
		t.Error("empty trust settings changed")
	}
}

func TestReplacementStrictTarget(t *testing.T) {
	source, verifier := replacementParitySource(t, ReplacementPackManifestVersion, true)
	verified, _, err := LoadDetectorPackWithVerifier(source.Root, source.Manifest, verifier)
	if err != nil {
		t.Fatal(err)
	}
	m := verified.Manifest
	raw, err := os.ReadFile(filepath.Join(source.Root, "detector.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{
		{"ru:inn12", "ru:snils"}, {"\"inn12\"", "\"inn10\""}, {"innsnils", "pan"}, {"{12}", "{10}"}, {"replaces_builtin", "Replaces_Builtin"},
		{"weighted_digits", "unused"}, {"\"rule_id\":", "\"replaces_builtin\":null,\"rule_id\":"},
	} {
		input := strings.Replace(string(raw), pair[0], pair[1], 1)
		if _, err := compilePackDetectors([]byte(input), m); err == nil {
			t.Errorf("accepted change to %s", pair[0])
		}
	}
	m.PackID = "another"
	if _, err := compilePackDetectors(raw, m); err == nil {
		t.Error("accepted wrong pack ID")
	}
	m = verified.Manifest
	m.Signature = nil
	unsigned, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodePackManifestWithVerifier(unsigned, verifier); err == nil {
		t.Fatal("unsigned replacement was admitted")
	}
}

func TestReplacementDowngrade(t *testing.T) {
	for _, input := range []string{
		`{"detectors":[{"rule_id":"r","rule_version":"1","category":"secret","pattern":"x","replaces_builtin":"ru:inn12"}]}`,
		`{"detectors":[{"rule_id":"r","rule_version":"1","category":"secret","pattern":"x"}],"replaces_builtin":"ru:inn12"}`,
	} {
		if _, err := decodeLegacyRules([]byte(input)); err == nil {
			t.Error("v1 accepted a replacement claim")
		}
	}
	source, verifier := replacementParitySource(t, WeightedPackManifestVersion, true)
	if _, _, err := LoadDetectorPackWithVerifier(source.Root, source.Manifest, verifier); err == nil {
		t.Error("preview.1 accepted a replacement claim")
	}
}

func replacementTestPack(t *testing.T) (PackSource, SignatureVerifier, []VersionedDetector) {
	t.Helper()
	source, verifier := replacementParitySource(t, ReplacementPackManifestVersion, true)
	verified, raw, err := LoadDetectorPackWithVerifier(source.Root, source.Manifest, verifier)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewEvaluator(raw...)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewWithEvaluator(ModeRedact, e).Apply("input"); !errors.Is(err, ErrDenied) {
		t.Error("raw preview used as an active replacement")
	}
	pinned, err := WithReplacementPins(verifier, verified.Digest)
	if err != nil {
		t.Fatal(err)
	}
	_, rules, err := LoadDetectorPackWithVerifier(source.Root, source.Manifest, pinned)
	if err != nil {
		t.Fatal(err)
	}
	return source, pinned, rules
}

func TestReplacementStandalone(t *testing.T) {
	source, verifier, rules := replacementTestPack(t)
	e, err := NewEvaluator(rules...)
	if err != nil {
		t.Fatal(err)
	}
	hook := NewWithEvaluator(ModeRedact, e)
	if hook.Redact("500100732217 500100732259") != "500100732217 [REDACTED_ID]" {
		t.Error("legacy mask reapplied")
	}
	if hook.Redact("500100732217") != "500100732217" {
		t.Error("legacy mask used without a hit")
	}
	if replacementParityHook(t).Redact("112-233-445 95") != "[REDACTED_ID]" {
		t.Error("SNILS detection changed")
	}
	if err := os.WriteFile(filepath.Join(source.Root, "detector.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPackHookWithVerifier(ModeRedact, verifier, []PackSource{source}); err == nil {
		t.Fatal("accepted modified detector bytes")
	}
}

func TestReplacementAliasConflict(t *testing.T) {
	source, verifier, rules := replacementTestPack(t)
	for _, alias := range [][2]string{{"ru", "inn12"}, {"ru", "inn"}, {"pack", "ru:inn12"}, {"pack:ru", "inn12"}, {"core.guardrails", "ru:inn12"}} {
		other := testVersionedDetector{id: RuleVersion{PackID: alias[0], PackVersion: "2", RuleID: alias[1], RuleVersion: "2"}}
		if _, err := NewEvaluator(rules[0], other); err == nil {
			t.Error("ambiguous standalone authority")
		}
		if _, err := NewExtendedEvaluator(rules[0], other); err == nil {
			t.Error("ambiguous extended authority")
		}
	}
	sources := []PackSource{source, aliasSource(t)}
	if _, err := LoadPackHookWithVerifier(ModeDeny, verifier, sources); err == nil {
		t.Error("ambiguous labels accepted in hook")
	}
	life := NewPackLifecycleWithVerifier("", ModeDeny, nil, verifier)
	if _, err := life.StageSources(sources); err == nil {
		t.Error("ambiguous labels accepted in shadow")
	}
}

func aliasSource(t *testing.T) PackSource {
	t.Helper()
	root := t.TempDir()
	content := []byte(`{"detectors":[{"rule_id":"ru:inn12","rule_version":"1","category":"innsnils","pattern":"other"}]}`)
	if err := os.WriteFile(filepath.Join(root, "detector.json"), content, 0600); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(PackManifest{SchemaVersion: GuardPackManifestVersion, RuntimeAPI: RuntimeVersion, PackID: "pack", PackVersion: "1", Files: []PackFile{{Path: "detector.json", SHA256: sha256Sum(content)}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadDetectorPack(root, manifest); err != nil {
		t.Fatal(err)
	}
	return PackSource{Root: root, Manifest: manifest}
}
