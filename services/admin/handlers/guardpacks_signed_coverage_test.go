package handlers_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/services/admin/handlers"
	"github.com/stretchr/testify/require"
)

const (
	signedCoverageBody = `{"pack_id":"alpha","version":"1"}`
	signedDeclarations = `,"coverage":[{"rule_id":"alpha","ev_ids":["EV-A04","EV-A01"],"evidence_test":"private/evidence.go:42"}]` +
		`,"not_covered":[{"ev_id":"EV-A07","state":"not_covered","reason":"No behavior checks."},` +
		`{"ev_id":"EV-A05","state":"partial","reason":"Только текст"}]`
)

func signedCoverageFixture(t *testing.T, declarations string) (string, ed25519.PublicKey, string) {
	t.Helper()
	dir := t.TempDir()
	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	manifest, err := root.ReadFile("alpha/manifest.json")
	require.NoError(t, err)
	payload := strings.TrimSuffix(string(manifest), "}") + declarations + "}"
	public, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(key, []byte(payload)))
	signed := strings.TrimSuffix(payload, "}") +
		fmt.Sprintf(`,"signature":{"version":"guardpack-sig.v1","key_id":"publisher","algorithm":"ed25519","value":%q}}`, signature)
	require.NoError(t, root.WriteFile("alpha/manifest.json", []byte(signed), 0o600))
	return dir, public, fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
}

func signedCoverageRouter(t *testing.T, dir string, public ed25519.PublicKey) http.Handler {
	t.Helper()
	verifier, err := guardhooks.NewEd25519Verifier(map[string]ed25519.PublicKey{"publisher": public})
	require.NoError(t, err)
	store := &pinStore{}
	lifecycle := guardhooks.NewPackLifecycleWithVerifier("core", guardhooks.ModeDeny, store, verifier)
	h := handlers.New(&stubStore{}, gpSecret, "localhost", nil)
	h.SetGuardPackHandlers(handlers.NewGuardPackHandlers(dir, lifecycle, store, verifier))
	router := h.SetupRouter()
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	t.Cleanup(func() { pinAssertUnchanged(t, router, lifecycle, store, cookie) })
	return router
}

func TestGuardPacksSignedCoverage(t *testing.T) {
	dir, public, digest := signedCoverageFixture(t, signedDeclarations)
	router := signedCoverageRouter(t, dir, public)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	w := guardPackRequest(t, router, http.MethodPost, gpValidatePath, cookie, signedCoverageBody)
	require.Equal(t, http.StatusOK, w.Code)
	want := fmt.Sprintf(`{
		"manifest_sha256":%q,"status":"valid","pack_id":"alpha","pack_version":"1","digest":%q,"detectors":1,
		"signed_coverage":{"pack_id":"alpha","pack_version":"1","digest":%q,"key_id":"publisher","scenarios":[
			{"ev_id":"EV-A01","state":"covered","reason":""},
			{"ev_id":"EV-A02","state":"unknown","reason":""},
			{"ev_id":"EV-A03","state":"unknown","reason":""},
			{"ev_id":"EV-A04","state":"covered","reason":""},
			{"ev_id":"EV-A05","state":"partial","reason":"Только текст"},
			{"ev_id":"EV-A06","state":"unknown","reason":""},
			{"ev_id":"EV-A07","state":"not_covered","reason":"No behavior checks."},
			{"ev_id":"EV-A08","state":"unknown","reason":""}
		]}
	}`, pinManifestHash(t, dir), digest, digest)
	require.JSONEq(t, want, w.Body.String())
}

func TestGuardPacksSignedCoverageUnknown(t *testing.T) {
	dir, public, _ := signedCoverageFixture(t, "")
	router := signedCoverageRouter(t, dir, public)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	w := guardPackRequest(t, router, http.MethodPost, gpValidatePath, cookie, signedCoverageBody)
	require.Equal(t, http.StatusOK, w.Code)
	var reply struct {
		Report struct {
			Scenarios []map[string]string `json:"scenarios"`
		} `json:"signed_coverage"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reply))
	require.Len(t, reply.Report.Scenarios, 8)
	for i, row := range reply.Report.Scenarios {
		require.Equal(t, map[string]string{"ev_id": fmt.Sprintf("EV-A%02d", i+1), "state": "unknown", "reason": ""}, row)
	}
}

func TestGuardPacksSignedCoverageUnsigned(t *testing.T) {
	dir := t.TempDir()
	writeGuardPackCoverageFixture(t, dir, "alpha", fmt.Sprintf(gpCoverageRowJSON, "alpha"))
	public, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	local, lifecycle, store := pinRouter(t, dir)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	for _, router := range []http.Handler{local, signedCoverageRouter(t, dir, public)} {
		w := guardPackRequest(t, router, http.MethodPost, gpValidatePath, cookie, `{"pack_id":"alpha","version":"7"}`)
		require.Equal(t, http.StatusOK, w.Code)
		var reply map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reply))
		require.NotContains(t, reply, "signed_coverage")
		require.NotContains(t, w.Body.String(), "TestCovEvidence")
	}
	pinAssertUnchanged(t, local, lifecycle, store, cookie)
}

func TestGuardPacksSignedCoverageRefusals(t *testing.T) {
	dir, public, _ := signedCoverageFixture(t, signedDeclarations)
	router := signedCoverageRouter(t, dir, public)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	refuse := func(h http.Handler, session, body string, status int) {
		t.Helper()
		w := guardPackRequest(t, h, http.MethodPost, gpValidatePath, session, body)
		require.Equal(t, status, w.Code)
		for _, secret := range []string{"signed_coverage", "private/evidence.go", "Только текст", "GPBLOCK_SECRET_TOKEN"} {
			require.NotContains(t, w.Body.String(), secret)
		}
	}
	refuse(router, "", signedCoverageBody, http.StatusUnauthorized)
	refuse(router, makeSessionCookie(t, "admin@x.test", false, gpSecret), signedCoverageBody, http.StatusForbidden)
	refuse(router, cookie, `{"pack_id":"alpha","version":"1","sample":"GPBLOCK_SECRET_TOKEN"}`, http.StatusBadRequest)
	other, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	refuse(signedCoverageRouter(t, dir, other), cookie, signedCoverageBody, http.StatusConflict)
	refuse(guardPackRouter(t, &guardCASStub{}, dir), cookie, signedCoverageBody, http.StatusConflict)
	badDir, signer, _ := signedCoverageFixture(t, strings.Replace(signedDeclarations, `"alpha"`, `"absent"`, 1))
	refuse(signedCoverageRouter(t, badDir, signer), cookie, signedCoverageBody, http.StatusConflict)
	before := guardPackRequest(t, router, http.MethodPost, gpValidatePath, cookie, signedCoverageBody)
	require.Equal(t, http.StatusOK, before.Code)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	data, err := root.ReadFile("alpha/detector.json")
	require.NoError(t, err)
	require.NoError(t, root.WriteFile("alpha/detector.json", append(data, ' '), 0o600))
	refuse(router, cookie, signedCoverageBody, http.StatusConflict)
}
