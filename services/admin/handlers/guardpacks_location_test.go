package handlers_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
)

func installAlphaVersion(t *testing.T, root, version, pattern string) string {
	t.Helper()
	src := t.TempDir()
	writeGuardPackFixture(t, src, "alpha", version, pattern)
	hash := pinManifestHash(t, src)
	versions := filepath.Join(root, "alpha", "versions")
	require.NoError(t, os.MkdirAll(versions, 0o700))
	require.NoError(t, os.Rename(filepath.Join(src, "alpha"), filepath.Join(versions, version)))
	return hash
}

func TestGuardPackLocationSelection(t *testing.T) {
	root := t.TempDir()
	writeGuardPackFixture(t, root, "alpha", "1", "FIRST_MARKER")
	installAlphaVersion(t, root, "3", "THIRD_MARKER")
	hash := installAlphaVersion(t, root, "2@beta", "NEXT_MARKER")
	router, lifecycle, store := pinRouter(t, root)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	list := guardPackRequest(t, router, http.MethodGet, gpListPath, cookie, "")
	require.Equal(t, http.StatusOK, list.Code)
	var inventory struct {
		Packs []guardPackIdentityRow `json:"packs"`
	}
	require.NoError(t, json.Unmarshal(list.Body.Bytes(), &inventory))
	require.Equal(t, []guardPackIdentityRow{
		{Dir: "alpha", PackID: "alpha", PackVersion: "1"},
		{Dir: "alpha/versions/2@beta", PackID: "alpha", PackVersion: "2@beta"},
		{Dir: "alpha/versions/3", PackID: "alpha", PackVersion: "3"},
	}, inventory.Packs)

	flat := guardPackRequest(t, router, http.MethodPost, gpValidatePath, cookie, `{"pack_id":"alpha","version":"1"}`)
	require.Equal(t, http.StatusOK, flat.Code)
	var original weightedPackPreview
	require.NoError(t, json.Unmarshal(flat.Body.Bytes(), &original))
	require.Equal(t, pinManifestHash(t, root), original.ManifestSHA256)

	const body = `{"pack_id":"alpha","version":"2@beta"}`
	validate := guardPackRequest(t, router, http.MethodPost, gpValidatePath, cookie, body)
	require.Equal(t, http.StatusOK, validate.Code)
	var preview weightedPackPreview
	require.NoError(t, json.Unmarshal(validate.Body.Bytes(), &preview))
	require.Equal(t, hash, preview.ManifestSHA256)
	require.Equal(t, "2@beta", preview.PackVersion)
	const sample = `{"pack_id":"alpha","version":"2@beta","sample":"FIRST_MARKER NEXT_MARKER THIRD_MARKER"}`
	simulate := guardPackRequest(t, router, http.MethodPost, gpSimulatePath, cookie, sample)
	require.Equal(t, http.StatusOK, simulate.Code)
	var result weightedPackPreview
	require.NoError(t, json.Unmarshal(simulate.Body.Bytes(), &result))
	require.Equal(t, hash, result.ManifestSHA256)
	require.Len(t, result.Findings, 1)
	require.Equal(t, "alpha:alpha", result.Findings[0].Detector)
	require.Equal(t, 13, result.Findings[0].Start)
	require.Equal(t, 24, result.Findings[0].End)
	pinAssertUnchanged(t, router, lifecycle, store, cookie)

	activation := fmt.Sprintf(`{"pack_id":"alpha","version":"2@beta","expected_manifest_sha256":%q}`, hash)
	w := guardPackRequest(t, router, http.MethodPost, gpActivatePath, cookie, activation)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, 1, store.writes)
	_, _, err := lifecycle.ActiveHook().Apply("NEXT_MARKER")
	require.ErrorIs(t, err, guardhooks.ErrDenied)
	_, _, err = lifecycle.ActiveHook().Apply("FIRST_MARKER THIRD_MARKER")
	require.NoError(t, err)
	state := policystore.GuardPackState{ActiveVersion: "alpha@2@beta", PreviousVersion: "core"}
	assertRevisionStatus(t, router, cookie, state, true)
	require.NoError(t, os.Remove(filepath.Join(root, "alpha", "versions", "2@beta", "detector.json")))
	assertRevisionStatus(t, router, cookie, state, false)
}

func TestGuardPackLocationVersionOnlyInventory(t *testing.T) {
	root := t.TempDir()
	installAlphaVersion(t, root, "2", "NEXT_MARKER")
	router := guardPackRouter(t, &guardCASStub{}, root)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	require.Equal(t, guardPackIdentityRow{Dir: "alpha/versions/2", PackID: "alpha", PackVersion: "2"},
		readGuardPackIdentityRow(t, router, cookie))
}

func TestGuardPackLocationBrokenVersionNeverFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"missing manifest", http.StatusConflict},
		{"malformed manifest", http.StatusConflict},
		{"different version", http.StatusConflict},
		{"different ID", http.StatusConflict},
		{"file", http.StatusConflict},
		{"symlink", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeGuardPackFixture(t, root, "alpha", "1", "FLAT_MARKER")
			brokenAlphaVersion(t, root, tc.name)
			router, lifecycle, store := pinRouter(t, root)
			cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
			row := readGuardPackIdentityRow(t, router, cookie)
			require.Equal(t, "alpha/versions/1", row.Dir)
			require.Empty(t, row.PackID)
			require.Empty(t, row.PackVersion)
			require.NotEmpty(t, row.Error)
			const body = `{"pack_id":"alpha","version":"1"}`
			for _, path := range []string{gpValidatePath, gpSimulatePath, gpActivatePath} {
				w := guardPackRequest(t, router, http.MethodPost, path, cookie, body)
				require.Equal(t, tc.status, w.Code, "%s: %s", path, w.Body)
			}
			pinAssertUnchanged(t, router, lifecycle, store, cookie)
		})
	}
}

func brokenAlphaVersion(t *testing.T, root, condition string) {
	t.Helper()
	dir := filepath.Join(root, "alpha", "versions")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, "1")
	switch condition {
	case "missing manifest":
		require.NoError(t, os.Mkdir(path, 0o700))
	case "malformed manifest":
		require.NoError(t, os.Mkdir(path, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(path, "manifest.json"), []byte("{"), 0o600))
	case "different version":
		installAlphaVersion(t, root, "2", "OTHER_MARKER")
		require.NoError(t, os.Rename(filepath.Join(dir, "2"), path))
	case "different ID":
		src := t.TempDir()
		writeGuardPackFixture(t, src, "beta", "1", "OTHER_MARKER")
		require.NoError(t, os.Rename(filepath.Join(src, "beta"), path))
	case "file":
		require.NoError(t, os.WriteFile(path, []byte("bad"), 0o600))
	case "symlink":
		require.NoError(t, os.Symlink("..", path))
	default:
		t.Fatalf("unknown fixture %q", condition)
	}
}

func TestGuardPackLocationNoPartialInventory(t *testing.T) {
	root := t.TempDir()
	writeGuardPackFixture(t, root, "alpha", "1", "FLAT_MARKER")
	for n := range 256 {
		require.NoError(t, os.Mkdir(filepath.Join(root, fmt.Sprint(n)), 0o700))
	}
	router := guardPackRouter(t, &guardCASStub{}, root)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	w := guardPackRequest(t, router, http.MethodGet, gpListPath, cookie, "")
	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Contains(t, w.Body.String(), "inventory exceeds")
	require.NotContains(t, w.Body.String(), `"packs"`)
}
