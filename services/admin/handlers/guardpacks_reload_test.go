package handlers_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/reireirei/yabanin/services/admin/handlers"
)

type guardPackReloadStore struct {
	expectedRevisionStore
	reads   int
	readErr error
}

func newGuardPackReloadStore() *guardPackReloadStore {
	store := &guardPackReloadStore{}
	store.state = policystore.GuardPackState{ActiveVersion: "core", Revision: 7}
	return store
}

func (s *guardPackReloadStore) ActiveGuardPackState(context.Context) (policystore.GuardPackState, error) {
	s.reads++
	return s.state, s.readErr
}

func guardPackReloadRouter(t *testing.T, dir string, store *guardPackReloadStore, reload func(context.Context) (*guardhooks.PackLifecycle, error)) (http.Handler, string) {
	t.Helper()
	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	stale := guardhooks.NewPackLifecycleAtRevision(guardhooks.PackRevision{Version: "core", Revision: 6}, guardhooks.ModeDeny, store, nil)
	h := handlers.New(&stubStore{}, gpSecret, "localhost", nil)
	h.SetGuardPackHandlers(handlers.NewGuardPackHandlers(dir, stale, store, nil).WithReload(reload))
	return h.SetupRouter(), makeSessionCookie(t, "root@x.test", true, gpSecret)
}

func assertGuardPackReloadNoMutation(t *testing.T, router http.Handler, cookie string, store *guardPackReloadStore, want policystore.GuardPackState) {
	t.Helper()
	if store.writes != 0 || store.state != want {
		t.Fatalf("durable state = %+v with %d CAS attempts, want %+v with none", store.state, store.writes, want)
	}
	if staged := expectedRevisionStaged(t, router, cookie); staged != "" {
		t.Errorf("rejected request staged %q", staged)
	}
}

const guardPackReloadActivateAtSeven = `{"pack_id":"alpha","version":"1","expected_revision":7}`

