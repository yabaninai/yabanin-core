package handlers_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/services/admin/handlers"
)

type pinStore struct {
	guardCASStub
	writes int
}

func (s *pinStore) CompareAndSwap(ctx context.Context, from, to string) error {
	s.writes++
	return s.guardCASStub.CompareAndSwap(ctx, from, to)
}

func pinRouter(t *testing.T, root string) (http.Handler, *guardhooks.PackLifecycle, *pinStore) {
	t.Helper()
	store := &pinStore{}
	lifecycle := guardhooks.NewPackLifecycle("core", guardhooks.ModeDeny, store)
	h := handlers.New(&stubStore{}, gpSecret, "localhost", nil)
	h.SetGuardPackHandlers(handlers.NewGuardPackHandlers(root, lifecycle, store, nil))
	return h.SetupRouter(), lifecycle, store
}

func pinManifestHash(t *testing.T, dir string) string {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	data, err := root.ReadFile("alpha/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func pinBody(hash string) string {
	return fmt.Sprintf(`{"pack_id":"alpha","version":"1","expected_manifest_sha256":%q}`, hash)
}

func TestGuardPackPinPreview(t *testing.T) {
	dir := t.TempDir()
	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	want := pinManifestHash(t, dir)
	router := guardPackRouter(t, &guardCASStub{}, dir)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	for _, tc := range []struct{ path, body string }{
		{gpValidatePath, `{"pack_id":"alpha","version":"1"}`},
		{gpSimulatePath, `{"pack_id":"alpha","version":"1","sample":"GPBLOCK_SECRET_TOKEN"}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := guardPackRequest(t, router, http.MethodPost, tc.path, cookie, tc.body)
			if w.Code != http.StatusOK {
				t.Fatalf("preview = %d: %s", w.Code, w.Body.String())
			}
			var response struct {
				Digest         string `json:"digest"`
				ManifestSHA256 string `json:"manifest_sha256"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.ManifestSHA256 != want || response.Digest == "" {
				t.Errorf("preview digest = %+v, want manifest %s and canonical digest", response, want)
			}
		})
	}
}

func pinAssertUnchanged(t *testing.T, router http.Handler, lifecycle *guardhooks.PackLifecycle, store *pinStore, cookie string) {
	t.Helper()
	if store.writes != 0 {
		t.Errorf("durable writes = %d, want zero", store.writes)
	}
	if current, previous := store.snapshot(); current != "" || previous != "" {
		t.Errorf("durable state = %q/%q", current, previous)
	}
	if _, _, err := lifecycle.ActiveHook().Apply("GPBLOCK_SECRET_TOKEN"); err != nil {
		t.Errorf("unactivated hook rejected probe: %v", err)
	}
	if _, _, err := lifecycle.ActiveHook().Apply("GPOTHER_SECRET_TOKEN"); err != nil {
		t.Errorf("replacement hook rejected probe: %v", err)
	}
	pinAssertNoPublication(t, router, cookie)
}

func pinAssertNoPublication(t *testing.T, router http.Handler, cookie string) {
	t.Helper()
	w := guardPackRequest(t, router, http.MethodGet, gpStatusPath, cookie, "")
	var status guardStatusBody
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || status.StagedVersion != "" {
		t.Errorf("staged state = %d %+v", w.Code, status)
	}
	audit := guardPackRequest(t, router, http.MethodGet, "/api/audit-logs?page=1&page_size=50", cookie, "")
	if audit.Code != http.StatusOK || strings.Contains(audit.Body.String(), `"action":"activate"`) {
		t.Errorf("unexpected activation audit: %d %s", audit.Code, audit.Body.String())
	}
}

func TestGuardPackPinActivation(t *testing.T) {
	for _, pinned := range []bool{true, false} {
		t.Run(fmt.Sprintf("pinned=%t", pinned), func(t *testing.T) {
			dir := t.TempDir()
			writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
			router, lifecycle, store := pinRouter(t, dir)
			cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
			pinAssertUnchanged(t, router, lifecycle, store, cookie)
			body := `{"pack_id":"alpha","version":"1"}`
			if pinned {
				body = pinBody(pinManifestHash(t, dir))
			}
			w := guardPackRequest(t, router, http.MethodPost, gpActivatePath, cookie, body)
			if w.Code != http.StatusOK {
				t.Fatalf("activate = %d: %s", w.Code, w.Body.String())
			}
			if current, _ := store.snapshot(); current != "alpha@1" || store.writes != 1 {
				t.Errorf("activation durable state = %q, writes %d", current, store.writes)
			}
			if _, _, err := lifecycle.ActiveHook().Apply("GPBLOCK_SECRET_TOKEN"); !errors.Is(err, guardhooks.ErrDenied) {
				t.Error("activated hook did not deny pack probe")
			}
		})
	}
}

func TestGuardPackPinStale(t *testing.T) {
	dir := t.TempDir()
	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	old := pinManifestHash(t, dir)
	writeGuardPackFixture(t, dir, "alpha", "1", "GPOTHER_[A-Z]+_TOKEN")
	if old == pinManifestHash(t, dir) {
		t.Fatal("replacement manifest did not change")
	}
	router, lifecycle, store := pinRouter(t, dir)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	w := guardPackRequest(t, router, http.MethodPost, gpActivatePath, cookie, pinBody(old))
	if w.Code != http.StatusConflict {
		t.Errorf("stale proof = %d, want 409: %s", w.Code, w.Body.String())
	}
	pinAssertUnchanged(t, router, lifecycle, store, cookie)
}

