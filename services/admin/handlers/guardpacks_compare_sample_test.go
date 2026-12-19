package handlers_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const compareSamplePath = "/api/guard-packs/compare-sample"

func newSamplePair(t *testing.T, current, previous string) (coveragePair, func()) {
	t.Helper()
	dir, next := t.TempDir(), t.TempDir()
	writeGuardPackFixture(t, dir, "alpha", "1", previous)
	writeGuardPackFixture(t, next, "alpha", "2", current)
	return signedPairFromDirs(t, dir, next, "", "")
}

func (p coveragePair) withSample(t *testing.T, sample string) string {
	t.Helper()
	raw, err := json.Marshal(sample)
	require.NoError(t, err)
	return strings.TrimSuffix(p.body, "}") + `,"sample":` + string(raw) + "}"
}

func (p coveragePair) compareSample(t *testing.T, body string, status int) string {
	t.Helper()
	w := guardPackRequest(t, p.router, http.MethodPost, compareSamplePath, p.cookie, body)
	require.Equal(t, status, w.Code)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	result := w.Body.String()
	for _, forbidden := range []string{"GPBLOCK_SECRET_TOKEN", "private/", "detector.json", "12340 ", "No behavior checks."} {
		require.NotContains(t, result, forbidden)
	}
	if status != http.StatusOK {
		for _, forbidden := range []string{"matches", "current", "previous", p.currentDigest, p.previousDigest} {
			require.NotContains(t, result, forbidden)
		}
	}
	return result
}

func TestGuardPacksCompareSampleOrderedBytes(t *testing.T) {
	p, unchanged := newSamplePair(t, "blue|red", "red")
	defer unchanged()
	body := p.withSample(t, "  Жred 蓝 blue red ")
	got := p.compareSample(t, body, http.StatusOK)
	require.JSONEq(t, fmt.Sprintf(`{
		"current":{"pack_id":"alpha","pack_version":"2","key_id":"rotated","digest":%q,
			"at_finding_limit":false,"matches":[
				{"rule_id":"alpha","rule_version":"1","start_byte":4,"end_byte":7},
				{"rule_id":"alpha","rule_version":"1","start_byte":12,"end_byte":16},
				{"rule_id":"alpha","rule_version":"1","start_byte":17,"end_byte":20}
			]},
		"previous":{"pack_id":"alpha","pack_version":"1","key_id":"publisher","digest":%q,
			"at_finding_limit":false,"matches":[
				{"rule_id":"alpha","rule_version":"1","start_byte":4,"end_byte":7},
				{"rule_id":"alpha","rule_version":"1","start_byte":17,"end_byte":20}
			]},
		"matches_changed":true,"comparison_at_limit":false
	}`, p.currentDigest, p.previousDigest), got)
}

func TestGuardPacksCompareSampleEqualCounts(t *testing.T) {
	p, unchanged := newSamplePair(t, "x", "z")
	defer unchanged()
	got := p.compareSample(t, p.withSample(t, "zx"), http.StatusOK)
	var report map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(got), &report))
	require.Equal(t, "true", string(report["matches_changed"]))
}

func TestGuardPacksCompareSampleOnlySelectedDetectors(t *testing.T) {
	p, unchanged := newCoveragePair(t, changedDeclarations)
	defer unchanged()
	for _, tc := range []struct {
		sample, matches string
	}{
		{"GPBLOCK_SECRET_TOKEN", `[{"rule_id":"alpha","rule_version":"1","start_byte":0,"end_byte":20}]`},
		{"4111111111111111", `[]`},
		{" ", `[]`},
	} {
		got := p.compareSample(t, p.withSample(t, tc.sample), http.StatusOK)
		require.JSONEq(t, fmt.Sprintf(`{
			"current":{"pack_id":"alpha","pack_version":"2","key_id":"rotated","digest":%q,"at_finding_limit":false,"matches":%s},
			"previous":{"pack_id":"alpha","pack_version":"1","key_id":"publisher","digest":%q,"at_finding_limit":false,"matches":%s},
			"matches_changed":false,"comparison_at_limit":false
		}`, p.currentDigest, tc.matches, p.previousDigest, tc.matches), got)
	}
}

