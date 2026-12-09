package cli

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/reireirei/yabanin/pkg/batchstore"
	"github.com/stretchr/testify/require"
)

func FuzzBatchStoreAdmission(f *testing.F) {
	f.Add(false, "org-1")
	f.Add(true, "")
	f.Add(true, "org-1")
	f.Fuzz(func(t *testing.T, configured bool, org string) {
		gw := &gateway{}
		if configured {
			gw.batchStore = new(batchstore.Store)
		}
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/batches", nil)
		req.Header.Set("X-Org-Id", org)
		rec := httptest.NewRecorder()

		store, resolvedOrg, ok := gw.batchesStoreOr503(rec, req)
		switch {
		case !configured:
			assertBatchAdmissionDenied(t, rec, store, resolvedOrg, ok, http.StatusServiceUnavailable,
				`{"error":{"type":"service_unavailable_error","message":"batch API requires a database-backed gateway"}}`)
		case org == "":
			assertBatchAdmissionDenied(t, rec, store, resolvedOrg, ok, http.StatusUnauthorized,
				`{"error":{"type":"authentication_error","message":"org resolution failed"}}`)
		default:
			require.True(t, ok)
			require.Same(t, gw.batchStore, store)
			require.Equal(t, org, resolvedOrg)
			require.Empty(t, rec.Body.String())
		}
	})
}

func assertBatchAdmissionDenied(t *testing.T, rec *httptest.ResponseRecorder, store *batchstore.Store, org string, ok bool, status int, body string) {
	t.Helper()
	require.False(t, ok)
	require.Nil(t, store)
	require.Empty(t, org)
	require.Equal(t, status, rec.Code)
	require.JSONEq(t, body, rec.Body.String())
}
