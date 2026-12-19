package guardhooks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeInventoryManifest(t *testing.T, dir, id, version string) []byte {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	detector := []byte(`{"detectors":[{"rule_id":"marker","rule_version":"1","category":"secret","pattern":"fixture"}]}`)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "detector.json"), detector, 0o600))
	data, err := json.Marshal(PackManifest{
		SchemaVersion: GuardPackManifestVersion, RuntimeAPI: RuntimeVersion, PackID: id, PackVersion: version,
		Files: []PackFile{{Path: "detector.json", SHA256: sha256Sum(detector)}},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o600))
	return data
}

func TestInspectInstalledPacksSelectsExactLocations(t *testing.T) {
	root := t.TempDir()
	flat := filepath.Join(root, "alpha")
	versions := filepath.Join(flat, "versions")
	writeInventoryManifest(t, flat, "alpha", "1")
	require.NoError(t, os.MkdirAll(filepath.Join(versions, "1"), 0o700))
	writeInventoryManifest(t, filepath.Join(versions, "2"), "alpha", "2")
	writeInventoryManifest(t, filepath.Join(versions, "3"), "alpha", "4")
	writeInventoryManifest(t, filepath.Join(root, "beta", "versions", "1"), "gamma", "1")
	writeInventoryManifest(t, filepath.Join(root, "flat"), "flat", "1")

	checkInventory(t, root, map[string]inventoryRow{
		"alpha/versions/1": {diagnostic: "manifest.json not found"},
		"alpha/versions/2": {id: "alpha", version: "2"},
		"alpha/versions/3": {diagnostic: "manifest pack_version does not match the directory"},
		"beta/versions/1":  {diagnostic: "manifest pack_id does not match the directory"},
		"flat":             {id: "flat", version: "1"},
	})
}

func TestInspectInstalledPacksReportsBrokenEntries(t *testing.T) {
	root := t.TempDir()
	versions := filepath.Join(root, "alpha", "versions")
	require.NoError(t, os.MkdirAll(filepath.Join(versions, " bad"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(versions, "1"), []byte("not a directory"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(root, "core.guardrails"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "unreadable", "manifest.json"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(root, "invalid"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "invalid", "manifest.json"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "README"), []byte("not a pack"), 0o600))

	checkInventory(t, root, map[string]inventoryRow{
		"alpha/versions/ bad": {diagnostic: "invalid guard pack version directory"},
		"alpha/versions/1":    {diagnostic: "version directory is not readable"},
		"core.guardrails":     {diagnostic: "invalid guard pack ID"},
		"unreadable":          {diagnostic: "manifest.json is not readable"},
		"invalid":             {diagnostic: "manifest is not loadable:"},
	})
}

func TestInspectInstalledPacksDoesNotFollowLinkedPackDirectory(t *testing.T) {
	root := t.TempDir()
	target := t.TempDir()
	writeInventoryManifest(t, target, "alpha", "1")
	require.NoError(t, os.Symlink(target, filepath.Join(root, "alpha")))
	checkInventory(t, root, map[string]inventoryRow{
		"alpha": {diagnostic: "pack directory is not readable"},
	})
}

type inventoryRow struct{ id, version, diagnostic string }

func checkInventory(t *testing.T, root string, want map[string]inventoryRow) {
	t.Helper()
	seen := make(map[string]bool)
	err := InspectInstalledPacks(root, nil, func(dir string, manifest PackManifest, err error) {
		require.NotContains(t, seen, dir, "duplicate inventory row")
		seen[dir] = true
		row, ok := want[dir]
		require.True(t, ok, "unexpected inventory row %q", dir)
		require.Equal(t, row.id, manifest.PackID, dir)
		require.Equal(t, row.version, manifest.PackVersion, dir)
		if row.diagnostic == "" {
			require.NoError(t, err, dir)
		} else {
			require.ErrorContains(t, err, row.diagnostic, dir)
		}
	})
	require.NoError(t, err)
	require.Len(t, seen, len(want))
}

func TestInspectInstalledPacksRejectsInvalidRoot(t *testing.T) {
	root := t.TempDir()
	visit := func(dir string, _ PackManifest, _ error) { t.Fatalf("unexpected inventory row %q", dir) }
	require.ErrorIs(t, InspectInstalledPacks("", nil, visit), os.ErrInvalid)
	require.ErrorIs(t, InspectInstalledPacks(root, nil, nil), os.ErrInvalid)
	require.ErrorIs(t, InspectInstalledPacks(filepath.Join(root, "missing"), nil, visit), os.ErrNotExist)
}

func TestInspectInstalledPacksRejectsExcessRootEntriesBeforeVisiting(t *testing.T) {
	root := t.TempDir()
	writeInventoryManifest(t, filepath.Join(root, "alpha"), "alpha", "1")
	for n := range 256 {
		require.NoError(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("stray-%d", n)), nil, 0o600))
	}
	visit := func(dir string, _ PackManifest, _ error) { t.Fatalf("returned partial inventory at %q", dir) }
	require.ErrorIs(t, InspectInstalledPacks(root, nil, visit), ErrPackInventoryLimit)
}

func TestDurablePackSourcesRejectsAmbiguousOrStaleSelection(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "alpha")
	data := writeInventoryManifest(t, dir, "alpha", "1")
	sources, err := DurablePackSources(root, "alpha@1,alpha@1", nil)
	require.NoError(t, err)
	require.Equal(t, []PackSource{{Root: dir, Manifest: data}}, sources)

	for _, tc := range []struct{ identity, diagnostic string }{
		{"alpha", "malformed durable guard pack identity"},
		{"alpha@1,alpha@2", `conflicting versions for durable pack "alpha"`},
		{"alpha@2", "durable pack alpha@2 not found on disk (manifest declares alpha@1)"},
	} {
		t.Run(tc.identity, func(t *testing.T) {
			sources, err := DurablePackSources(root, tc.identity, nil)
			require.ErrorContains(t, err, tc.diagnostic)
			require.Nil(t, sources)
		})
	}
}
