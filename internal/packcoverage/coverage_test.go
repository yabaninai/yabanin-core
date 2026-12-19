package packcoverage

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
)

const coverageDetector = `{"detectors":[{"rule_id":"sample","rule_version":"1","category":"secret","pattern":"synthetic marker"}]}`

func coveragePayload() string {
	return fmt.Sprintf(`{"schema_version":"guardpacks.v1","pack_id":"sample-pack","pack_version":"1.0.0","runtime_api":%q,`+
		`"files":[{"path":"detector.json","sha256":"%x"}],"coverage":[{"rule_id":"sample","ev_ids":["EV-A01"],"evidence_test":"private/test.go:12"}],`+
		`"not_covered":[{"ev_id":"EV-A02","state":"partial","reason":"Text only"},{"ev_id":"EV-A03","state":"not_covered","reason":"No tool events"}]}`,
		guardhooks.RuntimeVersion, sha256.Sum256([]byte(coverageDetector)))
}

func loadCoverageFixture(t *testing.T, manifest string, verifier guardhooks.SignatureVerifier) guardhooks.VerifiedPack {
	t.Helper()
	dir := t.TempDir()
	for name, contents := range map[string]string{"detector.json": coverageDetector, "manifest.json": manifest} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	verified, _, err := guardhooks.LoadDetectorPackPreview(filepath.Join(dir, "manifest.json"), verifier)
	if err != nil {
		t.Fatalf("load preview: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("remove pack files: %v", err)
	}
	return verified
}

func TestSignedOmitsUnsignedPack(t *testing.T) {
	t.Parallel()
	if got := Signed(loadCoverageFixture(t, coveragePayload(), nil)); got != nil {
		t.Fatalf("unsigned pack: got %+v, want nil", got)
	}
}

func TestSignedProjectsVerifiedDeclarations(t *testing.T) {
	t.Parallel()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate signing key: %v", err)
	}
	verifier, err := guardhooks.NewEd25519Verifier(map[string]ed25519.PublicKey{"sample-key": pub})
	if err != nil {
		t.Fatalf("configure verifier: %v", err)
	}
	payload := coveragePayload()
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(payload)))
	manifest := payload[:len(payload)-1] + `,"signature":{"version":"guardpack-sig.v1","key_id":"sample-key","algorithm":"ed25519","value":"` + sig + `"}}`
	verified := loadCoverageFixture(t, manifest, verifier)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	got := Signed(verified)
	assertCoverageReport(t, got, digest)
	got.PackID, got.Scenarios[0] = "changed", Scenario{EVID: "changed"}
	assertCoverageReport(t, Signed(verified), digest)
	if got.PackID != "changed" || got.Scenarios[0] != (Scenario{EVID: "changed"}) {
		t.Fatal("the next projection overwrote the first report")
	}
}

func assertCoverageReport(t *testing.T, got *Report, digest string) {
	t.Helper()
	if got == nil {
		t.Fatal("signed pack returned no report")
	}
	if meta := [4]string{got.PackID, got.PackVersion, got.Digest, got.KeyID}; meta != [4]string{"sample-pack", "1.0.0", digest, "sample-key"} {
		t.Fatalf("report metadata = %q", meta)
	}
	want := []Scenario{
		{EVID: "EV-A01", State: "covered"},
		{EVID: "EV-A02", State: "partial", Reason: "Text only"},
		{EVID: "EV-A03", State: "not_covered", Reason: "No tool events"},
		{EVID: "EV-A04", State: "unknown"}, {EVID: "EV-A05", State: "unknown"},
		{EVID: "EV-A06", State: "unknown"}, {EVID: "EV-A07", State: "unknown"}, {EVID: "EV-A08", State: "unknown"},
	}
	if !slices.Equal(got.Scenarios, want) {
		t.Fatalf("scenarios = %+v, want %+v", got.Scenarios, want)
	}
}
