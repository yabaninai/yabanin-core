package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

const mc4Org = "6baa7f5b-3e7e-4d2b-8e1a-0c9f2a4d7e11"
const mc4Path = "/api/organizations/" + mc4Org + "/mcp/user-credentials"

type mc4MemStore struct {
	rows     map[string][]adminstore.MCPUserCredential
	access   int
	bumped   []string
	versions map[string]int64
	journal  *mockStore
	err      error
}

func (s *mc4MemStore) SetMCPCredsVersion(_ context.Context, org string, version int64) error {
	s.bumped = append(s.bumped, org)
	s.versions[org] = version
	return nil
}

func (s *mc4MemStore) ListMCPUserCredentials(_ context.Context, org string, _ *string) ([]adminstore.MCPUserCredential, error) {
	s.access++
	return s.rows[org], s.err
}

func (s *mc4MemStore) DeleteMCPUserCredentialWithAudit(ctx context.Context, org, server, agent string, audit adminstore.AuditLogEntryRecord) error {
	s.access++
	if s.err != nil {
		return s.err
	}
	// PostgreSQL's UUID equality ignores case; the version store's keys do not.
	key := strings.ToLower(org)
	for i, row := range s.rows[key] {
		if row.ServerName != server || row.AgentKeyID != agent {
			continue
		}
		details, _ := json.Marshal(map[string]string{"org_id": org, "server": server, "agent_id": agent, "credential_id": row.ID})
		audit.Action, audit.Resource, audit.Details = "delete", "mcp_user_credential", string(details)
		if err := s.journal.InsertAuditLogEntry(ctx, audit); err != nil {
			return err
		}
		s.rows[key] = append(s.rows[key][:i], s.rows[key][i+1:]...)
		return nil
	}
	return adminstore.ErrNotFound
}

func newMC4Fixture(t *testing.T) (http.Handler, *mc4MemStore) {
	t.Helper()
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := &mc4MemStore{
		journal:  newMockStore(),
		versions: make(map[string]int64),
		rows: map[string][]adminstore.MCPUserCredential{
			mc4Org: {
				{ID: "cred-one", OrgID: mc4Org, ServerID: "server-a", ServerName: "bridge", AgentKeyID: "agent-1", Kind: "headers", Status: "active", Version: 1, SecretLast4: "8rX2", HasSecret: true, CreatedAt: created, UpdatedAt: created},
				{ID: "cred-two", OrgID: mc4Org, ServerID: "server-a", ServerName: "bridge", AgentKeyID: "agent-2", Kind: "oauth", Status: "orphaned", Version: 2, CreatedAt: created, UpdatedAt: created},
			},
			"org-2": {{ID: "cred-other-org", OrgID: "org-2", ServerID: "server-b", ServerName: "bridge", AgentKeyID: "agent-9"}},
		},
	}
	h := New(s.journal, mc4SessionKey, "", nil)
	h.SetMCPUserCredentialStore(s, s)
	t.Cleanup(h.Stop)
	return h.SetupRouter(), s
}

func TestMC4MountedListAllMaskedRows(t *testing.T) {
	router, s := newMC4Fixture(t)
	r := newMC4Request(t, "GET", mc4Path+"?agent_id=agent-1&server=ignored", "", mc4RootCookie(), nil)
	r.Header.Set(OrgHeader, "org-2")
	w := serveMC4(router, r)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.JSONEq(t, `[
		{"id":"cred-one","org_id":"`+mc4Org+`","server_id":"server-a","server_name":"bridge","agent_key_id":"agent-1","kind":"headers","secret_last4":"8rX2","has_secret":true,"status":"active","version":1,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"},
		{"id":"cred-two","org_id":"`+mc4Org+`","server_id":"server-a","server_name":"bridge","agent_key_id":"agent-2","kind":"oauth","secret_last4":"","has_secret":false,"status":"orphaned","version":2,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}
	]`, w.Body.String())
	require.Zero(t, s.journal.auditRecordCount())
}

func TestMC4MountedEmptyList(t *testing.T) {
	router, _ := newMC4Fixture(t)
	w := serveMC4(router, newMC4Request(t, "GET", "/api/organizations/org-3/mcp/user-credentials", "", mc4RootCookie(), nil))
	require.Equal(t, 200, w.Code)
	require.JSONEq(t, `[]`, w.Body.String())
}

func TestMC4MountedConfirmationAndIsolation(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		status, accesses int
	}{
		{"missing", mc4DeletePath, `{}`, 400, 0},
		{"incorrect", mc4DeletePath, `{"confirmation":"bridge/agent-2"}`, 400, 0},
		{"malformed", mc4DeletePath, `{"confirmation":`, 400, 0},
		{"invalid-org", strings.Replace(mc4DeletePath, mc4Org, "not-a-uuid", 1), mc4Confirmation, 400, 0},
		{"cross-org", mc4Path + "/bridge/agent-9", `{"confirmation":"bridge/agent-9"}`, 404, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, s := newMC4Fixture(t)
			w := serveMC4(router, newMC4Request(t, "DELETE", tc.path, tc.body, mc4RootCookie(), mc4CSRF()))
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.Equal(t, tc.accesses, s.access)
			require.Len(t, s.rows[mc4Org], 2)
			require.Len(t, s.rows["org-2"], 1)
			require.Zero(t, s.journal.auditRecordCount())
			require.Empty(t, s.bumped)
		})
	}
}

