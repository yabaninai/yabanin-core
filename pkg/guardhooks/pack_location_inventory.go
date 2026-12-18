package guardhooks

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
)

// Limit root entries and combined version entries separately, including stray files.
const packInventoryLimit = 256

// ErrPackInventoryLimit rejects a partial view of an oversized installation.
var ErrPackInventoryLimit = fmt.Errorf("guard pack inventory exceeds %d pack root entries or %d version entries", packInventoryLimit, packInventoryLimit)

type packInventory struct {
	remaining int
	verifier  SignatureVerifier
	visit     func(string, PackManifest, error)
}

// InspectInstalledPacks visits the selectable manifests and broken locations
// under root. A returned error invalidates the entire inventory.
func InspectInstalledPacks(root string, verifier SignatureVerifier, visit func(dir string, manifest PackManifest, err error)) error {
	if root == "" || visit == nil {
		return os.ErrInvalid
	}
	base, err := os.OpenRoot(filepath.Clean(root))
	if err != nil {
		return err
	}
	defer func() { _ = base.Close() }()
	entries, err := packEntries(base, packInventoryLimit)
	if err != nil {
		return err
	}
	inventory := packInventory{remaining: packInventoryLimit, verifier: verifier, visit: visit}
	for _, entry := range entries {
		if !entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		if err := inventory.inspect(base, entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

func packEntries(root *os.Root, limit int) ([]os.DirEntry, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > limit {
		return nil, ErrPackInventoryLimit
	}
	return entries, nil
}

func (i *packInventory) inspect(base *os.Root, id string) error {
	if !ValidDurablePackID(id) {
		i.visit(id, PackManifest{}, errors.New("invalid guard pack ID"))
		return nil
	}
	pack, err := openPackChild(base, id)
	if err != nil {
		i.visit(id, PackManifest{}, errors.New("pack directory is not readable"))
		return nil
	}
	defer func() { _ = pack.Close() }()
	versions, err := openPackChild(pack, packVersionsDir)
	if errors.Is(err, os.ErrNotExist) {
		i.inspectFlat(pack, id, nil)
		return nil
	}
	if err != nil {
		i.inspectBrokenVersions(pack, id)
		return nil
	}
	defer func() { _ = versions.Close() }()
	entries, err := packEntries(versions, i.remaining)
	if err != nil {
		return err
	}
	i.remaining -= len(entries)
	i.inspectFlat(pack, id, entries)
	for _, entry := range entries {
		i.inspectVersion(versions, id, entry.Name())
	}
	return nil
}

func (i *packInventory) inspectBrokenVersions(pack *os.Root, id string) {
	// Only an opaque flat version can be selected without consulting versions/.
	if manifest, err := i.read(pack, id); err == nil && !packVersionDirectory(manifest.PackVersion) {
		i.visit(id, manifest, nil)
	}
	i.visit(id+"/"+packVersionsDir, PackManifest{}, errors.New("versions directory is not readable"))
}

func (i *packInventory) inspectFlat(pack *os.Root, id string, entries []os.DirEntry) {
	if len(entries) != 0 {
		if _, err := pack.Lstat("manifest.json"); errors.Is(err, os.ErrNotExist) {
			return
		}
	}
	manifest, err := i.read(pack, id)
	// An exact directory takes precedence even when its manifest is broken.
	if err == nil && packVersionDirectory(manifest.PackVersion) &&
		slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return entry.Name() == manifest.PackVersion }) {
		return
	}
	i.visit(id, manifest, err)
}

func (i *packInventory) inspectVersion(versions *os.Root, id, version string) {
	dir := id + "/" + packVersionsDir + "/" + version
	if !packVersionDirectory(version) {
		i.visit(dir, PackManifest{}, errors.New("invalid guard pack version directory"))
		return
	}
	selected, err := openPackChild(versions, version)
	if err != nil {
		i.visit(dir, PackManifest{}, errors.New("version directory is not readable"))
		return
	}
	defer func() { _ = selected.Close() }()
	manifest, err := i.read(selected, id)
	if err == nil && manifest.PackVersion != version {
		i.visit(dir, PackManifest{}, errors.New("manifest pack_version does not match the directory"))
		return
	}
	i.visit(dir, manifest, err)
}

func (i *packInventory) read(dir *os.Root, id string) (PackManifest, error) {
	source, err := readLocatedManifest(dir)
	if errors.Is(err, os.ErrNotExist) {
		return PackManifest{}, errors.New("manifest.json not found")
	}
	if err != nil {
		return PackManifest{}, errors.New("manifest.json is not readable")
	}
	manifest, err := DecodePackManifestWithVerifier(source.Manifest, i.verifier)
	if err != nil {
		return PackManifest{}, fmt.Errorf("manifest is not loadable: %w", err)
	}
	if manifest.PackID != id {
		return PackManifest{}, errors.New("manifest pack_id does not match the directory")
	}
	return manifest, nil
}
