package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/auth"
	"github.com/reireirei/yabanin/pkg/mcpagg"
)

const (
	mc4Path       = "/api/organizations/org-1/mcp/user-credentials"
	mc4Token      = "yag_test-agent-one"
	mc4OtherToken = "yag_test-agent-two"
	mc4Canary     = "fixture-secret-canary-8rX2"
)

type mc4Credential struct {
	id, secret string
}

type mc4MemStore struct {
	*mcpTestStore
	rows    map[string]mc4Credential
	active  bool
	access  int
	bumped  []string
	journal *mockStore
}

func (s *mc4MemStore) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	return mc4Scan(func(dest ...any) error {
		if !s.active || !strings.Contains(sql, "FROM agent_keys") {
			return pgx.ErrNoRows
		}
		agent := map[string]string{auth.HashKey(mc4Token): "agent-1", auth.HashKey(mc4OtherToken): "agent-2"}[args[0].(string)]
		if agent == "" {
			return pgx.ErrNoRows
		}
		*dest[0].(*string), *dest[1].(*string) = agent, "org-1"
		*dest[2].(**time.Time) = nil
		return nil
	})
}

type mc4Scan func(...any) error

func (f mc4Scan) Scan(dest ...any) error { return f(dest...) }

func (s *mc4MemStore) SetMCPCredsVersion(_ context.Context, org string, _ int64) error {
	s.bumped = append(s.bumped, org)
	return nil
}

func (s *mc4MemStore) ListOwnMCPUserCredentials(_ context.Context, org, agent string) ([]adminstore.MCPUserCredentialMetadata, error) {
	s.access++
	var rows []adminstore.MCPUserCredentialMetadata
	for _, name := range []string{"bridge", "other"} {
		g := s.grants[grantKey(org, name, agent)]
		row, ok := s.rows[org+"/"+agent+"/"+name]
		if !ok || g == nil || !g.Enabled {
			continue
		}
		meta := adminstore.MCPUserCredentialMetadata{
			ID: row.id, Name: name, CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		if name == "other" {
			expires := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
			meta.ExpiresAt = &expires
		}
		rows = append(rows, meta)
	}
	s.grants[grantKey("org-1", "bridge", "agent-2")] = &mcpagg.Grant{
		OrgID: "org-1", AgentID: "agent-2", ServerName: "bridge", Enabled: true,
	}
	return rows, nil
}

func (s *mc4MemStore) DeleteOwnMCPUserCredential(_ context.Context, org, server, agent string) (string, error) {
	s.access++
	key := org + "/" + agent + "/" + server
	row, ok := s.rows[key]
	if !ok {
		return "", adminstore.ErrNotFound
	}
	delete(s.rows, key)
	return row.id, nil
}

func newMC4Fixture(t *testing.T) (http.Handler, *mc4MemStore) {
	t.Helper()
	s := &mc4MemStore{
		mcpTestStore: newMCPTestStore(),
		active:       true,
		journal:      newMockStore(),
		rows: map[string]mc4Credential{
			"org-1/agent-1/bridge": {"cred-one", mc4Canary},
			"org-1/agent-1/other":  {"cred-two", "fixture-second-secret"},
			"org-1/agent-2/bridge": {"cred-foreign", "fixture-foreign-secret"},
			"org-2/agent-9/bridge": {"cred-other-org", "fixture-other-org-secret"},
		},
	}
	for _, name := range []string{"bridge", "other"} {
		s.grants[grantKey("org-1", name, "agent-1")] = &mcpagg.Grant{
			OrgID: "org-1", AgentID: "agent-1", ServerName: name, Enabled: true,
		}
	}
	h := New(s.journal, "mc4-session-key", "", nil)
	h.SetMCPStore(mcpagg.NewStore(s.mcpTestStore), nil)
	h.SetMCPUserCredentialStore(s, s, s)
	t.Cleanup(h.Stop)
	return h.SetupRouter(), s
}

func mc4Request(t *testing.T, router http.Handler, method, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	} else {
		r.AddCookie(makeSessionCookie(true, "mc4-session-key"))
		r.AddCookie(&http.Cookie{Name: "yabanin_csrf_token", Value: "mc4-csrf"})
		r.Header.Set("X-CSRF-Token", "mc4-csrf")
	}
	r.Header.Set("X-Org-Id", "org-2")
	r.Header.Set("X-Agent-Id", "agent-2")
	r.Header.Set("X-Audit-Reason", "disconnect partner")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func TestMC4MountedListOwnCredentialMetadata(t *testing.T) {
	router, s := newMC4Fixture(t)
	w := mc4Request(t, router, http.MethodGet, mc4Path+"?agent_id=agent-2", mc4Token)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `[
		{"id":"cred-one","name":"bridge","created_at":"2026-01-01T00:00:00Z"},
		{"id":"cred-two","name":"other","created_at":"2026-01-01T00:00:00Z","expires_at":"2027-01-01T00:00:00Z"}
	]`, w.Body.String())
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.NotContains(t, w.Body.String(), s.rows["org-1/agent-1/bridge"].secret)
	require.Zero(t, s.journal.auditRecordCount())
	w = mc4Request(t, router, http.MethodGet, mc4Path+"?agent_id=agent-1", mc4OtherToken)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `[{"id":"cred-foreign","name":"bridge","created_at":"2026-01-01T00:00:00Z"}]`, w.Body.String())
}

