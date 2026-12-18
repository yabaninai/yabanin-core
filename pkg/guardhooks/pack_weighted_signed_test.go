package guardhooks

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestSignedWeightedPack(t *testing.T) {
	author := newSigningFixture(t)
	verifier := testVerifier(t, author)
	root, unsigned := writeWeightedPack(t, weightedPackSchema, weightedPackJSON)
	signed := author.signManifest(t, mustDecodeManifest(t, unsigned), testSignKeyID)
	pack, rules, err := LoadDetectorPackWithVerifier(root, signed, verifier)
	if err != nil {
		t.Fatalf("load trusted signed weighted pack: %v", err)
	}
	if pack.Manifest.SchemaVersion != weightedPackSchema || len(rules) != 1 {
		t.Fatalf("got schema %q and %d rules, want %q and one rule", pack.Manifest.SchemaVersion, len(rules), weightedPackSchema)
	}

	t.Run("changed weight with matching file digest", func(t *testing.T) {
		content := strings.Replace(weightedPackJSON, `"weights":[3,1,7,9]`, `"weights":[4,1,7,9]`, 1)
		root, manifestBytes := writeWeightedPack(t, weightedPackSchema, content)
		modified := mustDecodeManifest(t, manifestBytes)
		modified.Signature = mustDecodeManifest(t, signed).Signature
		assertWeightedPackSignatureRejected(t, root, modified, verifier)
	})
	t.Run("downgraded manifest schema", func(t *testing.T) {
		modified := mustDecodeManifest(t, signed)
		modified.SchemaVersion = "guardpacks.v1"
		assertWeightedPackSignatureRejected(t, root, modified, verifier)
	})
}

func assertWeightedPackSignatureRejected(t *testing.T, root string, manifest PackManifest, verifier SignatureVerifier) {
	t.Helper()
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	_, rules, err := LoadDetectorPackWithVerifier(root, data, verifier)
	if err == nil || !strings.Contains(err.Error(), "ed25519 signature does not match the canonical pack payload") || len(rules) != 0 {
		t.Fatalf("expected signature mismatch and no rules, got %d rules, err=%v", len(rules), err)
	}
}

func TestSignedWeightedPackPreservesLegacyV1(t *testing.T) {
	const schema = "guardpacks.v1"
	const content = `{"detectors":[{` + weightedRuleFields + `}]}`
	author := newSigningFixture(t)
	root, legacyPayload := writeWeightedPack(t, schema, content)
	manifest := mustDecodeManifest(t, legacyPayload)
	// Sign the legacy wire bytes without using the current canonicalizer.
	manifest.Signature = &Signature{
		Version:   SignatureVersionV1,
		KeyID:     testSignKeyID,
		Algorithm: SignatureAlgorithmEd25519,
		Value:     base64.StdEncoding.EncodeToString(ed25519.Sign(author.priv, legacyPayload)),
	}
	signed, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	pack, rules, err := LoadDetectorPackWithVerifier(root, signed, testVerifier(t, author))
	if err != nil {
		t.Fatalf("load trusted legacy v1 pack: %v", err)
	}
	if pack.Manifest.SchemaVersion != schema || len(rules) != 1 {
		t.Fatalf("got schema %q and %d rules, want %q and one rule", pack.Manifest.SchemaVersion, len(rules), schema)
	}
}
