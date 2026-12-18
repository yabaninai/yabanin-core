package handlers_test

import (
	"crypto/ed25519"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/services/admin/handlers"
)

const (
	compareCoveragePath = "/api/guard-packs/compare-coverage"
	changedDeclarations = `,"coverage":[{"rule_id":"alpha","ev_ids":["EV-A02","EV-A01"],"evidence_test":"private/evidence.go:42"}]` +
		`,"not_covered":[{"ev_id":"EV-A07","state":"not_covered","reason":"No behavior checks."},` +
		`{"ev_id":"EV-A05","state":"partial","reason":"Text and attachments"}]`
)

type coveragePair struct {
	router         http.Handler
	dir            string
	cookie         string
	body           string
	currentDigest  string
	previousDigest string
	currentHash    string
	previousHash   string
}

func newCoveragePair(t *testing.T, declarations string) (coveragePair, func()) {
	t.Helper()
	dir, next := t.TempDir(), t.TempDir()
	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	writeGuardPackFixture(t, next, "alpha", "2", gpDetect)
	return signedPairFromDirs(t, dir, next, signedDeclarations, declarations)
}

func signedPairFromDirs(t *testing.T, dir, next, oldClaims, newClaims string) (coveragePair, func()) {
	t.Helper()
	oldKey, oldDigest := signGuardPackFixture(t, dir, "publisher", oldClaims)
	newKey, newDigest := signGuardPackFixture(t, next, "rotated", newClaims)
	oldHash, newHash := pinManifestHash(t, dir), pinManifestHash(t, next)
	versions := filepath.Join(dir, "alpha", "versions")
	require.NoError(t, os.Mkdir(versions, 0o700))
	require.NoError(t, os.Rename(filepath.Join(next, "alpha"), filepath.Join(versions, "2")))
	router, unchanged := signedCoverageKeyring(t, dir, map[string]ed25519.PublicKey{"publisher": oldKey, "rotated": newKey})
	body := fmt.Sprintf(`{"pack_id":"alpha",
		"current":{"version":"2","manifest_sha256":%q,"digest":%q,"key_id":"rotated"},
		"previous":{"version":"1","manifest_sha256":%q,"digest":%q,"key_id":"publisher"}}`,
		newHash, newDigest, oldHash, oldDigest)
	return coveragePair{
		router: router, dir: dir, cookie: makeSessionCookie(t, "root@x.test", true, gpSecret), body: body,
		currentDigest: newDigest, previousDigest: oldDigest, currentHash: newHash, previousHash: oldHash,
	}, unchanged
}

func (p coveragePair) refuse(t *testing.T, body string, status int) {
	t.Helper()
	w := guardPackRequest(t, p.router, http.MethodPost, compareCoveragePath, p.cookie, body)
	require.Equal(t, status, w.Code, "%s", w.Body)
	for _, forbidden := range []string{"current", "previous", "changed_scenarios", "private/", "GPBLOCK_SECRET_TOKEN",
		"Text and attachments", "No behavior checks.", "detector.json", p.currentDigest, p.previousDigest} {
		require.NotContains(t, w.Body.String(), forbidden)
	}
}