func TestMC4MountedRevalidatesRootCookie(t *testing.T) {
	router, s := newMC4Fixture(t)
	cookie := mc4RootCookie()
	w := serveMC4(router, newMC4Request(t, "GET", mc4Path, "", cookie, nil))
	require.Equal(t, 200, w.Code)
	s.journal.adminUsers["admin-root"].IsRoot = false
	w = serveMC4(router, newMC4Request(t, "DELETE", mc4DeletePath, mc4Confirmation, cookie, mc4CSRF()))
	require.Equal(t, 403, w.Code)
	s.journal.adminUsers["admin-root"].Active = false
	w = serveMC4(router, newMC4Request(t, "GET", mc4Path, "", cookie, nil))
	require.Equal(t, 401, w.Code)
	require.Equal(t, 1, s.access)
	require.Zero(t, s.journal.auditRecordCount())
}

func TestMC4MountedDeleteAndReplay(t *testing.T) {
	router, s := newMC4Fixture(t)
	r := newMC4Request(t, "DELETE", mc4DeletePath, mc4Confirmation, mc4RootCookie(), mc4CSRF())
	r.Header.Set(OrgHeader, "org-2")
	r.Header.Set("X-Audit-Reason", "disconnect partner")
	w := serveMC4(router, r)
	require.Equal(t, 204, w.Code)
	require.Empty(t, w.Body.String())
	w = serveMC4(router, newMC4Request(t, "DELETE", mc4DeletePath, mc4Confirmation, mc4RootCookie(), mc4CSRF()))
	require.Equal(t, 404, w.Code, w.Body.String())
	require.JSONEq(t, `{"error":"mcp server or credential not found"}`, w.Body.String())
	require.Len(t, s.rows[mc4Org], 1)
	require.Equal(t, "cred-two", s.rows[mc4Org][0].ID)
	require.Len(t, s.rows["org-2"], 1)
	require.Equal(t, []string{mc4Org}, s.bumped)
	assertMC4Audit(t, s.journal)
	w = serveMC4(router, newMC4Request(t, "GET", "/api/audit-logs", "", mc4RootCookie(), nil))
	require.Equal(t, 200, w.Code, w.Body.String())
	var journal struct {
		Entries []AuditLogEntry `json:"audit_logs"`
		Total   int             `json:"total"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &journal))
	require.Len(t, journal.Entries, 1)
	require.Equal(t, 1, journal.Total)
	require.Equal(t, s.journal.lastAuditRecord(t).ID, journal.Entries[0].ID)
}

func TestMC4MountedDeleteBumpsWarmCanonicalVersion(t *testing.T) {
	router, s := newMC4Fixture(t)
	const warmVersion int64 = 42
	s.versions[mc4Org] = warmVersion
	s.versions["org-2"] = warmVersion
	caseVariedOrg := strings.ToUpper(mc4Org)
	path := strings.Replace(mc4DeletePath, mc4Org, caseVariedOrg, 1)
	w := serveMC4(router, newMC4Request(t, "DELETE", path, mc4Confirmation, mc4RootCookie(), mc4CSRF()))
	require.Equal(t, http.StatusNoContent, w.Code, w.Body.String())
	require.Len(t, s.rows[mc4Org], 1)
	require.Equal(t, "cred-two", s.rows[mc4Org][0].ID)
	require.Greater(t, s.versions[mc4Org], warmVersion, "revoke must invalidate the warmed canonical key")
	require.NotContains(t, s.versions, caseVariedOrg)
	require.Equal(t, warmVersion, s.versions["org-2"])
	require.Equal(t, 1, s.journal.auditRecordCount())
	require.JSONEq(t, `{"org_id":"`+mc4Org+`","agent_id":"agent-1","server":"bridge","credential_id":"cred-one"}`, s.journal.lastAuditRecord(t).Details)
}

func assertMC4Audit(t *testing.T, s *mockStore) {
	t.Helper()
	require.Equal(t, 1, s.auditRecordCount())
	audit := s.lastAuditRecord(t)
	require.NotEmpty(t, audit.ID)
	require.Equal(t, "admin-root", audit.AdminID)
	require.Equal(t, "delete", audit.Action)
	require.Equal(t, "mcp_user_credential", audit.Resource)
	require.Equal(t, "disconnect partner", audit.Reason)
	require.JSONEq(t, `{"org_id":"`+mc4Org+`","agent_id":"agent-1","server":"bridge","credential_id":"cred-one"}`, audit.Details)
	require.Empty(t, audit.Before)
	require.Empty(t, audit.After)
}

func TestMC4MountedFailedDeleteDoesNotBumpOrAudit(t *testing.T) {
	router, s := newMC4Fixture(t)
	s.err = errors.New("journal unavailable")
	w := serveMC4(router, newMC4Request(t, "DELETE", mc4DeletePath, mc4Confirmation, mc4RootCookie(), mc4CSRF()))
	require.Equal(t, 500, w.Code, w.Body.String())
	require.JSONEq(t, `{"error":"internal error"}`, w.Body.String())
	require.Len(t, s.rows[mc4Org], 2)
	require.Zero(t, s.journal.auditRecordCount())
	require.Empty(t, s.bumped)
}