func TestGuardPackPinInvalid(t *testing.T) {
	dir := t.TempDir()
	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	router, lifecycle, store := pinRouter(t, dir)
	root := makeSessionCookie(t, "root@x.test", true, gpSecret)
	admin := makeSessionCookie(t, "admin@x.test", false, gpSecret)
	hash := pinManifestHash(t, dir)
	if w := guardPackRequest(t, router, http.MethodPost, gpActivatePath, admin, pinBody(hash)); w.Code != http.StatusForbidden {
		t.Errorf("non-root = %d, want 403", w.Code)
	}
	for name, body := range map[string]string{
		"malformed": pinBody("not-a-hash"),
		"uppercase": pinBody(strings.ToUpper(hash)),
		"empty":     pinBody(""),
		"null":      `{"pack_id":"alpha","version":"1","expected_manifest_sha256":null}`,
		"duplicate": fmt.Sprintf(`{"pack_id":"alpha","version":"1","expected_manifest_sha256":%q,"expected_manifest_sha256":%q}`, hash, hash),
		"trailing":  pinBody(hash) + ` {}`,
	} {
		t.Run(name, func(t *testing.T) {
			w := guardPackRequest(t, router, http.MethodPost, gpActivatePath, root, body)
			if w.Code != http.StatusBadRequest {
				t.Errorf("invalid proof = %d, want 400: %s", w.Code, w.Body.String())
			}
			pinAssertUnchanged(t, router, lifecycle, store, root)
		})
	}
}

type pausedPackStore struct {
	guardCASStub
	entered chan struct{}
	resume  chan struct{}
}

func (s *pausedPackStore) CompareAndSwap(ctx context.Context, from, to string) error {
	if to == "alpha@1" {
		close(s.entered)
		select {
		case <-s.resume:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.guardCASStub.CompareAndSwap(ctx, from, to)
}

func TestGuardPackPinConcurrentMutations(t *testing.T) {
	dir := t.TempDir()
	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	writeGuardPackFixture(t, dir, "beta", "2", "BETA_[0-9]+")
	store := &pausedPackStore{entered: make(chan struct{}), resume: make(chan struct{})}
	lifecycle := guardhooks.NewPackLifecycle("core", guardhooks.ModeDeny, store)
	h := handlers.New(&stubStore{}, gpSecret, "localhost", nil)
	h.SetGuardPackHandlers(handlers.NewGuardPackHandlers(dir, lifecycle, store, nil))
	router := h.SetupRouter()
	root := makeSessionCookie(t, "root@x.test", true, gpSecret)
	post := func(path, body string) <-chan int {
		result := make(chan int, 1)
		go func() { result <- guardPackRequest(t, router, http.MethodPost, path, root, body).Code }()
		return result
	}
	first := post(gpActivatePath, pinBody(pinManifestHash(t, dir)))
	release := sync.OnceFunc(func() { close(store.resume) })
	defer release()
	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("activation never reached durable store")
	}
	for path, body := range map[string]string{gpActivatePath: `{"pack_id":"beta","version":"2"}`, gpRollbackPath: ""} {
		select {
		case code := <-post(path, body):
			if code != http.StatusConflict {
				t.Errorf("%s: status %d, want 409", path, code)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s blocked on another mutation", path)
		}
	}
	release()
	if code := <-first; code != http.StatusOK {
		t.Fatalf("first activation status %d", code)
	}
	if active, _ := store.snapshot(); active != "alpha@1" {
		t.Errorf("wrong winner %q", active)
	}
}

func TestGuardPackPinCoversExactBytes(t *testing.T) {
	dir := t.TempDir()
	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	hash := pinManifestHash(t, dir)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	}()
	const path = "alpha/manifest.json"
	data, err := root.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	router, lifecycle, store := pinRouter(t, dir)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	w := guardPackRequest(t, router, http.MethodPost, gpActivatePath, cookie, pinBody(hash))
	if w.Code != http.StatusConflict {
		t.Errorf("manifest reformatted since validation, got %d", w.Code)
	}
	pinAssertUnchanged(t, router, lifecycle, store, cookie)
}

func TestGuardPackPinDirectoryMismatch(t *testing.T) {
	dir := t.TempDir()
	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	if err := os.Rename(filepath.Join(dir, "alpha"), filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	router := guardPackRouter(t, &guardCASStub{}, dir)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	w := guardPackRequest(t, router, http.MethodGet, gpListPath, cookie, "")
	var list struct {
		Packs []struct {
			Dir    string `json:"dir"`
			PackID string `json:"pack_id"`
			Error  string `json:"error"`
		} `json:"packs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || len(list.Packs) != 1 {
		t.Fatalf("inventory response %d %s", w.Code, w.Body)
	}
	row := list.Packs[0]
	if row.Dir != "alias" || row.PackID != "" || row.Error == "" {
		t.Errorf("ambiguous pack selectable: %+v", row)
	}
}