func TestGuardPacksCompareCoverage(t *testing.T) {
	p, unchanged := newCoveragePair(t, changedDeclarations)
	defer unchanged()
	for _, body := range []string{signedCoverageBody, `{"pack_id":"alpha","version":"2"}`} {
		w := guardPackRequest(t, p.router, http.MethodPost, gpValidatePath, p.cookie, body)
		require.Equal(t, http.StatusOK, w.Code, "%s", w.Body)
	}
	w := guardPackRequest(t, p.router, http.MethodPost, compareCoveragePath, p.cookie, p.body)
	require.Equal(t, http.StatusOK, w.Code, "%s", w.Body)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.JSONEq(t, fmt.Sprintf(`{
		"current":{"pack_id":"alpha","pack_version":"2","digest":%q,"key_id":"rotated","scenarios":[
			{"ev_id":"EV-A01","state":"covered","reason":""},
			{"ev_id":"EV-A02","state":"covered","reason":""},
			{"ev_id":"EV-A03","state":"unknown","reason":""},
			{"ev_id":"EV-A04","state":"unknown","reason":""},
			{"ev_id":"EV-A05","state":"partial","reason":"Text and attachments"},
			{"ev_id":"EV-A06","state":"unknown","reason":""},
			{"ev_id":"EV-A07","state":"not_covered","reason":"No behavior checks."},
			{"ev_id":"EV-A08","state":"unknown","reason":""}
		]},
		"previous":{"pack_id":"alpha","pack_version":"1","digest":%q,"key_id":"publisher","scenarios":[
			{"ev_id":"EV-A01","state":"covered","reason":""},
			{"ev_id":"EV-A02","state":"unknown","reason":""},
			{"ev_id":"EV-A03","state":"unknown","reason":""},
			{"ev_id":"EV-A04","state":"covered","reason":""},
			{"ev_id":"EV-A05","state":"partial","reason":"Только текст"},
			{"ev_id":"EV-A06","state":"unknown","reason":""},
			{"ev_id":"EV-A07","state":"not_covered","reason":"No behavior checks."},
			{"ev_id":"EV-A08","state":"unknown","reason":""}
		]},
		"changed_scenarios":["EV-A02","EV-A04","EV-A05"]
	}`, p.currentDigest, p.previousDigest), w.Body.String())
}

func TestGuardPacksCompareCoverageSignerOnly(t *testing.T) {
	p, unchanged := newCoveragePair(t, signedDeclarations)
	defer unchanged()
	w := guardPackRequest(t, p.router, http.MethodPost, compareCoveragePath, p.cookie, p.body)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"changed_scenarios":[]`)
}

func TestGuardPacksCompareCoverageAccess(t *testing.T) {
	p, unchanged := newCoveragePair(t, changedDeclarations)
	defer unchanged()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, compareCoveragePath, strings.NewReader(p.body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(testCookie("yabanin_admin_session", p.cookie))
	req.AddCookie(testCookie("yabanin_csrf_token", gpCSRF))
	w := httptest.NewRecorder()
	p.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusForbidden, w.Code)
	require.NotContains(t, w.Body.String(), p.currentDigest)

	p.cookie = ""
	p.refuse(t, p.body, http.StatusUnauthorized)
	p.cookie = makeSessionCookie(t, "admin@x.test", false, gpSecret)
	p.refuse(t, p.body, http.StatusForbidden)
	p.cookie = makeSessionCookie(t, "root@x.test", true, gpSecret)
	h := handlers.New(&stubStore{}, gpSecret, "localhost", nil)
	t.Cleanup(h.Stop)
	p.router = h.SetupRouter()
	p.refuse(t, p.body, http.StatusServiceUnavailable)
}

func TestGuardPacksCompareCoverageStrictBody(t *testing.T) {
	p, unchanged := newCoveragePair(t, changedDeclarations)
	defer unchanged()
	for _, tc := range []struct{ name, old, replacement string }{
		{"same version", `"version":"1"`, `"version":"2"`},
		{"missing version", `"version":"1",`, ""},
		{"blank version", `"version":"1"`, `"version":" "`},
		{"invalid pack ID", `"alpha"`, `"../alpha"`},
		{"missing manifest", `"manifest_sha256":"` + p.previousHash + `",`, ""},
		{"missing digest", `"digest":"` + p.currentDigest + `",`, ""},
		{"missing key", `,"key_id":"publisher"`, ""},
		{"null digest", `"` + p.previousDigest + `"`, "null"},
		{"short digest", p.currentDigest, "ab"},
		{"uppercase digest", p.currentDigest, strings.Repeat("A", 64)},
		{"invalid key", "rotated", "invalid key"},
		{"long key", "publisher", strings.Repeat("a", 129)},
		{"duplicate key", `"pack_id":`, `"pack_id":"alpha","pack_id":`},
		{"nested duplicate", `"key_id":"publisher"`, `"k\u0065y_id":"other","key_id":"publisher"`},
		{"nested alias", `"version":"2"`, `"Version":"2"`},
		{"nested unknown", `"version":"2"`, `"sample":"GPBLOCK_SECRET_TOKEN","version":"2"`},
		{"top-level unknown", `"pack_id":`, `"sample":"GPBLOCK_SECRET_TOKEN","pack_id":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.Replace(p.body, tc.old, tc.replacement, 1)
			require.NotEqual(t, p.body, body)
			p.refuse(t, body, http.StatusBadRequest)
		})
	}
	for _, body := range []string{"", "null", "{}", p.body + "{}", strings.Repeat(" ", 4096) + p.body} {
		p.refuse(t, body, http.StatusBadRequest)
	}
}

