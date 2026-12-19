package handlers_test

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
)

const guardPackManifestFixturePath = "packs/alpha/manifest.json"

func TestGuardPacksManifestReadBoundary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*os.Root) error
		want   int
	}{
		{"symlink outside pack root", linkGuardPackManifest, http.StatusConflict},
		{"missing", func(root *os.Root) error { return root.Remove(guardPackManifestFixturePath) }, http.StatusNotFound},
		{"oversize", padGuardPackManifest, http.StatusConflict},
		{"directory", replaceGuardPackManifestWithDir, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			packRoot := filepath.Join(dir, "packs")
			writeGuardPackFixture(t, packRoot, "alpha", "1", gpDetect)
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := root.Close(); err != nil {
					t.Error(err)
				}
			})
			if err := tc.change(root); err != nil {
				t.Fatal(err)
			}
			assertGuardPackManifestRejected(t, packRoot, tc.want)
		})
	}
}

func linkGuardPackManifest(root *os.Root) error {
	if err := root.Rename(guardPackManifestFixturePath, "manifest.json"); err != nil {
		return err
	}
	return root.Symlink(filepath.Join("..", "..", "manifest.json"), guardPackManifestFixturePath)
}

func padGuardPackManifest(root *os.Root) error {
	data, err := root.ReadFile(guardPackManifestFixturePath)
	if err != nil {
		return err
	}
	// Trailing whitespace keeps the JSON valid while crossing the byte limit.
	padding := bytes.Repeat([]byte(" "), guardhooks.MaxPackManifestBytes+1-len(data))
	return root.WriteFile(guardPackManifestFixturePath, append(data, padding...), 0o600)
}

func replaceGuardPackManifestWithDir(root *os.Root) error {
	if err := root.Remove(guardPackManifestFixturePath); err != nil {
		return err
	}
	return root.Mkdir(guardPackManifestFixturePath, 0o700)
}

func assertGuardPackManifestRejected(t *testing.T, packRoot string, want int) {
	t.Helper()
	router, lifecycle, store := pinRouter(t, packRoot)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	row := readGuardPackIdentityRow(t, router, cookie)
	if row.Dir != "alpha" || row.PackID != "" || row.PackVersion != "" || row.Error == "" {
		t.Errorf("inventory row = %+v, want alpha with an error and no selectable identity", row)
	}

	const body = `{"pack_id":"alpha","version":"1"}`
	for _, path := range []string{gpValidatePath, gpActivatePath} {
		t.Run(path, func(t *testing.T) {
			w := guardPackRequest(t, router, http.MethodPost, path, cookie, body)
			if w.Code != want {
				t.Errorf("POST %s = %d, want %d (body: %s)", path, w.Code, want, w.Body.String())
			}
			pinAssertUnchanged(t, router, lifecycle, store, cookie)
		})
	}
}
