package guardhooks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const packVersionsDir = "versions"

// Older durable versions can contain path separators. They are opaque
// manifest values and can only select a flat pack.
func packVersionDirectory(version string) bool {
	return ValidDurablePackVersion(version) && len(version) <= 255 &&
		filepath.IsLocal(version) && version != "." &&
		!strings.ContainsAny(version, "/\\:") && strings.TrimSpace(version) == version
}

// Open one real directory at a time. An entry lost after Lstat is a
// changed installation, never a reason to fall back to another manifest.
func openPackChild(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("guard pack: expected a directory, not a link or file")
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, errors.New("guard pack: cannot open directory")
	}
	pinned, err := dir.Stat(".")
	if err != nil || !os.SameFile(info, pinned) {
		_ = dir.Close()
		return nil, errors.New("guard pack: directory changed during lookup")
	}
	return dir, nil
}

func openPackVersion(pack *os.Root, version string) (*os.Root, error) {
	versions, err := openPackChild(pack, packVersionsDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = versions.Close() }()
	return openPackChild(versions, version)
}

func openInstalledPack(root, id string) (*os.Root, error) {
	base, err := os.OpenRoot(filepath.Clean(root))
	if err != nil {
		return nil, err
	}
	defer func() { _ = base.Close() }()
	return openPackChild(base, id)
}

// Detector verification opens the directory again after manifest decoding.
// A version directory may have been replaced by a link in the meantime.
func openPackVerificationRoot(root string, manifest PackManifest) (*os.Root, error) {
	versions := filepath.Dir(root)
	dir := filepath.Dir(versions)
	if filepath.Base(versions) != packVersionsDir || filepath.Base(dir) != manifest.PackID ||
		filepath.Base(root) != manifest.PackVersion {
		return openPackRoot(root)
	}
	if !ValidDurablePackID(manifest.PackID) || !packVersionDirectory(manifest.PackVersion) {
		return nil, os.ErrInvalid
	}
	pack, err := openInstalledPack(filepath.Dir(dir), manifest.PackID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = pack.Close() }()
	return openPackVersion(pack, manifest.PackVersion)
}

func readLocatedManifest(dir *os.Root) (PackSource, error) {
	name, err := resolvePackFile(dir, "manifest.json", "guard pack manifest: read manifest.json")
	if err != nil {
		return PackSource{}, err
	}
	data, err := readPackManifestAt(dir, name)
	if err != nil {
		return PackSource{}, err
	}
	return PackSource{Root: dir.Name(), Manifest: data}, nil
}

// ReadInstalledPack prefers id/versions/version over id when an exact
// directory exists. A true second result identifies this exact location.
// Callers must verify the manifest and its identity.
func ReadInstalledPack(root, id, version string) (PackSource, bool, error) {
	if root == "" || !ValidDurablePackID(id) || !ValidDurablePackVersion(version) {
		return PackSource{}, false, os.ErrInvalid
	}
	pack, err := openInstalledPack(root, id)
	if err != nil {
		return PackSource{}, false, err
	}
	defer func() { _ = pack.Close() }()
	if packVersionDirectory(version) {
		selected, err := openPackVersion(pack, version)
		if err == nil {
			defer func() { _ = selected.Close() }()
			source, readErr := readLocatedManifest(selected)
			return source, true, readErr
		}
		if !errors.Is(err, os.ErrNotExist) {
			return PackSource{}, false, err
		}
	}
	source, readErr := readLocatedManifest(pack)
	return source, false, readErr
}

// DurablePackSources restores the exact id@version selection used by
// gateway replicas and the admin status check. Detector loading follows.
func DurablePackSources(root, identity string, verifier SignatureVerifier) ([]PackSource, error) {
	var sources []PackSource
	seen := make(map[string]string)
	for _, part := range strings.Split(identity, ",") {
		id, version, ok := strings.Cut(part, "@")
		if !ok || !ValidDurablePackID(id) || !ValidDurablePackVersion(version) {
			return nil, fmt.Errorf("malformed durable guard pack identity %q", part)
		}
		if prev, duplicate := seen[id]; duplicate {
			if prev != version {
				return nil, fmt.Errorf("conflicting versions for durable pack %q", id)
			}
			continue
		}
		seen[id] = version
		source, err := readDurablePack(root, id, version, verifier)
		if err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, nil
}

func readDurablePack(root, id, version string, verifier SignatureVerifier) (PackSource, error) {
	source, _, err := ReadInstalledPack(root, id, version)
	if err != nil {
		return PackSource{}, fmt.Errorf("read manifest for durable pack %q: %w", id, err)
	}
	decoded, err := DecodePackManifestWithVerifier(source.Manifest, verifier)
	if err != nil {
		return PackSource{}, fmt.Errorf("decode manifest for durable pack %q: %w", id, err)
	}
	if decoded.PackID != id || decoded.PackVersion != version {
		return PackSource{}, fmt.Errorf("durable pack %s@%s not found on disk (manifest declares %s@%s)", id, version, decoded.PackID, decoded.PackVersion)
	}
	return source, nil
}
