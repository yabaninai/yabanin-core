package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/reireirei/yabanin/pkg/batchstore"
	"github.com/stretchr/testify/require"
)

func FuzzFileRoutesAdmission(f *testing.F) {
	const routes, modes = 5, 3
	for route := range uint8(routes) {
		for mode := range uint8(modes) {
			f.Add(route, mode, uint64(1))
		}
	}
	f.Fuzz(func(t *testing.T, route, mode uint8, id uint64) {
		file := fmt.Sprintf("/v1/files/file-%d", id)
		endpoints := [routes]struct{ method, path string }{
			{http.MethodPost, "/v1/files"},
			{http.MethodGet, "/v1/files"},
			{http.MethodGet, file},
			{http.MethodGet, file + "/content"},
			{http.MethodDelete, file},
		}
		gw := &gateway{}
		org := "org-fixture"
		status := http.StatusServiceUnavailable
		want := `{"error":{"type":"service_unavailable_error","message":"files API requires a database-backed gateway"}}`
		switch mode % modes {
		case 1:
			// No usable connection: a request without scope must stop before storage.
			gw.batchStore = new(batchstore.Store)
			org = ""
			status = http.StatusUnauthorized
			want = `{"error":{"type":"authentication_error","message":"org resolution failed"}}`
		case 2:
			gw.batchStore = batchStoreWithClosedPool(t)
			status = http.StatusInternalServerError
			want = `{"error":{"type":"api_error","message":"files store unavailable"}}`
			if route%routes == 0 {
				status = http.StatusBadRequest
				want = `{"error":{"type":"invalid_request_error","message":"multipart/form-data request required (fields: file, purpose)"}}`
			}
		}
		endpoint := endpoints[route%routes]
		rec := callJSON(t, batchTestRouter(gw), endpoint.method, endpoint.path, org, "")
		require.Equal(t, status, rec.Code)
		require.JSONEq(t, want, rec.Body.String())
	})
}

func FuzzFileUploadSpoolOnRejection(f *testing.F) {
	cases := [...]struct {
		purpose          string
		unavailableSpool bool
		status           int
		body             string
	}{
		{"", false, http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"missing purpose field"}}`},
		{"fine-tune", false, http.StatusBadRequest, `{"error":{"type":"invalid_request_error","message":"unsupported purpose; only \"batch\" uploads are supported","code":"unsupported_purpose"}}`},
		{"batch", false, http.StatusInternalServerError, `{"error":{"type":"api_error","message":"files store unavailable"}}`},
		{"batch", true, http.StatusInternalServerError, `{"error":{"type":"api_error","message":"upload spool unavailable"}}`},
	}
	for scenario := range cases {
		f.Add(uint8(scenario), []byte("line data"))
	}
	f.Fuzz(func(t *testing.T, scenario uint8, payload []byte) {
		fixture := cases[int(scenario)%len(cases)]
		dir := t.TempDir()
		previous := filesSpoolDir
		filesSpoolDir = dir
		t.Cleanup(func() { filesSpoolDir = previous })
		if fixture.unavailableSpool {
			filesSpoolDir = filepath.Join(dir, "missing")
		}
		gw := &gateway{batchStore: batchStoreWithClosedPool(t)}
		rec := uploadFile(t, batchTestRouter(gw), "org-fixture", "input.jsonl", fixture.purpose, payload[:min(len(payload), 1024)])
		require.Equal(t, fixture.status, rec.Code)
		require.JSONEq(t, fixture.body, rec.Body.String())
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, entries, "a rejected upload must not leave a spool file behind")
	})
}

func FuzzFileListLimit(f *testing.F) {
	f.Add(uint8(0), 0)
	f.Add(uint8(1), 0)
	for _, limit := range []int{-1, 1, 1000, 1001} {
		f.Add(uint8(2), limit)
	}
	f.Fuzz(func(t *testing.T, mode uint8, limit int) {
		raw := ""
		want := 100
		switch mode % 3 {
		case 1:
			raw = "invalid-" + strconv.Itoa(limit)
		case 2:
			raw = " " + strconv.Itoa(limit) + " "
			if limit > 0 {
				want = min(limit, 1000)
			}
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/files?limit="+url.QueryEscape(raw), nil)
		require.Equal(t, want, listLimit(req))
	})
}
