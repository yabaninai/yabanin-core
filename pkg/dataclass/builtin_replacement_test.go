package dataclass

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"

	"reflect"
	"slices"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
)

const (
	builtinINN12Digest = "330bf670fbddc3cf80bfcae85ce9852858d2495019ec4b0e8b8070db5d2a5602"
	builtinINN12KeyID  = "dataclass-fixture"
)

func signedBuiltinINN12Manifest(t *testing.T, detector []byte) ([]byte, guardhooks.SignatureVerifier) {
	t.Helper()
	sum := sha256.Sum256(detector)
	manifest := guardhooks.PackManifest{
		SchemaVersion: guardhooks.ReplacementPackManifestVersion,
		PackID:        "ru",
		PackVersion:   "2",
		RuntimeAPI:    guardhooks.RuntimeVersion,
		Files:         []guardhooks.PackFile{{Path: "detector.json", SHA256: hex.EncodeToString(sum[:])}},
	}
	payload, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal("could not encode replacement fixture payload")
	}
	payloadDigest := sha256.Sum256(payload)
	if hex.EncodeToString(payloadDigest[:]) != builtinINN12Digest {
		t.Fatal("ru@2 fixture does not match the approved canonical digest")
	}
	public, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := guardhooks.NewEd25519Verifier(map[string]ed25519.PublicKey{builtinINN12KeyID: public})
	if err != nil {
		t.Fatal(err)
	}
	manifest.Signature = &guardhooks.Signature{
		Version:   guardhooks.SignatureVersionV1,
		KeyID:     builtinINN12KeyID,
		Algorithm: guardhooks.SignatureAlgorithmEd25519,
		Value:     base64.StdEncoding.EncodeToString(ed25519.Sign(key, payload)),
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal("could not encode signed replacement fixture")
	}
	return data, verifier
}

func builtinINN12Hook(t *testing.T) *guardhooks.Hook {
	t.Helper()
	const root = "../guardhooks/testdata/replacement/ru/versions/2"
	detector, err := os.ReadFile(root + "/detector.json")
	if err != nil {
		t.Fatal(err)
	}
	manifest, verifier := signedBuiltinINN12Manifest(t, detector)
	pinned, err := guardhooks.WithReplacementPins(verifier, builtinINN12Digest)
	if err != nil {
		t.Fatal("could not pin the replacement fixture digest")
	}
	hook, err := guardhooks.LoadPackHookWithVerifier(guardhooks.ModeRedact, pinned,
		[]guardhooks.PackSource{{Root: root, Manifest: manifest}})
	if err != nil {
		t.Fatal("could not load the signed, pinned ru@2 hook")
	}
	return hook
}

func classifyReplacementFixture(t *testing.T, b *BuiltinClassifier, ctx context.Context, req ClassifyRequest) ClassifyResult {
	t.Helper()
	req.TaxonomyVersion = b.TaxonomyVersion()
	got, err := b.Classify(ctx, req)
	if err != nil {
		t.Fatal("replacement fixture classification failed")
	}
	return got
}

func builtinINN12Span(start, end int, detector string) Span {
	return Span{Label: "pii.innsnils", Category: "innsnils", Start: start, End: end,
		Confidence: 1, Locale: "ru", Detector: detector}
}

func TestBuiltinRequestINN12Replacement(t *testing.T) {
	b := mustBuiltin(t, builtinTaxonomy(t, 1, "pii.innsnils"))
	const (
		corrected = "500100732259"
		legacy    = "500100732217"
		decoy     = "500100732258"
		mixed     = "ИНН " + corrected + " / " + legacy + " / " + decoy
	)
	req := ClassifyRequest{Text: mixed, TextType: TextTypePlain}
	before := classifyReplacementFixture(t, b, t.Context(), req)
	assertUnboundINN12Fixture(t, before)
	bound := guardhooks.WithRequestHook(t.Context(), builtinINN12Hook(t))
	for _, tc := range []struct {
		name string
		text string
		want []Span
	}{
		{"mixed", mixed, []Span{builtinINN12Span(7, 19, "pack:ru:inn12")}},
		{"corrected-only", corrected, []Span{builtinINN12Span(0, 12, "pack:ru:inn12")}},
		{"legacy-only", legacy, []Span{}},
		{"decoy", decoy, []Span{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyReplacementFixture(t, b, bound, ClassifyRequest{Text: tc.text, TextType: TextTypePlain})
			want := ClassifyResult{Labels: []ClassifiedLabel{}, Spans: tc.want, Unknown: len(tc.want) == 0}
			if !want.Unknown {
				want.Labels = []ClassifiedLabel{{Key: "pii.innsnils", Confidence: 1, SpanCount: 1}}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatal("wrong spans or classification metadata for the pinned INN-12 rule")
			}
		})
	}
	for _, fresh := range []context.Context{t.Context(), guardhooks.WithRequestHook(t.Context(), nil)} {
		if got := classifyReplacementFixture(t, b, fresh, req); !reflect.DeepEqual(got, before) {
			t.Fatal("the replacement affected a fresh request without a hook")
		}
	}
}

