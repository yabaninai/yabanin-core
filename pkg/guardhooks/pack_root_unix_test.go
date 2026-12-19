//go:build unix

package guardhooks

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPackRootVerificationStaysPinned(t *testing.T) {
	dir := t.TempDir()
	pack := filepath.Join(dir, "pack")
	replacement := filepath.Join(dir, "replacement")
	original, other := []byte("original detector"), []byte("replacement detector")
	requirePackRootSetup(t, os.Mkdir(pack, 0o700))
	requirePackRootSetup(t, os.Mkdir(replacement, 0o700))
	requirePackRootSetup(t, os.WriteFile(filepath.Join(pack, "detector.json"), original, 0o600))
	requirePackRootSetup(t, os.WriteFile(filepath.Join(replacement, "detector.json"), other, 0o600))
	root, err := os.OpenRoot(pack)
	requirePackRootSetup(t, err)
	t.Cleanup(func() { requirePackRootSetup(t, root.Close()) })

	requirePackRootSetup(t, os.Rename(pack, filepath.Join(dir, "saved")))
	requirePackRootSetup(t, os.Symlink(replacement, pack))

	file := PackFile{Path: "detector.json", SHA256: sha256Sum(original)}
	if err := verifyPackFile(root, file); err != nil {
		t.Errorf("original digest must verify on the retained root: %v", err)
	}
	manifest := PackManifest{Files: []PackFile{file}}
	got, err := loadVerifiedDetectorFileAt(root, manifest)
	requirePackRootSetup(t, err)
	if !bytes.Equal(got, original) {
		t.Errorf("loaded %q instead of the verified bytes", got)
	}
	file.SHA256 = sha256Sum(other)
	const mismatch = `guard pack verification: sha256 mismatch for "detector.json"`
	if err := verifyPackFile(root, file); err == nil || err.Error() != mismatch {
		t.Errorf("replacement digest: got %v, want %q", err, mismatch)
	}

	// Only the replacement has the expected bytes now.
	requirePackRootSetup(t, os.WriteFile(filepath.Join(replacement, "detector.json"), original, 0o600))
	requirePackRootSetup(t, root.WriteFile("detector.json", other, 0o600))
	if got, err := loadVerifiedDetectorFileAt(root, manifest); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") || got != nil {
		t.Errorf("tampered verified root returned %q, %v", got, err)
	}
}

func TestPackRootStableSymlinks(t *testing.T) {
	content := []byte(`{"detectors":[{"rule_id":"root-rule","rule_version":"1","category":"secret","pattern":"ROOT_MARKER"}]}`)
	manifest := PackManifest{
		SchemaVersion: GuardPackManifestVersion,
		PackID:        "root-test", PackVersion: "1", RuntimeAPI: RuntimeVersion,
		Files: []PackFile{{Path: "detector.json", SHA256: sha256Sum(content)}},
	}
	data, err := json.Marshal(manifest)
	requirePackRootSetup(t, err)
	t.Run("symlinked root", func(t *testing.T) {
		root := t.TempDir()
		link := filepath.Join(t.TempDir(), "pack")
		requirePackRootSetup(t, os.WriteFile(filepath.Join(root, "detector.json"), content, 0o600))
		requirePackRootSetup(t, os.Symlink(root, link))
		checkPackRootLoads(t, link, manifest, data)
	})
	t.Run("absolute in-pack symlink", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		requirePackRootSetup(t, err)
		target := filepath.Join(root, "payload.json")
		requirePackRootSetup(t, os.WriteFile(target, content, 0o600))
		requirePackRootSetup(t, os.Symlink(target, filepath.Join(root, "detector.json")))
		checkPackRootLoads(t, root, manifest, data)
	})
	t.Run("escaping symlink", func(t *testing.T) {
		root := t.TempDir()
		outside := filepath.Join(t.TempDir(), "payload.json")
		requirePackRootSetup(t, os.WriteFile(outside, content, 0o600))
		requirePackRootSetup(t, os.Symlink(outside, filepath.Join(root, "detector.json")))
		const escape = ` escapes pack root`
		if _, err := VerifyPack(root, manifest); err == nil || !strings.HasSuffix(err.Error(), escape) {
			t.Errorf("VerifyPack must reject the symlink escape: %v", err)
		}
		if _, _, err := LoadDetectorPack(root, data); err == nil || !strings.HasSuffix(err.Error(), escape) {
			t.Errorf("LoadDetectorPack must reject the symlink escape: %v", err)
		}
	})
}

func checkPackRootLoads(t *testing.T, root string, manifest PackManifest, data []byte) {
	t.Helper()
	if _, err := VerifyPack(root, manifest); err != nil {
		t.Fatalf("VerifyPack: %v", err)
	}
	_, detectors, err := LoadDetectorPack(root, data)
	if err != nil || len(detectors) != 1 || detectors[0].Identity().RuleID != "root-rule" {
		t.Fatalf("LoadDetectorPack: want one root-rule detector, got %v, %v", detectors, err)
	}
}

func requirePackRootSetup(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