func TestGuardPacksCompareSampleAccess(t *testing.T) {
	p, unchanged := newCoveragePair(t, changedDeclarations)
	defer unchanged()
	body := p.withSample(t, "GPBLOCK_SECRET_TOKEN")
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, compareSamplePath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(testCookie("yabanin_admin_session", p.cookie))
	req.AddCookie(testCookie("yabanin_csrf_token", gpCSRF))
	w := httptest.NewRecorder()
	p.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusForbidden, w.Code)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.NotContains(t, w.Body.String(), "GPBLOCK_SECRET_TOKEN")
	p.cookie = ""
	p.compareSample(t, body, http.StatusUnauthorized)
	p.cookie = makeSessionCookie(t, "admin@x.test", false, gpSecret)
	p.compareSample(t, body, http.StatusForbidden)
}

func TestGuardPacksCompareSampleStrictJSON(t *testing.T) {
	p, unchanged := newCoveragePair(t, changedDeclarations)
	defer unchanged()
	body := p.withSample(t, "GPBLOCK_SECRET_TOKEN")
	for _, tc := range []struct{ name, old, replacement string }{
		{"unknown", `"sample":`, `"stage":true,"sample":`},
		{"duplicate", `"sample":`, `"s\u0061mple":"other","sample":`},
		{"alias", `"sample":`, `"Sample":`},
		{"nested duplicate", `"version":"2"`, `"version":"2","version":"2"`},
		{"nested unknown", `"version":"2"`, `"extra":null,"version":"2"`},
		{"same version", `"version":"1"`, `"version":"2"`},
		{"missing key", `,"key_id":"publisher"`, ""},
		{"malformed pin", p.previousHash, "1"},
		{"null sample", `"GPBLOCK_SECRET_TOKEN"`, "null"},
		{"numeric sample", `"GPBLOCK_SECRET_TOKEN"`, "1"},
		{"surrogate", "GPBLOCK_SECRET_TOKEN", `\ud800`},
		{"malformed UTF-8", "GPBLOCK_SECRET_TOKEN", "\xff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := strings.Replace(body, tc.old, tc.replacement, 1)
			require.NotEqual(t, body, bad)
			p.compareSample(t, bad, http.StatusBadRequest)
		})
	}
	p.compareSample(t, p.body, http.StatusBadRequest)
	p.compareSample(t, body+"{}", http.StatusBadRequest)
	p.refuse(t, body, http.StatusBadRequest)
}

func TestGuardPacksCompareSampleLimits(t *testing.T) {
	p, unchanged := newCoveragePair(t, signedDeclarations)
	defer unchanged()
	p.compareSample(t, p.withSample(t, ""), http.StatusBadRequest)
	p.compareSample(t, p.withSample(t, "pre\x00fix"), http.StatusBadRequest)
	maxText := strings.Repeat("Ω", 8192)
	p.compareSample(t, p.withSample(t, maxText), http.StatusOK)
	p.compareSample(t, p.withSample(t, maxText+"!"), http.StatusBadRequest)
	body := p.withSample(t, "GPBLOCK_SECRET_TOKEN")
	maxBody := strings.Repeat(" ", 128*1024-len(body)) + body
	p.compareSample(t, maxBody, http.StatusOK)
	p.compareSample(t, maxBody+" ", http.StatusBadRequest)
}

