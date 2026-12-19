//go:build unix

package trcli

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
)

type retargetingPreviewVerifier struct {
	*guardhooks.Ed25519Verifier
	retarget func()
}

func (v *retargetingPreviewVerifier) Verify(manifest guardhooks.PackManifest, payload []byte) error {
	if err := v.Ed25519Verifier.Verify(manifest, payload); err != nil {
		return err
	}
	if retarget := v.retarget; retarget != nil {
		v.retarget = nil
		retarget()
	}
	return nil
}

func loadRetargetedPackPreview(t *testing.T, manifest, replacementRoot string, verifier *guardhooks.Ed25519Verifier) (*loadedPreview, error) {
	t.Helper()
	dir := t.TempDir()
	parent := filepath.Join(dir, "pack")
	replacement := filepath.Join(dir, "replacement")
	if err := os.Symlink(filepath.Dir(manifest), parent); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(replacementRoot, replacement); err != nil {
		t.Fatal(err)
	}
	wrapped := &retargetingPreviewVerifier{Ed25519Verifier: verifier, retarget: func() {
		if err := os.Rename(replacement, parent); err != nil {
			t.Fatalf("retarget pack parent: %v", err)
		}
	}}
	preview, err := loadPackPreview(filepath.Join(parent, filepath.Base(manifest)), wrapped)
	if wrapped.retarget != nil {
		t.Fatalf("manifest did not authenticate before retargeting: %v", err)
	}
	return preview, err
}

func TestEvaluatePackFilePinnedRoot(t *testing.T) {
	const signer = "signer"
	public, private := trustKey(t)
	verifier, err := guardhooks.NewEd25519Verifier(map[string]ed25519.PublicKey{signer: public})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("keeps the original detector", func(t *testing.T) {
		manifest, digest := writePreviewFixture(t)
		signTrustFixture(t, manifest, signer, private)
		preview, err := loadRetargetedPackPreview(t, manifest, t.TempDir(), verifier)
		if err != nil {
			t.Fatalf("load after retargeting to an empty directory: %v", err)
		}
		cmd := evaluatePackCmd()
		cmd.SetContext(t.Context())
		got, err := preview.evaluate(cmd, "TOKEN_42")
		if err != nil {
			t.Fatal(err)
		}
		want := []packPreviewMatch{{RuleID: "a-rule", RuleVersion: "1", Start: 0, End: 8}}
		if got.Digest != digest || !slices.Equal(got.Matches, want) {
			t.Fatalf("got digest %q and matches %v; want %q and %v", got.Digest, got.Matches, digest, want)
		}
	})
	t.Run("rejects a tampered original detector", func(t *testing.T) {
		manifest, _ := writePreviewFixture(t)
		replacement, _ := writePreviewFixture(t)
		signTrustFixture(t, manifest, signer, private)
		signTrustFixture(t, replacement, signer, private)
		writePreviewTestFile(t, filepath.Join(filepath.Dir(manifest), "detector.json"), `{"detectors":[]}`)
		preview, err := loadRetargetedPackPreview(t, manifest, filepath.Dir(replacement), verifier)
		if preview != nil || !errors.Is(err, errPackPreview) {
			t.Fatalf("expected rejection of tampered original after retargeting, got preview=%t, err=%v", preview != nil, err)
		}
	})
}

func TestEvaluatePackFilePathFollowsParent(t *testing.T) {
	decoy, _ := writePreviewFixture(t)
	target, digest := writeCompareFixture(t, "example.pack", "2", previewFixture)
	nested := filepath.Join(filepath.Dir(target), "inner")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(decoy), "to-inner")
	if err := os.Symlink(nested, link); err != nil {
		t.Fatal(err)
	}
	// A lexical clean would select the decoy beside the link.
	path := link + "/../manifest.json"
	out, _, err := executePackPreview("TOKEN_42", "--manifest", path)
	if err != nil {
		t.Fatal(err)
	}
	var report packPreviewReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if report.PackVersion != "2" || report.Digest != digest {
		t.Fatalf("resolved the wrong pack: %+v", report)
	}
}

func TestEvaluatePackFileDetectorLinks(t *testing.T) {
	path, _ := writePreviewFixture(t)
	detector := filepath.Join(filepath.Dir(path), "detector.json")
	payload := filepath.Join(filepath.Dir(path), "payload")
	if err := os.Rename(detector, payload); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(payload, detector); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executePackPreview("TOKEN_42", "--manifest", path); err != nil {
		t.Fatalf("unsigned in-pack absolute detector link: %v", err)
	}
	public, private := trustKey(t)
	signTrustFixture(t, path, "signer", private)
	args := []string{"--trusted-key", "signer=" + hex.EncodeToString(public), "--manifest", path}
	assertTrustDenied(t, args...)
	if err := os.Remove(detector); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(payload), detector); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executePackPreview("TOKEN_42", args...); err != nil {
		t.Fatalf("signed in-pack relative detector link: %v", err)
	}
}
