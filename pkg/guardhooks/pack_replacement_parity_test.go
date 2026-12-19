package guardhooks

import (
	"os"

	"slices"

	"testing"
)

func replacementParitySource(t *testing.T, schema string, replacement bool) (PackSource, SignatureVerifier) {
	t.Helper()
	if ReplacementPackManifestVersion != "guardpacks.v2-preview.2" {
		t.Fatal("unexpected replacement schema version")
	}
	path := "testdata/weighted/ru/detector.json"
	if replacement {
		path = "testdata/replacement/ru/versions/2/detector.json"
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dir, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dir.Close() }()
	if err := dir.WriteFile("detector.json", content, 0o600); err != nil {
		t.Fatal(err)
	}
	author := newSigningFixture(t)
	manifest := PackManifest{
		SchemaVersion: schema, PackID: "ru", PackVersion: "2", RuntimeAPI: RuntimeVersion,
		Files: []PackFile{{Path: "detector.json", SHA256: sha256Sum(content)}},
	}
	return PackSource{Root: root, Manifest: author.signManifest(t, manifest, testSignKeyID)}, testVerifier(t, author)
}

func replacementParityHook(t *testing.T) *Hook {
	t.Helper()
	source, verifier := replacementParitySource(t, ReplacementPackManifestVersion, true)
	pack, rules, err := LoadDetectorPackWithVerifier(source.Root, source.Manifest, verifier)
	if err != nil || len(rules) != 1 {
		t.Fatalf("verify replacement pack: %v", err)
	}
	if _, err := LoadPackHookWithVerifier(ModeRedact, verifier, []PackSource{source}); err == nil {
		t.Fatal("replacement activated without an explicit pin")
	}
	pinned, err := WithReplacementPins(verifier, pack.Digest)
	if err != nil {
		t.Fatalf("pin replacement pack: %v", err)
	}
	hook, err := LoadPackHookWithVerifier(ModeRedact, pinned, []PackSource{source})
	if err != nil {
		t.Fatalf("activate replacement pack: %v", err)
	}
	return hook
}

func TestReplacementParityActions(t *testing.T) {
	hook := replacementParityHook(t)
	// The old coefficients produce check digits 1 and 7 for this prefix;
	// the replacement's first check digit is 5.
	const legacy = "500100732217"
	cases := []struct {
		name, text, redacted string
		hits                 []Hit
	}{
		{"current", "ИНН 500100732259!", "ИНН [REDACTED_ID]!", []Hit{{Category: CatINNSNILS, Outcome: OutcomeRedact}}},
		{"mutated", "ИНН 500100732258!", "ИНН 500100732258!", nil},
		{"legacy-only", "ИНН " + legacy + "!", "ИНН " + legacy + "!", nil},
		{"inn10", "ИНН 7707083893!", "ИНН [REDACTED_ID]!", []Hit{{Category: CatINNSNILS, Outcome: OutcomeRedact}}},
		{"mixed", "ёж: 500100732259; 7707083893; 4111111111111111", "ёж: [REDACTED_ID]; [REDACTED_ID]; [REDACTED_PAN]", []Hit{{Category: CatINNSNILS, Outcome: OutcomeRedact}, {Category: CatPAN, Outcome: OutcomeRedact}}},
		{"legacy-with-unrelated-hit", "ёж: " + legacy + "; 4111111111111111", "ёж: " + legacy + "; [REDACTED_PAN]", []Hit{{Category: CatPAN, Outcome: OutcomeRedact}}},
		{"mutated-with-unrelated-hit", "ёж: 500100732258; 4111111111111111", "ёж: 500100732258; [REDACTED_PAN]", []Hit{{Category: CatPAN, Outcome: OutcomeRedact}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hook.Scan(tc.text); !slices.Equal(got, tc.hits) {
				t.Error("Scan category or outcome mismatch")
			}
			out, hits, err := hook.Apply(tc.text)
			if err != nil || !slices.Equal(hits, tc.hits) {
				t.Error("Apply category, outcome, or error mismatch")
			}
			if len(tc.hits) == 0 && out != nil || len(tc.hits) != 0 && string(out) != tc.redacted {
				t.Error("Apply changed the wrong span or failed to redact")
			}
			if hook.Redact(tc.text) != tc.redacted {
				t.Error("standalone Redact changed the wrong span or failed to redact")
			}
		})
	}
}

func TestReplacementParityRawFindings(t *testing.T) {
	hook := replacementParityHook(t)
	for _, tc := range []struct {
		name, text string
		start, end int
		count      int
	}{
		{"current", "ИНН 500100732259!", 7, 19, 1},
		{"mutated", "ИНН 500100732258!", 0, 0, 0},
		{"legacy-only", "ИНН 500100732217!", 0, 0, 0},
		{"inn10", "ИНН 7707083893!", 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := hook.evaluator.Evaluate(Invocation{Context: t.Context(), Version: RuntimeVersion, Phase: PhaseBefore, Kind: ContentText, Text: tc.text})
			if err != nil {
				t.Fatal("raw evaluation failed")
			}
			count := 0
			for _, finding := range result.Findings {
				if legacyTwelve(finding) {
					t.Error("replaced builtin INN12 produced a raw finding")
				}
				if finding.Detector == "pack:ru:inn12" {
					count++
					if finding.Category != CatINNSNILS || finding.Start != tc.start || finding.End != tc.end {
						t.Error("replacement finding has incorrect category or byte span")
					}
				}
			}
			if count != tc.count {
				t.Error("unexpected replacement finding count")
			}
		})
	}
}

func TestReplacementParityPreviewOneRemainsAdditive(t *testing.T) {
	source, verifier := replacementParitySource(t, WeightedPackManifestVersion, false)
	hook, err := LoadPackHookWithVerifier(ModeRedact, verifier, []PackSource{source})
	if err != nil {
		t.Fatalf("load additive preview pack: %v", err)
	}
	result, err := hook.evaluator.Evaluate(Invocation{Context: t.Context(), Version: RuntimeVersion, Phase: PhaseBefore, Kind: ContentText, Text: "ИНН 500100732217!"})
	if err != nil {
		t.Fatal("additive evaluation failed")
	}
	count := 0
	for _, finding := range result.Findings {
		if finding.Detector == "ru:inn12" {
			count++
		}
	}
	if count != 1 {
		t.Error("preview.1 must retain exactly one builtin INN12 finding")
	}
	if hook.Redact("ИНН 500100732217!") != "ИНН [REDACTED_ID]!" {
		t.Error("preview.1 must retain legacy INN12 redaction")
	}
}

func legacyTwelve(f Finding) bool {
	return f.Detector == "ru:inn12" || (f.Detector == "ru:inn" && f.End-f.Start == 12)
}
