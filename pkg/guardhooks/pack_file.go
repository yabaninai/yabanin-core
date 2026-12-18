package guardhooks

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ErrPackManifestTooLarge reports a manifest exceeding MaxPackManifestBytes.
var ErrPackManifestTooLarge = fmt.Errorf("guard pack manifest exceeds %d-byte limit", MaxPackManifestBytes)

// ReadPackManifest reads the exact manifest.json bytes under a pack directory.
// It preserves os.ErrNotExist and leaves decoding and signature policy to the caller.
func ReadPackManifest(root string) ([]byte, error) {
	if root == "" {
		return nil, fmt.Errorf("guard pack manifest: empty pack root: %w", os.ErrInvalid)
	}
	dir, err := openPackRoot(root)
	if err != nil {
		return nil, fmt.Errorf("guard pack manifest: resolve root: %w", err)
	}
	defer func() { _ = dir.Close() }()
	rel, err := resolvePackFile(dir, "manifest.json", "guard pack manifest: read manifest.json")
	if err != nil {
		return nil, err
	}
	return readPackManifestAt(dir, rel)
}

func readPackManifestAt(dir *os.Root, name string) ([]byte, error) {
	data, err := readPackFile(dir, name, "guard pack manifest", name, MaxPackManifestBytes)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxPackManifestBytes {
		return nil, ErrPackManifestTooLarge
	}
	return data, nil
}

// LoadDetectorPackPreview opens a local manifest and its detector relative to
// one pinned directory. A supplied verifier requires a signed manifest.
func LoadDetectorPackPreview(path string, verifier SignatureVerifier) (VerifiedPack, []VersionedDetector, error) {
	// Cleaning the parent would bypass symlinks followed by "..".
	parent, name := filepath.Split(path)
	if name == "" {
		return VerifiedPack{}, nil, errors.New("guard pack preview: missing manifest filename")
	}
	if parent == "" {
		parent = "."
	}
	dir, err := os.OpenRoot(parent)
	if err != nil {
		return VerifiedPack{}, nil, fmt.Errorf("guard pack preview: open root: %w", err)
	}
	defer func() { _ = dir.Close() }()
	raw, err := readPackManifestAt(dir, name)
	if err != nil {
		return VerifiedPack{}, nil, err
	}
	manifest, err := decodeDetectorManifest(raw, verifier)
	if err != nil {
		return VerifiedPack{}, nil, err
	}
	if verifier != nil && manifest.Signature == nil {
		return VerifiedPack{}, nil, errors.New("guard pack preview: signature required")
	}
	if err := validateVerificationManifest(manifest); err != nil {
		return VerifiedPack{}, nil, err
	}
	return previewDetectorPackAt(dir, manifest)
}

func previewDetectorPackAt(dir *os.Root, manifest PackManifest) (VerifiedPack, []VersionedDetector, error) {
	// Only unsigned previews historically accept absolute in-pack detector links.
	var data []byte
	var err error
	if manifest.Signature == nil {
		data, err = loadVerifiedDetectorFileAt(dir, manifest)
	} else {
		data, err = readVerifiedDetector(dir, "detector.json", manifest)
	}
	if err != nil {
		return VerifiedPack{}, nil, err
	}
	return compileVerifiedDetectorPack(manifest, data)
}

func openPackRoot(path string) (*os.Root, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	return os.OpenRoot(abs)
}

func resolvePackFile(root *os.Root, name, label string) (string, error) {
	local := filepath.FromSlash(name)
	if _, err := root.Stat(local); err == nil {
		return local, nil
	}

	// os.Root rejects absolute symlinks. Resolve those only while the name
	// still denotes this directory, and always open through the same handle.
	base, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	realPath, err := filepath.EvalSymlinks(filepath.Join(base, local))
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	rel, err := filepath.Rel(base, realPath)
	if err != nil || !filepath.IsLocal(rel) || !samePackRoot(root, base) {
		return "", fmt.Errorf("%s escapes pack root", label)
	}
	return rel, nil
}

func samePackRoot(root *os.Root, base string) bool {
	pinned, pinnedErr := root.Stat(".")
	current, currentErr := os.Stat(base)
	return pinnedErr == nil && currentErr == nil && os.SameFile(pinned, current)
}

func readPackFile(root *os.Root, name, scope, label string, limit int64) ([]byte, error) {
	handle, err := openPackFile(root, name)
	if err != nil {
		return nil, fmt.Errorf("%s: read %s: %w", scope, label, err)
	}
	data, readErr := readRegularPackFile(handle, limit)
	closeErr := handle.Close()
	if readErr != nil {
		return nil, fmt.Errorf("%s: read %s: %w", scope, label, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("%s: close %s: %w", scope, label, closeErr)
	}
	return data, nil
}

func readRegularPackFile(handle *os.File, limit int64) ([]byte, error) {
	if err := requireRegularPackFile(handle.Stat()); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(handle, limit+1))
}

func requireRegularPackFile(info os.FileInfo, err error) error {
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	return nil
}
