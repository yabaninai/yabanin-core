package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	mc4SessionKey = "mc4-session-key"
	mc4Bearer     = "Bearer yag_fixture" // #nosec G101 -- synthetic agent key used to assert rejection.
	mc4CSRFValue  = "mc4-csrf"
)

func TestMC4MountedGuards(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, body string
		session                  *http.Cookie
		headers                  map[string]string
		status                   int
	}{
		{name: "root-list-unwired", method: "GET", path: mc4Path, session: mc4RootCookie(), status: 503},
		{name: "root-delete-unwired", method: "DELETE", path: mc4DeletePath, session: mc4RootCookie(), headers: mc4CSRF(), body: mc4Confirmation, status: 503},
		{name: "non-root-list", method: "GET", path: mc4Path, session: makeSessionCookie(false, mc4SessionKey), status: 403},
		{name: "non-root-delete", method: "DELETE", path: mc4DeletePath, session: makeSessionCookie(false, mc4SessionKey), headers: mc4CSRF(), body: mc4Confirmation, status: 403},
		{name: "no-session-list", method: "GET", path: mc4Path, status: 401},
		{name: "no-session-delete", method: "DELETE", path: mc4DeletePath, headers: mc4CSRF(), body: mc4Confirmation, status: 401},
		{name: "agent-key-list", method: "GET", path: mc4Path, headers: map[string]string{"Authorization": mc4Bearer}, status: 401},
		{name: "agent-key-delete", method: "DELETE", path: mc4DeletePath, headers: map[string]string{"Authorization": mc4Bearer, "X-CSRF-Token": mc4CSRFValue}, body: mc4Confirmation, status: 401},
		{name: "missing-csrf", method: "DELETE", path: mc4DeletePath, session: mc4RootCookie(), body: mc4Confirmation, status: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newMockStore()
			h := New(s, mc4SessionKey, "", nil)
			t.Cleanup(h.Stop)
			w := serveMC4(h.SetupRouter(), newMC4Request(t, tc.method, tc.path, tc.body, tc.session, tc.headers))
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.Zero(t, s.auditRecordCount())
		})
	}
}

func TestMC4DeleteReceivesOrgScope(t *testing.T) {
	r := newMC4Request(t, "DELETE", mc4DeletePath, mc4Confirmation, mc4RootCookie(), mc4CSRF())
	var scope string
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { scope = OrgScopeFromRequest(r) })
	h := New(newMockStore(), mc4SessionKey, "", nil)
	t.Cleanup(h.Stop)
	w := serveMC4(h.sessionAuthMiddleware()(OrgScopeMiddleware(next)), r)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, mc4Org, scope)
}

const mc4DeletePath = mc4Path + "/bridge/agent-1"
const mc4Confirmation = `{"confirmation":"bridge/agent-1"}`

func mc4RootCookie() *http.Cookie { return makeSessionCookie(true, mc4SessionKey) }

func mc4CSRF() map[string]string { return map[string]string{"X-CSRF-Token": mc4CSRFValue} }

func newMC4Request(t *testing.T, method, path, body string, session *http.Cookie, headers map[string]string) *http.Request {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if session != nil {
		r.AddCookie(session)
	}
	r.AddCookie(&http.Cookie{Name: "yabanin_csrf_token", Value: mc4CSRFValue, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	r.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	return r
}

func serveMC4(router http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}
