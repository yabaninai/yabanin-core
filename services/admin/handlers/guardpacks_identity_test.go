package handlers_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
)

func TestGuardPacksRejectAmbiguousDurableIdentity(t *testing.T) {
	for _, tc := range []struct{ name, id, version string }{
		{"root separator", "/", "1"},
		{"at in ID", "alpha@beta", "1"},
		{"comma in ID", "alpha,beta", "1"},
		{"reserved ID", "core.guardrails", "1"},
		{"comma in version", "alpha", "1,2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
			// The root separator can be requested but cannot be a child directory.
			if tc.id != "/" {
				writeGuardPackIdentityFixture(t, root, tc.id, tc.version)
				t.Run("list", func(t *testing.T) {
					router := guardPackRouter(t, &guardCASStub{}, root)
					row := readGuardPackIdentityRow(t, router, cookie)
					if row.Dir != tc.id || row.PackID != "" || row.PackVersion != "" || row.Error == "" {
						t.Errorf("inventory row = %+v, want an error and no selectable identity for %q", row, tc.id)
					}
				})
			}

			body := fmt.Sprintf(`{"pack_id":%q,"version":%q}`, tc.id, tc.version)
			for _, action := range []struct{ name, path string }{
				{"validate", gpValidatePath},
				{"activate", gpActivatePath},
			} {
				t.Run(action.name, func(t *testing.T) {
					router, lifecycle, store := pinRouter(t, root)
					w := guardPackRequest(t, router, http.MethodPost, action.path, cookie, body)
					if w.Code != http.StatusBadRequest {
						t.Errorf("%s %s = %d, want 400 (body: %s)", action.path, body, w.Code, w.Body.String())
					}
					pinAssertUnchanged(t, router, lifecycle, store, cookie)
				})
			}
		})
	}
}

func TestGuardPacksAllowAtInDurableVersion(t *testing.T) {
	root := t.TempDir()
	writeGuardPackFixture(t, root, "alpha", "1@build", gpDetect)
	router, lifecycle, store := pinRouter(t, root)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	row := readGuardPackIdentityRow(t, router, cookie)
	want := guardPackIdentityRow{Dir: "alpha", PackID: "alpha", PackVersion: "1@build"}
	if row != want {
		t.Errorf("inventory row = %+v, want %+v", row, want)
	}

	const body = `{"pack_id":"alpha","version":"1@build"}`
	if w := guardPackRequest(t, router, http.MethodPost, gpValidatePath, cookie, body); w.Code != http.StatusOK {
		t.Errorf("validate = %d, want 200 (body: %s)", w.Code, w.Body.String())
	}
	pinAssertUnchanged(t, router, lifecycle, store, cookie)
	if w := guardPackRequest(t, router, http.MethodPost, gpActivatePath, cookie, body); w.Code != http.StatusOK {
		t.Fatalf("activate = %d, want 200 (body: %s)", w.Code, w.Body.String())
	}
	if current, previous := store.snapshot(); current != "alpha@1@build" || previous != "core" || store.writes != 1 {
		t.Errorf("durable state = %q/%q after %d writes, want alpha@1@build/core after one write", current, previous, store.writes)
	}
}

type guardPackIdentityRow struct {
	Dir         string `json:"dir"`
	PackID      string `json:"pack_id"`
	PackVersion string `json:"pack_version"`
	Error       string `json:"error"`
}

func readGuardPackIdentityRow(t *testing.T, router http.Handler, cookie string) guardPackIdentityRow {
	t.Helper()
	w := guardPackRequest(t, router, http.MethodGet, gpListPath, cookie, "")
	var list struct {
		Packs []guardPackIdentityRow `json:"packs"`
	}
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d, want 200 (body: %s)", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Packs) != 1 {
		t.Fatalf("inventory = %+v, want one pack directory", list.Packs)
	}
	return list.Packs[0]
}

func writeGuardPackIdentityFixture(t *testing.T, dir, id, version string) {
	t.Helper()
	// Keep the detector rule and its checksum independent of the invalid pack ID.
	writeGuardPackFixture(t, dir, "alpha", version, gpDetect)
	if id == "alpha" {
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	const path = "alpha/manifest.json"
	data, err := root.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var manifest guardhooks.PackManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.PackID = id
	data, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := root.Rename("alpha", id); err != nil {
		t.Fatal(err)
	}
}
