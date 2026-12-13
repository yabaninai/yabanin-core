package cli

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/batchstore"
	"github.com/stretchr/testify/require"
)

func fuzzSeedBatchRoutesRejectMissingScope(f *fuzzSeedRegistrar) {
	const routes = 5
	for route := range uint8(routes) {
		f.Add(route, false, `{"input_file_id":"file-1"}`)
		f.Add(route, true, "not JSON")
	}
	f.Fuzz(func(t *testing.T, route uint8, configured bool, body string) {
		t.Helper()
		endpoints := [routes]struct{ method, path string }{
			{http.MethodPost, "/v1/batches"},
			{http.MethodGet, "/v1/batches"},
			{http.MethodGet, "/v1/batches/batch-1"},
			{http.MethodPost, "/v1/batches/batch-1/cancel"},
			{http.MethodGet, "/v1/batches/batch-1/results"},
		}
		gw := &gateway{}
		org := "org-1"
		if configured {
			// A zero-value store makes any unexpected database access fail the test.
			gw.batchStore = new(batchstore.Store)
			org = ""
		}
		endpoint := endpoints[route%routes]
		rec := callJSON(t, batchTestRouter(gw), endpoint.method, endpoint.path, org, body)
		if configured {
			require.Equal(t, http.StatusUnauthorized, rec.Code)
			require.JSONEq(t, `{"error":{"type":"authentication_error","message":"org resolution failed"}}`, rec.Body.String())
			return
		}
		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		require.JSONEq(t, `{"error":{"type":"service_unavailable_error","message":"batch API requires a database-backed gateway"}}`, rec.Body.String())
	})
}

func fuzzSeedBatchCreateRejectsInvalidBody(f *fuzzSeedRegistrar) {
	f.Add(uint8(0), uint64(1))
	f.Add(uint8(1), uint64(2))
	f.Add(uint8(2), uint64(3))
	f.Fuzz(func(t *testing.T, scenario uint8, id uint64) {
		t.Helper()
		gw := &gateway{batchStore: new(batchstore.Store)}
		body, want := invalidBatchCreateBody(scenario, id)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/batches", body)
		req.Header.Set("X-Org-Id", "org-1")
		rec := httptest.NewRecorder()
		batchTestRouter(gw).ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.JSONEq(t, fmt.Sprintf(`{"error":{"type":"invalid_request_error","message":%q}}`, want), rec.Body.String())
	})
}

func invalidBatchCreateBody(scenario uint8, id uint64) (io.Reader, string) {
	switch scenario % 3 {
	case 0:
		return strings.NewReader(fmt.Sprintf(`{"input_file_id":%d}`, id)), "input_file_id is required"
	case 1:
		return strings.NewReader(fmt.Sprintf(`{"metadata":{"job":%d}}`, id)), "input_file_id is required"
	default:
		return iotest.ErrReader(io.ErrUnexpectedEOF), "unreadable request body"
	}
}

func fuzzSeedBatchStoreErrorWire(f *fuzzSeedRegistrar) {
	cases := [...]struct {
		err    error
		status int
		body   string
	}{
		{batchstore.ErrNotFound, http.StatusNotFound, `{"type":"not_found_error","message":"file not found"}`},
		{batchstore.ErrTooManyLines, http.StatusBadRequest, `{"type":"invalid_request_error","message":"batch exceeds the maximum of 1000 requests","code":"too_many_requests_in_batch"}`},
		{batchstore.ErrUnsupportedEndpoint, http.StatusBadRequest, `{"type":"invalid_request_error","message":"only /v1/chat/completions batches are supported","code":"unsupported_endpoint"}`},
		{batchstore.ErrBadLine, http.StatusBadRequest, `{"type":"invalid_request_error","message":"input file is not a valid batch file for this endpoint","code":"invalid_batch_file"}`},
		{batchstore.ErrBatchTerminal, http.StatusConflict, `{"type":"invalid_request_error","message":"batch is already in a terminal state","code":"batch_already_terminal"}`},
		{errors.New("internal store detail"), http.StatusInternalServerError, `{"type":"api_error","message":"batch store unavailable"}`},
	}
	for scenario := range cases {
		f.Add(uint8(scenario), "private-store-detail")
	}
	f.Fuzz(func(t *testing.T, scenario uint8, detail string) {
		t.Helper()
		test := cases[int(scenario)%len(cases)]
		rec := httptest.NewRecorder()
		writeBatchesStoreError(rec, fmt.Errorf("store detail %q: %w", detail, test.err), "file-1")
		require.Equal(t, test.status, rec.Code)
		require.JSONEq(t, `{"error":`+test.body+`}`, rec.Body.String())
	})
}

func fuzzSeedBatchRoutesFailWhenStoreUnavailable(f *fuzzSeedRegistrar) {
	const routes = 5
	for route := range uint8(routes) {
		f.Add(route, false, uint64(1))
	}
	f.Add(uint8(0), true, uint64(2))
	f.Fuzz(func(t *testing.T, route uint8, explicitEndpoint bool, id uint64) {
		t.Helper()
		endpoints := [routes]struct{ method, path string }{
			{http.MethodPost, "/v1/batches"},
			{http.MethodGet, "/v1/batches"},
			{http.MethodGet, "/v1/batches/batch-1"},
			{http.MethodPost, "/v1/batches/batch-1/cancel"},
			{http.MethodGet, "/v1/batches/batch-1/results"},
		}
		gw := &gateway{batchStore: batchStoreWithClosedPool(t)}
		body := fmt.Sprintf(`{"input_file_id":"file-%d"}`, id)
		if explicitEndpoint {
			body = fmt.Sprintf(`{"input_file_id":"file-%d","endpoint":"/v1/chat/completions"}`, id)
		}
		endpoint := endpoints[route%routes]
		rec := callJSON(t, batchTestRouter(gw), endpoint.method, endpoint.path, "org-1", body)
		require.Equal(t, http.StatusInternalServerError, rec.Code)
		require.JSONEq(t, `{"error":{"type":"api_error","message":"batch store unavailable"}}`, rec.Body.String())
	})
}

func batchStoreWithClosedPool(t *testing.T) *batchstore.Store {
	t.Helper()
	config, err := pgxpool.ParseConfig("postgresql://fixture@127.0.0.1:1/fixture")
	require.NoError(t, err)
	config.MinConns = 0
	config.MinIdleConns = 0
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	// A closed real pool fails acquisition immediately without a database.
	pool.Close()
	return batchstore.NewStore(pool, nil)
}