func TestMC4MountedListAfterGrantRemoval(t *testing.T) {
	router, s := newMC4Fixture(t)
	s.grants[grantKey("org-1", "bridge", "agent-1")].Enabled = false
	w := mc4Request(t, router, http.MethodGet, mc4Path, mc4Token)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `[{"id":"cred-two","name":"other","created_at":"2026-01-01T00:00:00Z","expires_at":"2027-01-01T00:00:00Z"}]`, w.Body.String())
	delete(s.rows, "org-1/agent-1/other")
	w = mc4Request(t, router, http.MethodGet, mc4Path, mc4Token)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `[]`, w.Body.String())
	w = mc4Request(t, router, http.MethodDelete, mc4Path+"/bridge/agent-1", mc4Token)
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	require.Contains(t, s.rows, "org-1/agent-1/bridge")
	require.Equal(t, 2, s.access)
	require.Zero(t, s.journal.auditRecordCount())
	require.Empty(t, s.bumped)
}

func TestMC4MountedDeleteAfterKeyRevocation(t *testing.T) {
	router, s := newMC4Fixture(t)
	w := mc4Request(t, router, http.MethodGet, mc4Path, mc4Token)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	s.active = false
	w = mc4Request(t, router, http.MethodDelete, mc4Path+"/bridge/agent-1", mc4Token)
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	require.Contains(t, s.rows, "org-1/agent-1/bridge")
	require.Equal(t, 1, s.access)
	require.Zero(t, s.journal.auditRecordCount())
	require.Empty(t, s.bumped)
}

func TestMC4MountedDeleteOneCredentialAndAudit(t *testing.T) {
	router, s := newMC4Fixture(t)
	path := mc4Path + "/bridge/agent-1"
	w := mc4Request(t, router, http.MethodDelete, path, mc4Token)
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
	require.Empty(t, w.Body.String())
	require.NotContains(t, s.rows, "org-1/agent-1/bridge")
	require.Len(t, s.rows, 3)
	for _, survivor := range []string{"org-1/agent-1/other", "org-1/agent-2/bridge", "org-2/agent-9/bridge"} {
		require.Contains(t, s.rows, survivor)
	}
	w = mc4Request(t, router, http.MethodDelete, path, mc4Token)
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	require.JSONEq(t, `{"error":"mcp server or credential not found"}`, w.Body.String())
	require.Equal(t, []string{"org-1"}, s.bumped)
	require.Equal(t, 1, s.journal.auditRecordCount())
	audit := s.journal.lastAuditRecord(t)
	require.Equal(t, "agent-1", audit.AdminID)
	require.Equal(t, "delete", audit.Action)
	require.Equal(t, "mcp_user_credential", audit.Resource)
	require.Equal(t, "disconnect partner", audit.Reason)
	require.JSONEq(t, `{"org_id":"org-1","agent_id":"agent-1","server":"bridge","credential_id":"cred-one"}`, audit.Details)
	require.NotContains(t, audit.Details, mc4Canary)
	require.Empty(t, audit.Before)
	require.Empty(t, audit.After)
}

func TestMC4MountedNoStore(t *testing.T) {
	h := New(newMockStore(), "mc4-session-key", "", nil)
	t.Cleanup(h.Stop)
	w := mc4Request(t, h.SetupRouter(), http.MethodGet, mc4Path, mc4Token)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.JSONEq(t, `{"error":"mcp credential store not configured (no database)"}`, w.Body.String())
}

func TestMC4MountedDeniedWithoutEffects(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, token string
		status                    int
		disableKey, revokeGrants  bool
	}{
		{name: "root-cookie-only", method: http.MethodGet, path: mc4Path, status: http.StatusUnauthorized},
		{name: "root-cookie-delete", method: http.MethodDelete, path: mc4Path + "/bridge/agent-1", status: http.StatusUnauthorized},
		{name: "org-key", method: http.MethodGet, path: mc4Path, token: "org-test-key", status: http.StatusForbidden},
		{name: "revoked-key-list", method: http.MethodGet, path: mc4Path, token: mc4Token, status: http.StatusForbidden, disableKey: true},
		{name: "revoked-grants-list", method: http.MethodGet, path: mc4Path, token: mc4Token, status: http.StatusForbidden, revokeGrants: true},
		{name: "revoked-grant-delete", method: http.MethodDelete, path: mc4Path + "/bridge/agent-1", token: mc4Token, status: http.StatusForbidden, revokeGrants: true},
		{name: "foreign-agent", method: http.MethodDelete, path: mc4Path + "/bridge/agent-2", token: mc4Token, status: http.StatusForbidden},
		{name: "foreign-org-list", method: http.MethodGet, path: "/api/organizations/org-2/mcp/user-credentials", token: mc4Token, status: http.StatusForbidden},
		{name: "foreign-org-delete", method: http.MethodDelete, path: "/api/organizations/org-2/mcp/user-credentials/bridge/agent-9", token: mc4Token, status: http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, s := newMC4Fixture(t)
			s.active = !tc.disableKey
			if tc.revokeGrants {
				clear(s.grants)
			}
			w := mc4Request(t, router, tc.method, tc.path, tc.token)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.status == http.StatusForbidden {
				require.JSONEq(t, `{"error":"forbidden"}`, w.Body.String())
			}
			require.Len(t, s.rows, 4)
			require.Zero(t, s.access)
			require.Zero(t, s.journal.auditRecordCount())
			require.Empty(t, s.bumped)
		})
	}
}