func TestGuardPacksCompareCoveragePins(t *testing.T) {
	p, unchanged := newCoveragePair(t, changedDeclarations)
	defer unchanged()
	for _, pin := range []string{p.currentHash, p.previousHash, p.currentDigest, p.previousDigest} {
		p.refuse(t, strings.Replace(p.body, pin, strings.Repeat("0", 64), 1), http.StatusConflict)
	}
	p.refuse(t, strings.Replace(p.body, "rotated", "publisher", 1), http.StatusConflict)
	p.refuse(t, strings.Replace(p.body, "publisher", "rotated", 1), http.StatusConflict)
	p.refuse(t, strings.Replace(p.body, "alpha", "absent", 1), http.StatusNotFound)
	p.refuse(t, strings.Replace(p.body, `"version":"1"`, `"version":"GPBLOCK_SECRET_TOKEN"`, 1), http.StatusNotFound)
}

func TestGuardPacksCompareCoverageUntrustedKey(t *testing.T) {
	p, unchanged := newCoveragePair(t, changedDeclarations)
	defer unchanged()
	other, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	router, unmodified := signedCoverageKeyring(t, p.dir, map[string]ed25519.PublicKey{"rotated": other})
	defer unmodified()
	p.router = router
	p.refuse(t, p.body, http.StatusConflict)
}

func TestGuardPacksCompareCoverageRechecksFiles(t *testing.T) {
	p, unchanged := newCoveragePair(t, changedDeclarations)
	defer unchanged()
	root, err := os.OpenRoot(p.dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	w := guardPackRequest(t, p.router, http.MethodPost, compareCoveragePath, p.cookie, p.body)
	require.Equal(t, http.StatusOK, w.Code)
	for _, file := range []string{"alpha/versions/2/detector.json", "alpha/detector.json", "alpha/manifest.json"} {
		raw, err := root.ReadFile(file)
		require.NoError(t, err)
		require.NoError(t, root.WriteFile(file, append(raw, ' '), 0o600))
		p.refuse(t, p.body, http.StatusConflict)
		require.NoError(t, root.WriteFile(file, raw, 0o600))
	}
	raw, err := root.ReadFile("alpha/manifest.json")
	require.NoError(t, err)
	tampered := strings.Replace(string(raw), "No behavior checks.", "GPBLOCK_SECRET_TOKEN", 1)
	require.NotEqual(t, string(raw), tampered)
	require.NoError(t, root.WriteFile("alpha/manifest.json", []byte(tampered), 0o600))
	p.refuse(t, strings.Replace(p.body, p.previousHash, pinManifestHash(t, p.dir), 1), http.StatusConflict)
	unsigned, _, ok := strings.Cut(string(raw), `,"signature":`)
	require.True(t, ok)
	require.NoError(t, root.WriteFile("alpha/manifest.json", []byte(unsigned+"}"), 0o600))
	require.Equal(t, p.previousDigest, pinManifestHash(t, p.dir))
	p.refuse(t, strings.Replace(p.body, p.previousHash, p.previousDigest, 1), http.StatusConflict)
}
