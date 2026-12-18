package guardhooks

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInstalledPackLegacyVersionIsNeverAPath(t *testing.T) {
	signer := newSigningFixture(t)
	verifier := testVerifier(t, signer)
	for _, version := range []string{".", "..", "../../outside", "/absolute", "a/b", `..\outside`, "c:local", " 1@next", strings.Repeat("v", 256)} {
		t.Run(fmt.Sprintf("%q", version), func(t *testing.T) {
			root := t.TempDir()
			pack := filepath.Join(root, "alpha")
			dir, manifest := writeSignedPack(t, signer, "alpha", version, testSignKeyID)
			require.NoError(t, os.Rename(dir, pack))
			require.NoError(t, os.WriteFile(filepath.Join(pack, "manifest.json"), manifest, 0o600))
			// Any attempt to look inside versions would fail.
			require.NoError(t, os.Symlink("missing", filepath.Join(pack, "versions")))
			rows := map[string]string{}
			err := InspectInstalledPacks(root, verifier, func(dir string, manifest PackManifest, err error) {
				if dir == "alpha/versions" {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				rows[dir] = manifest.PackVersion
			})
			require.NoError(t, err)
			require.Equal(t, map[string]string{"alpha": version, "alpha/versions": ""}, rows)
			sources, err := DurablePackSources(root, "alpha@"+version, verifier)
			require.NoError(t, err)
			require.Equal(t, []PackSource{{Root: pack, Manifest: manifest}}, sources)
		})
	}
}

func TestInstalledPackRejectsLinkedVersionBeforeAndAfterSelection(t *testing.T) {
	for _, component := range []string{"alpha", "alpha/versions", "alpha/versions/2@beta"} {
		t.Run(component, func(t *testing.T) {
			root := t.TempDir()
			signer := newSigningFixture(t)
			verifier := testVerifier(t, signer)
			dir, data := writeSignedPack(t, signer, "alpha", "2@beta", testSignKeyID)
			versions := filepath.Join(root, "alpha", "versions")
			require.NoError(t, os.MkdirAll(versions, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0o600))
			require.NoError(t, os.Rename(dir, filepath.Join(versions, "2@beta")))
			_, err := DurablePackSources(root, "alpha@2@beta", nil)
			require.ErrorContains(t, err, "signature")
			sources, err := DurablePackSources(root, "alpha@2@beta", verifier)
			require.NoError(t, err)
			require.Len(t, sources, 1)
			_, err = LoadPackHookWithVerifier(ModeDeny, verifier, sources)
			require.NoError(t, err)
			link := filepath.Join(root, component)
			require.NoError(t, os.Rename(link, link+"-saved"))
			require.NoError(t, os.Symlink(filepath.Base(link)+"-saved", link))

			_, err = DurablePackSources(root, "alpha@2@beta", verifier)
			require.ErrorContains(t, err, "expected a directory")
			_, err = LoadPackHookWithVerifier(ModeDeny, verifier, sources)
			require.ErrorContains(t, err, "expected a directory")
		})
	}
}

func TestInstalledPackInventoryBoundsTotalVersions(t *testing.T) {
	root := t.TempDir()
	for index := range packInventoryLimit {
		name := fmt.Sprintf("%d", index)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "alpha", "versions", name), 0o700))
	}
	var dirs []string
	visit := func(dir string, _ PackManifest, err error) {
		require.ErrorContains(t, err, "manifest.json not found")
		dirs = append(dirs, dir)
	}
	require.NoError(t, InspectInstalledPacks(root, nil, visit))
	require.Len(t, dirs, packInventoryLimit)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "beta", "versions", "1"), 0o700))
	require.ErrorIs(t, InspectInstalledPacks(root, nil, visit), ErrPackInventoryLimit)
}
