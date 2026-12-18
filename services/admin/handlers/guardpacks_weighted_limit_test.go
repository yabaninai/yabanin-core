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
)

const (
	weightedLimitInventory = "12340"
	weightedLimitReserve   = "12341"
	weightedLimitCanary    = "synthetic_inventory_canary"
)

func TestGuardPacksWeightedPreviewDisplayLimit(t *testing.T) {
	root := t.TempDir()
	digest, rawHash := writeWeightedPackFixture(t, root)
	router, lifecycle, store := pinRouter(t, root)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)

	sample := strings.Repeat(weightedLimitInventory+";12342;", 101)
	w := simulateWeightedLimit(t, router, cookie, sample)
	assertWeightedDisplayTruncation(t, readWeightedPackPreview(t, w, "simulated", digest, rawHash), 101)
	assertWeightedPackUnchanged(t, router, lifecycle, store, cookie)
}

func TestGuardPacksWeightedPreviewGlobalLimit(t *testing.T) {
	root := t.TempDir()
	digest := writeWeightedLimitPack(t, root)
	router, lifecycle, store := pinRouter(t, root)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)

	for _, tc := range []struct {
		inventory string
		count     int
	}{
		{weightedLimitInventory, 5000},
		{weightedLimitReserve, 5001},
	} {
		w := simulateWeightedLimit(t, router, cookie, strings.Repeat(tc.inventory+";", tc.count))
		assertWeightedDisplayTruncation(t, readWeightedPackPreview(t, w, "simulated", digest, digest), tc.count)
		assertWeightedPackUnchanged(t, router, lifecycle, store, cookie)
	}

	atLimit := weightedLimitCanary + ";" + strings.Repeat(weightedLimitInventory+";", 5000) +
		strings.Repeat(weightedLimitReserve+";", 5000)
	w := simulateWeightedLimit(t, router, cookie, atLimit)
	assertWeightedDisplayTruncation(t, readWeightedPackPreview(t, w, "simulated", digest, digest), 10000)
	assertWeightedPackUnchanged(t, router, lifecycle, store, cookie)

	assertWeightedLimitConflict(t, simulateWeightedLimit(t, router, cookie, atLimit+weightedLimitReserve+";"))
	assertWeightedPackUnchanged(t, router, lifecycle, store, cookie)
}

func simulateWeightedLimit(t *testing.T, router http.Handler, cookie, sample string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]string{"pack_id": "synthetic.rules", "version": "1", "sample": sample})
	if err != nil {
		t.Fatal(err)
	}
	if len(body) > 128*1024 {
		t.Fatalf("simulate body is %d bytes, exceeds 128 KiB", len(body))
	}
	return guardPackRequest(t, router, http.MethodPost, gpSimulatePath, cookie, string(body))
}

func assertWeightedDisplayTruncation(t *testing.T, preview weightedPackPreview, total int) {
	t.Helper()
	if preview.TotalFindings != total || len(preview.Findings) != 100 || !preview.Truncated {
		t.Fatalf("simulation reports %d total, %d displayed, truncated=%t; want %d total, 100 displayed, truncated=true",
			preview.TotalFindings, len(preview.Findings), preview.Truncated, total)
	}
}

func assertWeightedLimitConflict(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusConflict {
		t.Fatalf("over-limit simulation = %d, want 409", w.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("over-limit simulation did not return a standalone JSON error: %v", err)
	}
	message := body["error"]
	if len(body) != 1 || !strings.HasPrefix(message, "guard pack simulation failed: ") {
		t.Error("over-limit simulation must return only a simulation error, not a partial preview")
	}
	for _, plaintext := range []string{weightedLimitCanary, weightedLimitInventory, weightedLimitReserve} {
		if strings.Contains(message, plaintext) || strings.Contains(w.Body.String(), plaintext) {
			t.Error("over-limit simulation returned sample plaintext")
		}
	}
}

func writeWeightedLimitPack(t *testing.T, root string) string {
	t.Helper()
	// Changing only the fourth weight makes 12341 pass instead of 12340.
	second := strings.NewReplacer(`"inventory"`, `"reserve"`, `[3,1,7,9]`, `[3,1,7,6]`).Replace(weightedDetectorJSON)
	detector := strings.TrimSuffix(weightedDetectorJSON, `]}`) + "," + strings.TrimPrefix(second, `{"rules":[`)
	manifest := fmt.Sprintf(`{"schema_version":"guardpacks.v2-preview.1","pack_id":"synthetic.rules","pack_version":"1",`+
		`"runtime_api":"guardrails.v1","files":[{"path":"detector.json","sha256":"%x"}]}`,
		sha256.Sum256([]byte(detector)))
	dir := filepath.Join(root, "synthetic.rules")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "detector.json"), []byte(detector), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(manifest)))
}
