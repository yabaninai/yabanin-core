package guardhooks

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDecodePackManifestRejectsAmbiguousSignedJSON(t *testing.T) {
	f := newSigningFixture(t)
	_, signed := writeSignedPack(t, f, "json-pack", "1", testSignKeyID)
	verifier := testVerifier(t, f)
	manifest, err := DecodePackManifestWithVerifier(signed, verifier)
	if err != nil {
		t.Fatalf("valid signed v1 manifest must verify: %v", err)
	}
	if manifest.Signature == nil || manifest.Signature.Value == "" {
		t.Fatal("verified fixture must retain its signature")
	}

	// Insert each conflicting field before the original, leaving the signed values intact.
	for _, tc := range []struct{ name, anchor, extra string }{
		{"duplicate pack_id", `"pack_id":`, `"pack_id":"other",`},
		{"case alias", `"pack_id":`, `"PACK_ID":"other",`},
		{"escaped alias", `"pack_id":`, `"pack\u005fid":"other",`},
		{"duplicate file digest", `"sha256":`, `"sha256":"wrong",`},
		{"duplicate signature", `"signature":`, `"signature":{"value":"wrong"},`},
		{"duplicate signature value", `"value":`, `"value":"wrong",`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if strings.Count(string(signed), tc.anchor) != 1 {
				t.Fatal("expected exactly one insertion point in the signed fixture")
			}
			changed := []byte(strings.Replace(string(signed), tc.anchor, tc.extra+tc.anchor, 1))
			if len(changed) <= len(signed) || !json.Valid(changed) {
				t.Fatal("expected a nonempty insertion that preserves JSON syntax")
			}
			if _, err := DecodePackManifestWithVerifier(changed, verifier); err == nil {
				t.Fatal("ambiguous signed manifest must be rejected")
			}
		})
	}
}

func TestLoadUnsignedPackRejectsDuplicateSignatureEndingInNull(t *testing.T) {
	f := newSigningFixture(t)
	root, signed := writeSignedPack(t, f, "json-pack", "1", testSignKeyID)
	manifest := mustDecodeManifest(t, signed)
	manifest.Signature = nil
	unsigned, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadDetectorPackWithVerifier(root, unsigned, nil); err != nil {
		t.Fatalf("unsigned fixture must load without a verifier: %v", err)
	}

	changed := []byte(strings.TrimSuffix(string(signed), "}") + `,"signature":null}`)
	if strings.Count(string(changed), `"signature":`) != 2 || !json.Valid(changed) {
		t.Fatal("expected valid JSON with two signature fields")
	}
	if _, _, err := LoadDetectorPackWithVerifier(root, changed, nil); err == nil {
		t.Fatal("a trailing null must not erase a declared signature")
	}
}
