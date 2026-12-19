package handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/reireirei/yabanin/services/admin/handlers"
)

type revisionPolicy struct {
	state  policystore.GuardPackState
	writes int
}

func (s *revisionPolicy) ActiveGuardPackState(context.Context) (policystore.GuardPackState, error) {
	return s.state, nil
}

func (s *revisionPolicy) CompareAndSwap(context.Context, string, string) error {
	s.writes++
	return nil
}

type revisionStatus struct {
	ActiveVersion          string `json:"active_version"`
	PreviousVersion        string `json:"previous_version"`
	ActiveManifestSHA256   string `json:"active_manifest_sha256"`
	PreviousManifestSHA256 string `json:"previous_manifest_sha256"`
	Revision               int64  `json:"revision"`
	Runtime                struct {
		ActivePackLoadable bool   `json:"active_pack_loadable"`
		LoadError          string `json:"load_error"`
	} `json:"runtime"`
}

func assertRevisionStatus(t *testing.T, router http.Handler, cookie string, want policystore.GuardPackState, loadable bool) {
	t.Helper()
	w := guardPackRequest(t, router, http.MethodGet, gpStatusPath, cookie, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var body revisionStatus
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	assertRevisionProof(t, body, want)
	if body.Runtime.ActivePackLoadable != loadable {
		t.Errorf("loadable = %t, want %t: %+v", body.Runtime.ActivePackLoadable, loadable, body.Runtime)
	}
	if loadable != (body.Runtime.LoadError == "") {
		t.Errorf("load error for loadable=%t: %q", loadable, body.Runtime.LoadError)
	}
}

func assertRevisionProof(t *testing.T, body revisionStatus, want policystore.GuardPackState) {
	t.Helper()
	if body.ActiveVersion != want.ActiveVersion || body.PreviousVersion != want.PreviousVersion ||
		body.ActiveManifestSHA256 != want.ActiveManifestSHA256 || body.PreviousManifestSHA256 != want.PreviousManifestSHA256 || body.Revision != want.Revision {
		t.Errorf("durable status = %+v, want %+v", body, want)
	}
}

func TestGuardPackStatusDurableRevisionAndManifestPin(t *testing.T) {
	dir := t.TempDir()
	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	state := policystore.GuardPackState{
		ActiveVersion: "alpha@1", PreviousVersion: "prior@1",
		ActiveManifestSHA256: pinManifestHash(t, dir), PreviousManifestSHA256: strings.Repeat("b", 64), Revision: 7,
	}
	policy := &revisionPolicy{state: state}
	lifecycleStore := &pinStore{}
	lifecycle := guardhooks.NewPackLifecycle("core", guardhooks.ModeDeny, lifecycleStore)
	h := handlers.New(&stubStore{}, gpSecret, "localhost", nil)
	h.SetGuardPackHandlers(handlers.NewGuardPackHandlers(dir, lifecycle, policy, nil))
	router := h.SetupRouter()
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	assertRevisionStatus(t, router, cookie, state, true)

	writeGuardPackFixture(t, dir, "alpha", "1", "GPOTHER_[A-Z]+_TOKEN")
	if pinManifestHash(t, dir) == state.ActiveManifestSHA256 {
		t.Fatal("replacement manifest did not change")
	}
	assertRevisionStatus(t, router, cookie, state, false)

	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	if pinManifestHash(t, dir) != state.ActiveManifestSHA256 {
		t.Fatal("original manifest was not restored")
	}
	assertRevisionStatus(t, router, cookie, state, true)
	if policy.writes != 0 || lifecycleStore.writes != 0 || policy.state != state {
		t.Errorf("status wrote state: policy writes=%d lifecycle writes=%d state=%+v", policy.writes, lifecycleStore.writes, policy.state)
	}
}