func assertUnboundINN12Fixture(t *testing.T, got ClassifyResult) {
	t.Helper()
	weak := builtinINN12Span(37, 49, "ru:inn12")
	weak.Confidence = 0.6
	expected := ClassifyResult{
		Labels: []ClassifiedLabel{{Key: "pii.innsnils", Confidence: 1, SpanCount: 3}},
		Spans:  []Span{builtinINN12Span(7, 19, "ru:inn12"), builtinINN12Span(22, 34, "ru:inn"), weak},
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatal("unexpected builtin check digits or format confidence")
	}
}

func TestBuiltinRequestINN12PreservesOtherRules(t *testing.T) {
	b := mustBuiltin(t, builtinTaxonomy(t, 1, "pii.innsnils", "secrets.credential_keys"))
	bound := guardhooks.WithRequestHook(t.Context(), builtinINN12Hook(t))
	for _, tc := range []struct {
		name      string
		text      string
		want      Span
		detectors []string
	}{
		{"inn10", "7707083893",
			builtinINN12Span(0, 10, ""), []string{"ru:inn", "ru:inn10"}},
		{"snils", "112-233-445 95",
			builtinINN12Span(0, 14, ""), []string{"ru:snils", "ru:snils-flex"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyReplacementFixture(t, b, bound, ClassifyRequest{Text: tc.text, TextType: TextTypePlain})
			labels := []ClassifiedLabel{{Key: tc.want.Label, Confidence: 1, SpanCount: 1}}
			if got.Unknown || !slices.Equal(got.Labels, labels) || len(got.Spans) != 1 {
				t.Fatal("expected exactly one finding for the unrelated builtin rule")
			}
			span := got.Spans[0]
			want := tc.want
			want.Detector = span.Detector
			if span != want || !slices.Contains(tc.detectors, span.Detector) {
				t.Fatal("the replacement changed unrelated builtin evidence")
			}
		})
	}
	t.Run("credential", func(t *testing.T) {
		req := ClassifyRequest{Text: `{"api_key":"abcdefgh12345678"}`, TextType: TextTypeJSON}
		before := classifyReplacementFixture(t, b, t.Context(), req)
		got := classifyReplacementFixture(t, b, bound, req)
		labels := []ClassifiedLabel{{Key: "secrets.credential_keys", Confidence: 1, SpanCount: 1}}
		if got.Unknown || !slices.Equal(got.Labels, labels) || len(got.Spans) != 1 || !reflect.DeepEqual(got, before) {
			t.Fatal("the replacement changed credential classification")
		}
		span := got.Spans[0]
		if span.Label != labels[0].Key || span.Category != string(guardhooks.CatCredential) ||
			span.Detector != "credential:key-value" || span.Locale != "" || span.Confidence != 1 {
			t.Fatal("wrong credential evidence metadata")
		}
	})
}

func TestBuiltinRequestINN12Canceled(t *testing.T) {
	b := mustBuiltin(t, builtinTaxonomy(t, 1, "pii.innsnils"))
	bound := guardhooks.WithRequestHook(t.Context(), builtinINN12Hook(t))
	ctx, cancel := context.WithCancel(bound)
	cancel()
	got, err := b.Classify(ctx, ClassifyRequest{
		Text: "500100732259", TextType: TextTypePlain, TaxonomyVersion: b.TaxonomyVersion(),
	})
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(got, ClassifyResult{}) {
		t.Fatal("a canceled replacement request must return no verdict")
	}
}
