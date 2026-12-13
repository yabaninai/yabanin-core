package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMountedRequestExportIsNeverStored(t *testing.T) {
	h := New(newMockStore(), disclosureTestSessionKey, "", nil)
	t.Cleanup(h.Stop)
	router := h.SetupRouter()

	for _, tc := range []struct {
		name    string
		session string
		status  int
	}{
		{name: "authenticated export", session: "root", status: http.StatusOK},
		{name: "unauthenticated refusal", status: http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, gateProbe(t, http.MethodGet, "/api/organizations/org-1/requests/export", tc.session, false))

			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Equal(t, "no-store", rec.Result().Header.Get("Cache-Control"))
			if tc.status == http.StatusOK {
				require.Equal(t, "application/x-ndjson", rec.Result().Header.Get("Content-Type"))
				require.NotEmpty(t, rec.Body.Bytes(), "the mounted export route must stream its synthetic fixture")
			}
		})
	}

	list := httptest.NewRecorder()
	router.ServeHTTP(list, gateProbe(t, http.MethodGet, "/api/organizations/org-1/requests", "root", false))
	require.Equal(t, http.StatusOK, list.Code, list.Body.String())
	require.Empty(t, list.Result().Header.Get("Cache-Control"), "the sibling list route is not part of the export no-store policy")
}

func TestMountedRequestExportRateLimitRefusalIsNeverStored(t *testing.T) {
	h := New(newMockStore(), disclosureTestSessionKey, "", nil)
	t.Cleanup(h.Stop)
	h.rateLimiter.Stop()
	h.rateLimiter = newRateLimiter(0, time.Minute)
	router := h.SetupRouter()

	for _, path := range []string{
		"/api/organizations/org-1/requests/export",
		"/api/organizations/org-1/requests",
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, gateProbe(t, http.MethodGet, path, "root", false))

		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		if path == "/api/organizations/org-1/requests/export" {
			require.Equal(t, "no-store", rec.Result().Header.Get("Cache-Control"))
		} else {
			require.Empty(t, rec.Result().Header.Get("Cache-Control"), "the limiter refusal on the sibling list remains unchanged")
		}
	}
}
