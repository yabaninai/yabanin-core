package handlers

// Every answer of the payload-disclosure routes stays out of caches — the
// denials included that the session, CSRF and permission gates write before
// a handler runs. The probes go through the production router.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	disclosureTestSessionKey = "test-secret-32-bytes-long-here!!"
	disclosureIssueBody      = `{"ttl_seconds":60,"org_id":"org-1","request_id":"req-1"}`
	disclosureGrantTarget    = "/api/root/payload-grants"
	disclosureDetailTarget   = "/api/organizations/org-1/requests/req-1"
)

// gateProbe builds a request for the production gates: session is "", "root"
// or "member", and csrf adds the cookie/header pair the CSRF gate accepts.
func gateProbe(t *testing.T, method, target, session string, csrf bool) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(disclosureIssueBody))
	switch session {
	case "root":
		cookie := makeSessionCookie(true, disclosureTestSessionKey)
		req.Header.Set("Cookie", cookie.Name+"="+cookie.Value)
	case "member":
		cookie := makeSessionCookie(false, disclosureTestSessionKey)
		req.Header.Set("Cookie", cookie.Name+"="+cookie.Value)
	}
	if csrf {
		req.Header.Set("Content-Type", "application/json")
		if cookie := req.Header.Get("Cookie"); cookie != "" {
			req.Header.Set("Cookie", cookie+"; yabanin_csrf_token=disclosure-csrf")
		} else {
			req.Header.Set("Cookie", "yabanin_csrf_token=disclosure-csrf")
		}
		req.Header.Set("X-CSRF-Token", "disclosure-csrf")
	}
	return req
}

func TestPayloadDisclosureRoutesAreNeverStored(t *testing.T) {
	h := New(newMockStore(), disclosureTestSessionKey, "", nil)
	t.Cleanup(h.Stop)
	router := h.SetupRouter()
	cases := []struct {
		name    string
		request *http.Request
		want    int
	}{
		{
			name:    "anonymous grant issuance",
			request: gateProbe(t, http.MethodPost, disclosureGrantTarget, "", true),
			want:    http.StatusUnauthorized,
		},
		{
			name:    "grant issuance without a CSRF token",
			request: gateProbe(t, http.MethodPost, disclosureGrantTarget, "root", false),
			want:    http.StatusForbidden,
		},
		{
			name:    "grant issuance by a non-root session",
			request: gateProbe(t, http.MethodPost, disclosureGrantTarget, "member", true),
			want:    http.StatusForbidden,
		},
		{
			name:    "anonymous detail read",
			request: gateProbe(t, http.MethodGet, disclosureDetailTarget, "", false),
			want:    http.StatusUnauthorized,
		},
		{
			name:    "detail read by a session without the org permission",
			request: gateProbe(t, http.MethodGet, disclosureDetailTarget, "member", false),
			want:    http.StatusForbidden,
		},
		// Positive controls: the same two routes answer root through every
		// gate, so the denials above come from the gates, not from an
		// unrouted path.
		{
			name:    "root grant issuance",
			request: gateProbe(t, http.MethodPost, disclosureGrantTarget, "root", true),
			want:    http.StatusCreated,
		},
		{
			name:    "root detail read",
			request: gateProbe(t, http.MethodGet, disclosureDetailTarget, "root", false),
			want:    http.StatusOK,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, tc.request)

			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			require.Equal(t, "no-store", rec.Result().Header.Get("Cache-Control"))
		})
	}
}

// The rate limiter answers before any session, CSRF or permission gate runs,
// so its 429 carries the header only because the marking runs ahead of it.
func TestPayloadDisclosureRateLimitDenialIsNeverStored(t *testing.T) {
	h := New(newMockStore(), disclosureTestSessionKey, "", nil)
	t.Cleanup(h.Stop)
	h.rateLimiter.Stop()
	h.rateLimiter = newRateLimiter(0, time.Minute)
	router := h.SetupRouter()
	denials := []struct {
		name, method, target string
		csrf                 bool
	}{
		{name: "grant issuance", method: http.MethodPost, target: disclosureGrantTarget, csrf: true},
		{name: "detail read", method: http.MethodGet, target: disclosureDetailTarget},
	}
	for _, tc := range denials {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, gateProbe(t, tc.method, tc.target, "root", tc.csrf))

			require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
			require.Equal(t, "no-store", rec.Result().Header.Get("Cache-Control"))
		})
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, gateProbe(t, http.MethodGet, "/api/organizations/org-1/requests", "root", false))

	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	require.Empty(t, rec.Result().Header.Get("Cache-Control"), "the limiter's own 429 carries no header: the marking belongs to the two routes")
}

// The marking follows the production routing, not a path prefix: the
// sibling reads the tree prefers over the detail route are left alone.
func TestPayloadDisclosureNoStoreIsBoundToItsRoutes(t *testing.T) {
	h := New(newMockStore(), disclosureTestSessionKey, "", nil)
	t.Cleanup(h.Stop)
	router := h.SetupRouter()
	for _, target := range []string{
		"/api/organizations/org-1/requests",
		"/api/organizations/org-1/requests/stats",
		"/api/organizations/org-1/requests/archive-search",
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, gateProbe(t, http.MethodGet, target, "root", false))

		require.Equal(t, http.StatusOK, rec.Code, "the sibling read must really be routed: %s", target)
		require.Empty(t, rec.Result().Header.Get("Cache-Control"), "only the disclosure routes are marked: %s", target)
	}
}
