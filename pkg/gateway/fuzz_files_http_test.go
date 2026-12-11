package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/batchstore"
	"github.com/stretchr/testify/require"
)

func fuzzSeedFileRoutesAdmission(f *fuzzSeedRegistrar) {
	const routes, modes = 5, 3
	for route := range uint8(routes) {
		for mode := range uint8(modes) {
			f.Add(route, mode, uint64(1))
		}
	}
	f.Fuzz(func(t *testing.T, route, mode uint8, id uint64) {
		t.Helper()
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

func fuzzSeedFileUploadSpoolOnRejection(f *fuzzSeedRegistrar) {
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
		t.Helper()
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

func fuzzSeedFileUploadTruncatedPart(f *fuzzSeedRegistrar) {
	f.Add(false, []byte("incomplete file"))
	f.Add(true, []byte("incomplete purpose"))
	f.Fuzz(func(t *testing.T, purposePart bool, payload []byte) {
		t.Helper()
		disposition := `name="file"; filename="input.jsonl"`
		want := "unreadable file part"
		if purposePart {
			disposition = `name="purpose"`
			want = "unreadable purpose field"
		}
		dir := t.TempDir()
		previous := filesSpoolDir
		filesSpoolDir = dir
		t.Cleanup(func() { filesSpoolDir = previous })

		// Hex keeps fuzzed bytes from introducing a delimiter. Keep purpose
		// below the 256-byte read cap so the missing boundary is observed.
		body := fmt.Sprintf("--fixture\r\nContent-Disposition: form-data; %s\r\n\r\n%x", disposition, payload[:min(len(payload), 64)])
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/files", strings.NewReader(body))
		req.Header.Set("Content-Type", "multipart/form-data; boundary=fixture")
		req.Header.Set("X-Org-Id", "org-fixture")
		// Truncated uploads must be rejected before accessing the store.
		gw := &gateway{batchStore: new(batchstore.Store)}
		rec := httptest.NewRecorder()
		batchTestRouter(gw).ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.JSONEq(t, fmt.Sprintf(`{"error":{"type":"invalid_request_error","message":%q}}`, want), rec.Body.String())
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, entries, "an incomplete file part must not leave a spool file behind")
	})
}

func fuzzSeedFileUploadMalformedNextPart(f *fuzzSeedRegistrar) {
	f.Add([]byte("a complete file part"))
	f.Fuzz(func(t *testing.T, payload []byte) {
		t.Helper()
		dir := t.TempDir()
		previous := filesSpoolDir
		filesSpoolDir = dir
		t.Cleanup(func() { filesSpoolDir = previous })

		// The first part ends cleanly; only the next part's header is malformed.
		body := fmt.Sprintf("--fixture\r\nContent-Disposition: form-data; name=\"file\"; filename=\"input.jsonl\"\r\n\r\n%x\r\n--fixture\r\ninvalid-header\r\n\r\nignored\r\n--fixture--\r\n",
			payload[:min(len(payload), 64)])
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/files", strings.NewReader(body))
		req.Header.Set("Content-Type", "multipart/form-data; boundary=fixture")
		req.Header.Set("X-Org-Id", "org-fixture")
		rec := httptest.NewRecorder()
		gw := &gateway{batchStore: new(batchstore.Store)}
		batchTestRouter(gw).ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		var response struct {
			Error struct{ Type, Message string }
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		require.Equal(t, "invalid_request_error", response.Error.Type)
		require.True(t, strings.HasPrefix(response.Error.Message, "malformed multipart body:"), response.Error.Message)
		require.Empty(t, spoolDirList(t, dir), "malformed headers must discard the preceding completed spool")
	})
}

func fuzzSeedFileSpoolReadBack(f *fuzzSeedRegistrar) {
	for mode := range uint8(3) {
		f.Add(mode, []byte("spooled data\x00"))
	}
	f.Fuzz(func(t *testing.T, mode uint8, payload []byte) {
		t.Helper()
		payload = payload[:min(len(payload), 1024)]
		root, err := os.OpenRoot(t.TempDir())
		require.NoError(t, err)
		defer func() { require.NoError(t, root.Close()) }()
		switch mode % 3 {
		case 0:
			file, err := root.Create("spool")
			require.NoError(t, err)
			defer func() { require.NoError(t, file.Close()) }()
			_, err = file.Write(payload)
			require.NoError(t, err)
			got, err := (&filesSpool{file: file}).readBack()
			require.NoError(t, err)
			require.True(t, bytes.Equal(payload, got), "read-back must start from the beginning")
		case 1:
			file, err := root.Create("spool")
			require.NoError(t, err)
			require.NoError(t, file.Close())
			got, err := (&filesSpool{file: file}).readBack()
			require.ErrorContains(t, err, "rewind upload spool:")
			require.ErrorIs(t, err, os.ErrClosed)
			require.Nil(t, got)
		case 2:
			// A write-only regular file allows Seek but rejects Read.
			file, err := root.OpenFile("spool", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			require.NoError(t, err)
			defer func() { require.NoError(t, file.Close()) }()
			got, err := (&filesSpool{file: file}).readBack()
			require.ErrorContains(t, err, "read upload spool:")
			require.Nil(t, got)
		}
	})
}

func fuzzSeedFileUploadEnvelopeRejection(f *fuzzSeedRegistrar) {
	cases := [...]struct {
		fields    []string
		limitBody bool
		status    int
		body      string
	}{
		{[]string{"unrecognized", "purpose"}, false, http.StatusBadRequest, `{"type":"invalid_request_error","message":"missing file part"}`},
		{[]string{"file", "file", "purpose"}, false, http.StatusBadRequest, `{"type":"invalid_request_error","message":"multiple file parts"}`},
		{[]string{"file", "purpose"}, true, http.StatusRequestEntityTooLarge, `{"type":"invalid_request_error","message":"file exceeds the maximum size of 100 MiB","code":"file_too_large"}`},
	}
	for scenario := range cases {
		f.Add(uint8(scenario), []byte("file bytes"))
	}
	f.Fuzz(func(t *testing.T, scenario uint8, data []byte) {
		t.Helper()
		fixture := cases[int(scenario)%len(cases)]
		dir := t.TempDir()
		previous := filesSpoolDir
		filesSpoolDir = dir
		t.Cleanup(func() { filesSpoolDir = previous })

		body, contentType, capBytes := fileUploadEnvelope(t, fixture.fields, data[:min(len(data), 64)])
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/files", body)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("X-Org-Id", "org-fixture")
		rec := httptest.NewRecorder()
		if fixture.limitBody {
			req.Body = http.MaxBytesReader(rec, req.Body, capBytes)
		}
		// These errors must be returned before there is any database access.
		gw := &gateway{batchStore: new(batchstore.Store)}
		batchTestRouter(gw).ServeHTTP(rec, req)
		require.Equal(t, fixture.status, rec.Code)
		require.JSONEq(t, `{"error":`+fixture.body+`}`, rec.Body.String())
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, entries, "rejecting an envelope must discard all spooled bytes")
	})
}

func fileUploadEnvelope(t *testing.T, fields []string, data []byte) (*bytes.Buffer, string, int64) {
	t.Helper()
	body := new(bytes.Buffer)
	mw := multipart.NewWriter(body)
	var capBytes int64
	for _, field := range fields {
		if field != "file" {
			require.NoError(t, mw.WriteField(field, "batch"))
			continue
		}
		part, err := mw.CreateFormFile("file", "input.jsonl")
		require.NoError(t, err)
		// Cut the capped request inside the file payload, not its headers.
		capBytes = int64(body.Len() + 8)
		_, err = fmt.Fprintf(part, "fixture file bytes %x", data)
		require.NoError(t, err)
	}
	require.NoError(t, mw.Close())
	return body, mw.FormDataContentType(), capBytes
}

func fuzzSeedFileStoreErrorWire(f *fuzzSeedRegistrar) {
	cases := [...]struct {
		cause  error
		status int
		body   string
	}{
		{batchstore.ErrNotFound, http.StatusNotFound, `{"type":"not_found_error","message":"file not found"}`},
		{batchstore.ErrFileTooLarge, http.StatusRequestEntityTooLarge, `{"type":"invalid_request_error","message":"file exceeds the maximum size of 100 MiB","code":"file_too_large"}`},
		{errors.New("internal store error"), http.StatusInternalServerError, `{"type":"api_error","message":"files store unavailable"}`},
	}
	for scenario := range cases {
		f.Add(uint8(scenario), "private-store-detail")
	}
	f.Fuzz(func(t *testing.T, scenario uint8, detail string) {
		t.Helper()
		fixture := cases[int(scenario)%len(cases)]
		rec := httptest.NewRecorder()
		writeFilesStoreError(rec, fmt.Errorf("store detail %q: %w", detail, fixture.cause))
		require.Equal(t, fixture.status, rec.Code)
		require.JSONEq(t, `{"error":`+fixture.body+`}`, rec.Body.String())
	})
}

func fuzzSeedFileObjectResponse(f *fuzzSeedRegistrar) {
	f.Add(uint32(0), false)
	f.Add(uint32(15), true)
	f.Fuzz(func(t *testing.T, size uint32, invalid bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		if invalid {
			writeJSONOK(rec, json.RawMessage(`{"unfinished":`))
			require.Equal(t, http.StatusInternalServerError, rec.Code)
			require.JSONEq(t, `{"error":{"type":"api_error","message":"serialization failed"}}`, rec.Body.String())
			return
		}
		writeFileObject(rec, &batchstore.File{
			ID: "file-fixture", Bytes: int64(size), Filename: "input.jsonl", Purpose: "batch",
			CreatedAt: time.Unix(10, 0), ExpiresAt: time.Unix(20, 0),
		})
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		require.JSONEq(t, fmt.Sprintf(`{"id":"file-fixture","object":"file","bytes":%d,
			"created_at":10,"expires_at":20,"filename":"input.jsonl","purpose":"batch","status":"uploaded"}`, size), rec.Body.String())
	})
}

func fuzzSeedFileListLimit(f *fuzzSeedRegistrar) {
	f.Add(uint8(0), 0)
	f.Add(uint8(1), 0)
	for _, limit := range []int{-1, 1, 1000, 1001} {
		f.Add(uint8(2), limit)
	}
	f.Fuzz(func(t *testing.T, mode uint8, limit int) {
		t.Helper()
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