func TestGuardPacksCompareSampleStale(t *testing.T) {
	p, unchanged := newCoveragePair(t, changedDeclarations)
	defer unchanged()
	body := p.withSample(t, "GPBLOCK_SECRET_TOKEN")
	p.compareSample(t, body, http.StatusOK)
	for _, pin := range []string{p.currentDigest, p.previousDigest, p.currentHash, p.previousHash} {
		p.compareSample(t, strings.Replace(body, pin, strings.Repeat("0", 64), 1), http.StatusConflict)
	}
	p.compareSample(t, strings.Replace(body, "rotated", "publisher", 1), http.StatusConflict)
	p.compareSample(t, strings.Replace(body, "alpha", "absent", 1), http.StatusNotFound)
	root, err := os.OpenRoot(p.dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	for _, file := range []string{"alpha/versions/2/detector.json", "alpha/detector.json", "alpha/manifest.json"} {
		raw, err := root.ReadFile(file)
		require.NoError(t, err)
		require.NoError(t, root.WriteFile(file, append(raw, ' '), 0o600))
		p.compareSample(t, body, http.StatusConflict)
		require.NoError(t, root.WriteFile(file, raw, 0o600))
	}
	raw, err := root.ReadFile("alpha/manifest.json")
	require.NoError(t, err)
	unsigned, _, ok := strings.Cut(string(raw), `,"signature":`)
	require.True(t, ok)
	require.NoError(t, root.WriteFile("alpha/manifest.json", []byte(unsigned+"}"), 0o600))
	require.Equal(t, p.previousDigest, pinManifestHash(t, p.dir))
	p.compareSample(t, strings.Replace(body, p.previousHash, p.previousDigest, 1), http.StatusConflict)
}

func TestGuardPacksCompareSampleFindingLimit(t *testing.T) {
	p, unchanged := newSamplePair(t, "x", "z")
	defer unchanged()
	for _, tc := range []struct {
		marker, side, other string
		count               int
		capped              bool
	}{
		{"x", "current", "previous", 9999, false},
		{"x", "current", "previous", 10000, true},
		{"z", "previous", "current", 10001, true},
	} {
		got := p.compareSample(t, p.withSample(t, strings.Repeat(tc.marker, tc.count)), http.StatusOK)
		var reply map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(got), &reply))
		require.Equal(t, fmt.Sprint(tc.capped), string(reply["comparison_at_limit"]))
		require.Equal(t, "true", string(reply["matches_changed"]))
		var side struct {
			Limit   bool              `json:"at_finding_limit"`
			Matches []json.RawMessage `json:"matches"`
		}
		require.NoError(t, json.Unmarshal(reply[tc.side], &side))
		require.Equal(t, tc.capped, side.Limit)
		want := min(tc.count, 10000)
		require.Len(t, side.Matches, want)
		require.JSONEq(t, fmt.Sprintf(`{"rule_id":"alpha","rule_version":"1","start_byte":%d,"end_byte":%d}`, want-1, want), string(side.Matches[want-1]))
		require.NoError(t, json.Unmarshal(reply[tc.other], &side))
		require.False(t, side.Limit)
		require.NotNil(t, side.Matches)
		require.Empty(t, side.Matches)
	}
}

func TestGuardPacksCompareSampleWeightedFailure(t *testing.T) {
	dir, next := t.TempDir(), t.TempDir()
	writeGuardPackFixture(t, next, "alpha", "2", "12340")
	alpha := filepath.Join(dir, "alpha")
	require.NoError(t, os.Mkdir(alpha, 0o700))
	rule := strings.TrimSuffix(strings.TrimPrefix(weightedDetectorJSON, `{"rules":[`), `]}`)
	var rules []string
	for i := range 4 {
		rules = append(rules, strings.Replace(rule, "inventory", fmt.Sprintf("inventory%d", i), 1))
	}
	detector := `{"rules":[` + strings.Join(rules, ",") + `]}`
	manifest := fmt.Sprintf(`{"schema_version":"guardpacks.v2-preview.1","pack_id":"alpha","pack_version":"1",`+
		`"runtime_api":"guardrails.v1","files":[{"path":"detector.json","sha256":"%x"}]}`, sha256.Sum256([]byte(detector)))
	require.NoError(t, os.WriteFile(filepath.Join(alpha, "detector.json"), []byte(detector), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(alpha, "manifest.json"), []byte(manifest), 0o600))
	p, unchanged := signedPairFromDirs(t, dir, next, "", "")
	defer unchanged()
	p.compareSample(t, p.withSample(t, "12340 "), http.StatusOK)
	got := p.compareSample(t, p.withSample(t, strings.Repeat("12340 ", 2501)), http.StatusConflict)
	require.JSONEq(t, `{"error":"guard pack comparison failed"}`, got)
}