func TestGuardPackReloadRejectsNewerRevisionWithSameVersion(t *testing.T) {
	store := newGuardPackReloadStore()
	newer := policystore.GuardPackState{ActiveVersion: "core", PreviousVersion: "core", Revision: 8}
	router, cookie := guardPackReloadRouter(t, t.TempDir(), store, func(context.Context) (*guardhooks.PackLifecycle, error) {
		if store.reads != 1 {
			t.Fatalf("reload ran after %d durable reads, want one", store.reads)
		}
		// Script a remote commit after the request read revision 7. Only the
		// handler's own CAS attempts are counted by the store.
		store.state = newer
		return guardhooks.NewPackLifecycleAtRevision(newer.Selection(), guardhooks.ModeDeny, store, nil), nil
	})
	w := guardPackRequest(t, router, http.MethodPost, gpActivatePath, cookie, guardPackReloadActivateAtSeven)
	if w.Code != http.StatusConflict {
		t.Fatalf("activate = %d, want 409: %s", w.Code, w.Body.String())
	}
	var body struct {
		Current revisionStatus `json:"current"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Current.Revision != 8 || body.Current.ActiveVersion != "core" {
		t.Errorf("conflict reports %+v, want core at revision 8", body.Current)
	}
	assertGuardPackReloadNoMutation(t, router, cookie, store, newer)
}

func TestGuardPackReloadFailuresDoNotMutate(t *testing.T) {
	failure := errors.New("guard pack state unavailable")
	for _, tc := range []struct {
		name      string
		readErr   error
		reloadErr error
		reloads   int
	}{
		{name: "read_error", readErr: failure},
		{name: "reload_error", reloadErr: failure, reloads: 1},
		{name: "nil_reload", reloads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newGuardPackReloadStore()
			before := store.state
			store.readErr = tc.readErr
			reloads := 0
			router, cookie := guardPackReloadRouter(t, t.TempDir(), store, func(context.Context) (*guardhooks.PackLifecycle, error) {
				reloads++
				var lifecycle *guardhooks.PackLifecycle
				if tc.reloadErr != nil {
					lifecycle = guardhooks.NewPackLifecycleAtRevision(before.Selection(), guardhooks.ModeDeny, store, nil)
				}
				return lifecycle, tc.reloadErr
			})
			postExpectedRevision(t, router, cookie, gpActivatePath, guardPackReloadActivateAtSeven, http.StatusInternalServerError)
			if reloads != tc.reloads {
				t.Errorf("reload calls = %d, want %d", reloads, tc.reloads)
			}
			store.readErr = nil // Allow the status request to inspect the staged slot.
			assertGuardPackReloadNoMutation(t, router, cookie, store, before)
		})
	}
}

func TestGuardPackReloadLegacyConflictThenPinnedRetry(t *testing.T) {
	dir := t.TempDir()
	store := newGuardPackReloadStore()
	before := store.state
	reloads := 0
	router, cookie := guardPackReloadRouter(t, dir, store, func(context.Context) (*guardhooks.PackLifecycle, error) {
		reloads++
		return guardhooks.NewPackLifecycleAtRevision(store.state.Selection(), guardhooks.ModeDeny, store, nil), nil
	})
	postExpectedRevision(t, router, cookie, gpActivatePath, expectedRevisionLegacyActivate, http.StatusConflict)
	if reloads != 1 {
		t.Fatalf("legacy request made %d reload calls, want one", reloads)
	}
	assertGuardPackReloadNoMutation(t, router, cookie, store, before)

	postExpectedRevision(t, router, cookie, gpActivatePath, guardPackReloadActivateAtSeven, http.StatusOK)
	want := policystore.GuardPackState{
		ActiveVersion: "alpha@1", PreviousVersion: "core", ActiveManifestSHA256: pinManifestHash(t, dir), Revision: 8,
	}
	if store.writes != 1 || store.state != want || reloads != 1 {
		t.Errorf("retry left state %+v with %d CAS attempts and %d total reloads; want %+v, one CAS and no additional reload", store.state, store.writes, reloads, want)
	}
}

func TestGuardPackReloadRejectsManifestDriftDuringHydration(t *testing.T) {
	dir := t.TempDir()
	store := newGuardPackReloadStore()
	before := store.state
	drifted := false
	router, cookie := guardPackReloadRouter(t, dir, store, func(context.Context) (*guardhooks.PackLifecycle, error) {
		if !drifted {
			if store.reads != 1 {
				t.Fatalf("reload ran after %d durable reads, want one", store.reads)
			}
			appendGuardPackReloadManifestWhitespace(t, dir)
			drifted = true
		}
		return guardhooks.NewPackLifecycleAtRevision(before.Selection(), guardhooks.ModeDeny, store, nil), nil
	})
	const body = `{"pack_id":"alpha","version":"1","expected_revision":7,"expected_manifest_sha256":%q}`
	oldHash := pinManifestHash(t, dir)
	postExpectedRevision(t, router, cookie, gpActivatePath, fmt.Sprintf(body, oldHash), http.StatusConflict)
	if !drifted {
		t.Fatal("activation did not reach the reload callback")
	}
	assertGuardPackReloadNoMutation(t, router, cookie, store, before)

	newHash := pinManifestHash(t, dir)
	if newHash == oldHash {
		t.Fatal("manifest hash did not change during reload")
	}
	postExpectedRevision(t, router, cookie, gpActivatePath, fmt.Sprintf(body, newHash), http.StatusOK)
	want := policystore.GuardPackState{
		ActiveVersion: "alpha@1", PreviousVersion: "core", ActiveManifestSHA256: newHash, Revision: 8,
	}
	if store.writes != 1 || store.state != want {
		t.Errorf("retry left state %+v with %d CAS attempts, want %+v with one", store.state, store.writes, want)
	}
}

func appendGuardPackReloadManifestWhitespace(t *testing.T, dir string) {
	t.Helper()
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
}
