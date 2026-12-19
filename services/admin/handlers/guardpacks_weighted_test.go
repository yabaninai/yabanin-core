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

	"github.com/reireirei/yabanin/pkg/guardhooks"
)

const (
	weightedDetectorJSON = `{"rules":[{"rule_id":"inventory","rule_version":"1","category":"secret","pattern":"\\b[0-9]{5}\\b","weighted_digits":[{"weights":[3,1,7,9],"modulus":13,"remainder":10}]}]}`
	weightedPackIdentity = `{"pack_id":"synthetic.rules","version":"1"}`
	weightedPackSample   = "Ω 12340 12341"
)

func TestGuardPacksWeightedPreview(t *testing.T) {
	root := t.TempDir()
	digest, rawHash := writeWeightedPackFixture(t, root)
	router, lifecycle, store := pinRouter(t, root)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	simulation := fmt.Sprintf(`{"pack_id":"synthetic.rules","version":"1","sample":%q}`, weightedPackSample)

	assertWeightedPackListed(t, guardPackRequest(t, router, http.MethodGet, gpListPath, cookie, ""))
	validate := guardPackRequest(t, router, http.MethodPost, gpValidatePath, cookie, weightedPackIdentity)
	if preview := readWeightedPackPreview(t, validate, "valid", digest, rawHash); preview.Detectors != 1 {
		t.Errorf("validated detector count = %d, want 1", preview.Detectors)
	}
	simulate := guardPackRequest(t, router, http.MethodPost, gpSimulatePath, cookie, simulation)
	assertWeightedPackFinding(t, readWeightedPackPreview(t, simulate, "simulated", digest, rawHash))
	assertWeightedPackUnchanged(t, router, lifecycle, store, cookie)

	t.Run("changed weights fail digest verification", func(t *testing.T) {
		changed := strings.Replace(weightedDetectorJSON, `"weights":[3,1,7,9]`, `"weights":[4,1,7,9]`, 1)
		path := filepath.Join(root, "synthetic.rules", "detector.json")
		if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
			t.Fatal(err)
		}
		activation := fmt.Sprintf(`{"pack_id":"synthetic.rules","version":"1","expected_manifest_sha256":%q}`, rawHash)
		for _, tc := range []struct{ path, body string }{
			{gpValidatePath, weightedPackIdentity},
			{gpSimulatePath, simulation},
			{gpActivatePath, activation},
		} {
			w := guardPackRequest(t, router, http.MethodPost, tc.path, cookie, tc.body)
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "sha256 mismatch") {
				t.Errorf("%s with changed weights = %d %s, want 409 for a SHA-256 mismatch", tc.path, w.Code, w.Body)
			}
		}
		assertWeightedPackUnchanged(t, router, lifecycle, store, cookie)
	})
}

func writeWeightedPackFixture(t *testing.T, root string) (digest, rawHash string) {
	t.Helper()
	dir := filepath.Join(root, "synthetic.rules")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	canonical := fmt.Sprintf(`{"schema_version":"guardpacks.v2-preview.1","pack_id":"synthetic.rules","pack_version":"1",`+
		`"runtime_api":"guardrails.v1","files":[{"path":"detector.json","sha256":"%x"}]}`,
		sha256.Sum256([]byte(weightedDetectorJSON)))
	// Trailing whitespace distinguishes the raw manifest pin from the canonical digest.
	manifest := canonical + "\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "detector.json"), []byte(weightedDetectorJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(canonical))), fmt.Sprintf("%x", sha256.Sum256([]byte(manifest)))
}

func assertWeightedPackListed(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	type row struct {
		Dir         string `json:"dir"`
		PackID      string `json:"pack_id"`
		PackVersion string `json:"pack_version"`
		Files       int    `json:"files"`
		Error       string `json:"error"`
	}
	var body struct {
		Packs []row `json:"packs"`
	}
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d %s, want 200", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	want := row{Dir: "synthetic.rules", PackID: "synthetic.rules", PackVersion: "1", Files: 1}
	if len(body.Packs) != 1 || body.Packs[0] != want {
		t.Errorf("listed packs = %+v, want [%+v]", body.Packs, want)
	}
}

type weightedPackPreview struct {
	Status         string `json:"status"`
	PackID         string `json:"pack_id"`
	PackVersion    string `json:"pack_version"`
	Digest         string `json:"digest"`
	ManifestSHA256 string `json:"manifest_sha256"`
	Detectors      int    `json:"detectors"`
	TotalFindings  int    `json:"total_findings"`
	Truncated      bool   `json:"truncated"`
	Findings       []struct {
		Detector string `json:"detector"`
		Category string `json:"category"`
		Start    int    `json:"start"`
		End      int    `json:"end"`
	} `json:"findings"`
}

func readWeightedPackPreview(t *testing.T, w *httptest.ResponseRecorder, status, digest, rawHash string) weightedPackPreview {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("preview %q = %d %s, want 200", status, w.Code, w.Body)
	}
	var body weightedPackPreview
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Status != status || body.PackID != "synthetic.rules" || body.PackVersion != "1" {
		t.Errorf("preview identity = %q %s@%s, want %q synthetic.rules@1", body.Status, body.PackID, body.PackVersion, status)
	}
	if body.Digest != digest || body.ManifestSHA256 != rawHash {
		t.Errorf("preview digests = %q / %q, want %q / %q (canonical / raw)", body.Digest, body.ManifestSHA256, digest, rawHash)
	}
	return body
}

func assertWeightedPackFinding(t *testing.T, preview weightedPackPreview) {
	t.Helper()
	if preview.TotalFindings != 1 || preview.Truncated || len(preview.Findings) != 1 {
		t.Fatalf("simulation = %+v, want exactly one untruncated finding", preview)
	}
	f := preview.Findings[0]
	if f.Detector != "pack:synthetic.rules:inventory" || f.Category != "secret" || f.Start != 3 || f.End != 8 {
		t.Errorf("finding = %+v, want synthetic.rules secret at byte span [3,8)", f)
	}
}

func assertWeightedPackUnchanged(t *testing.T, router http.Handler, lifecycle *guardhooks.PackLifecycle, store *pinStore, cookie string) {
	t.Helper()
	if current, previous := store.snapshot(); store.writes != 0 || current != "" || previous != "" {
		t.Errorf("durable writes = %d, active/previous = %q/%q; want no writes or selections", store.writes, current, previous)
	}
	if staged := lifecycle.StagedVersion(); staged != "" {
		t.Errorf("staged version = %q, want none", staged)
	}
	if _, _, err := lifecycle.ActiveHook().Apply(weightedPackSample); err != nil {
		t.Errorf("unactivated hook rejected the sample: %v", err)
	}
	audit := guardPackRequest(t, router, http.MethodGet, "/api/audit-logs?page=1&page_size=50", cookie, "")
	if audit.Code != http.StatusOK || strings.Contains(audit.Body.String(), `"resource":"guard_pack"`) {
		t.Errorf("audit = %d %s, want 200 with no guard-pack entries", audit.Code, audit.Body)
	}
}
