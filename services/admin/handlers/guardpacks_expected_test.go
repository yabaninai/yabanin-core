package handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/reireirei/yabanin/services/admin/handlers"
)

const expectedRevisionLegacyActivate = `{"pack_id":"alpha","version":"1"}`
const expectedRevisionZeroActivate = `{"pack_id":"alpha","version":"1","expected_revision":0}`

func TestGuardPackExpectedRevisionRejected(t *testing.T) {
	cases := []struct {
		name, fields string
		code         int
	}{
		{"null", `"expected_revision":null`, http.StatusBadRequest},
		{"string", `"expected_revision":"0"`, http.StatusBadRequest},
		{"negative", `"expected_revision":-1`, http.StatusBadRequest},
		{"decimal", `"expected_revision":0.0`, http.StatusBadRequest},
		{"exponent", `"expected_revision":0e0`, http.StatusBadRequest},
		{"boolean", `"expected_revision":false`, http.StatusBadRequest},
		{"overflow", `"expected_revision":9223372036854775808`, http.StatusBadRequest},
		{"duplicate", `"expected_revision":0,"expected_revision":0`, http.StatusBadRequest},
		{"unknown", `"expected_revision":0,"unexpected":true`, http.StatusBadRequest},
		{"malformed", `"expected_revision":`, http.StatusBadRequest},
		{"stale", `"expected_revision":1`, http.StatusConflict},
		{"max_int64_is_valid_but_stale", `"expected_revision":9223372036854775807`, http.StatusConflict},
	}
	for _, op := range []struct{ name, path, prefix string }{
		{"activate", gpActivatePath, `"pack_id":"beta","version":"2",`},
		{"rollback", gpRollbackPath, ""},
	} {
		for _, tc := range cases {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
				writeGuardPackFixture(t, dir, "beta", "2", "BETA_[0-9]+")
				router, _, store := pinRouter(t, dir)
				cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
				// Seed a rollback target; the legacy pin store reports revision zero.
				postExpectedRevision(t, router, cookie, gpActivatePath, expectedRevisionLegacyActivate, http.StatusOK)
				staged := expectedRevisionStaged(t, router, cookie)
				postExpectedRevision(t, router, cookie, op.path, "{"+op.prefix+tc.fields+"}", tc.code)
				assertExpectedRevisionPinState(t, store, "alpha@1", "core", 1)
				if got := expectedRevisionStaged(t, router, cookie); got != staged {
					t.Errorf("staged version changed from %q to %q", staged, got)
				}
			})
		}
	}
}

func TestGuardPackExpectedRevisionZero(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"explicit_zero", `{"expected_revision":0}`},
		{"legacy_object", `{}`},
		{"legacy_no_body", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
			router, _, store := pinRouter(t, dir)
			cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
			postExpectedRevision(t, router, cookie, gpActivatePath, expectedRevisionZeroActivate, http.StatusOK)
			assertExpectedRevisionPinState(t, store, "alpha@1", "core", 1)
			postExpectedRevision(t, router, cookie, gpRollbackPath, tc.body, http.StatusOK)
			assertExpectedRevisionPinState(t, store, "core", "alpha@1", 2)
		})
	}
}

func TestGuardPackExpectedRevisionZeroIsNotOmission(t *testing.T) {
	dir := t.TempDir()
	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	store := &expectedRevisionStore{
		revisionPolicy: revisionPolicy{state: policystore.GuardPackState{ActiveVersion: "core", Revision: 7}},
	}
	lifecycle := guardhooks.NewPackLifecycleAtRevision(guardhooks.PackRevision{Version: "core", Revision: 7}, guardhooks.ModeDeny, store, nil)
	h := handlers.New(&stubStore{}, gpSecret, "localhost", nil)
	h.SetGuardPackHandlers(handlers.NewGuardPackHandlers(dir, lifecycle, store, nil))
	router := h.SetupRouter()
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	for _, tc := range []struct{ path, zero, omitted, target string }{
		{gpActivatePath, expectedRevisionZeroActivate, expectedRevisionLegacyActivate, "alpha@1"},
		{gpRollbackPath, `{"expected_revision":0}`, `{}`, "core"},
	} {
		before, writes := store.state, store.writes
		staged := expectedRevisionStaged(t, router, cookie)
		postExpectedRevision(t, router, cookie, tc.path, tc.zero, http.StatusConflict)
		if store.state != before || store.writes != writes {
			t.Fatalf("%s changed durable state with explicit zero: %+v, %d writes", tc.path, store.state, store.writes)
		}
		if got := expectedRevisionStaged(t, router, cookie); got != staged {
			t.Errorf("%s changed staged version from %q to %q with explicit zero", tc.path, staged, got)
		}
		postExpectedRevision(t, router, cookie, tc.path, tc.omitted, http.StatusOK)
		if store.state.ActiveVersion != tc.target || store.state.PreviousVersion != before.ActiveVersion ||
			store.state.Revision != before.Revision+1 || store.writes != writes+1 {
			t.Fatalf("%s with omitted revision: unexpected durable state %+v, %d writes", tc.path, store.state, store.writes)
		}
	}
}

type expectedRevisionStore struct{ revisionPolicy }

func (s *expectedRevisionStore) CompareAndSwapRevision(_ context.Context, from, to guardhooks.PackRevision) error {
	s.writes++
	current := guardhooks.PackRevision{Version: s.state.ActiveVersion, ManifestSHA256: s.state.ActiveManifestSHA256, Revision: s.state.Revision}
	if from != current {
		return policystore.ErrGuardPackConflict
	}
	s.state.PreviousVersion, s.state.ActiveVersion = current.Version, to.Version
	s.state.PreviousManifestSHA256, s.state.ActiveManifestSHA256 = current.ManifestSHA256, to.ManifestSHA256
	s.state.Revision++
	return nil
}

func postExpectedRevision(t *testing.T, router http.Handler, cookie, path, body string, want int) {
	t.Helper()
	w := guardPackRequest(t, router, http.MethodPost, path, cookie, body)
	if w.Code != want {
		t.Fatalf("POST %s with body %q = %d, want %d: %s", path, body, w.Code, want, w.Body.String())
	}
}

func expectedRevisionStaged(t *testing.T, router http.Handler, cookie string) string {
	t.Helper()
	w := guardPackRequest(t, router, http.MethodGet, gpStatusPath, cookie, "")
	if w.Code != http.StatusOK {
		t.Fatalf("guard pack status = %d: %s", w.Code, w.Body.String())
	}
	var status guardStatusBody
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	return status.StagedVersion
}

func assertExpectedRevisionPinState(t *testing.T, store *pinStore, active, previous string, writes int) {
	t.Helper()
	gotActive, gotPrevious := store.snapshot()
	if gotActive != active || gotPrevious != previous || store.writes != writes {
		t.Errorf("durable state = %q/%q with %d writes, want %q/%q with %d writes", gotActive, gotPrevious, store.writes, active, previous, writes)
	}
}
