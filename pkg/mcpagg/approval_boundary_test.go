package mcpagg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func approvalRecipient(t *testing.T, reply http.HandlerFunc) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var calls []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			Method string `json:"method"`
			Params struct {
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		err := json.NewDecoder(r.Body).Decode(&rpc)
		if err != nil || r.Method != "POST" || rpc.Method != "tools/call" {
			t.Errorf("unexpected recipient request: verb=%q method=%q decode=%v", r.Method, rpc.Method, err)
		}
		mu.Lock()
		calls = append(calls, string(rpc.Params.Arguments))
		mu.Unlock()
		if reply != nil {
			reply(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
	}))
	t.Cleanup(up.Close)
	return up, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), calls...)
	}
}

func fixtureBinding(t *testing.T, f *approvalFixture, id Identity, req InvokeRequest) ApprovalBinding {
	t.Helper()
	d, err := f.proxy.AuthorizeForApproval(t.Context(), f.org, id, req)
	require.NoError(t, err)
	require.True(t, d.Allowed)
	return d.Binding
}

func requireApprovalCode(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *InvokeError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, code, refusal.Code)
}

func TestApprovedTwoOrgBindingsAreNotInterchangeable(t *testing.T) {
	a, b := newApprovalFixture(t), newScopedApprovalFixture(t, "org-2", "ag-2")
	req := InvokeRequest{Server: "knowledge", Tool: "search"}
	idA, idB := Identity{AgentID: a.agent}, Identity{AgentID: b.agent}
	bindA, bindB := fixtureBinding(t, a, idA, req), fixtureBinding(t, b, idB, req)
	for _, tc := range []struct {
		f            *approvalFixture
		id           Identity
		own, foreign ApprovalBinding
	}{{a, idA, bindA, bindB}, {b, idB, bindB, bindA}} {
		_, err := tc.f.proxy.InvokeApproved(t.Context(), tc.f.org, tc.id, req, tc.foreign)
		requireApprovalCode(t, err, "mcp_approval_stale")
		require.Empty(t, tc.f.sawArgs())
		_, err = tc.f.proxy.InvokeApproved(t.Context(), tc.f.org, tc.id, req, tc.own)
		require.NoError(t, err)
		require.Equal(t, []string{"{}"}, tc.f.sawArgs())
	}
}

func TestApprovedZeroAndPartialBinding(t *testing.T) {
	f := newApprovalFixture(t)
	id, req := Identity{AgentID: f.agent}, InvokeRequest{Server: "knowledge", Tool: "search"}
	b := fixtureBinding(t, f, id, req)
	for _, incomplete := range []ApprovalBinding{{}, {b.PolicyRevision, b.GrantRef, ""}, {b.PolicyRevision, "", b.CallRef}, {"", b.GrantRef, b.CallRef}} {
		_, err := f.proxy.InvokeApproved(t.Context(), f.org, id, req, incomplete)
		requireApprovalCode(t, err, "mcp_approval_denied")
	}
	require.Empty(t, f.sawArgs())
}

func TestApprovedOutboundIdentityIsBound(t *testing.T) {
	f := newApprovalFixture(t)
	id := Identity{AgentID: f.agent, AgentName: "agent-original", TeamID: "team-original"}
	req := InvokeRequest{Server: "knowledge", Tool: "search"}
	b := fixtureBinding(t, f, id, req)
	for _, changed := range []Identity{
		{AgentID: f.agent, AgentName: "agent-new", TeamID: id.TeamID},
		{AgentID: f.agent, AgentName: id.AgentName, TeamID: "team-new"},
	} {
		_, err := f.proxy.InvokeApproved(t.Context(), f.org, changed, req, b)
		requireApprovalCode(t, err, "mcp_approval_stale")
	}
	require.Empty(t, f.sawArgs())
}

type approvalCredMutation struct {
	*levelCredSource
	mutate func()
}

func (s approvalCredMutation) AuthHeadersLevel(ctx context.Context, org, server, agent string) (map[string][]string, string, string, error) {
	s.mutate()
	return s.levelCredSource.AuthHeadersLevel(ctx, org, server, agent)
}

func approvedTestCred() *levelCredSource {
	return &levelCredSource{headers: map[string][]string{"X-Test-Authorization": {"synthetic"}}, kind: CredKindOAuth,
		level: CredLevelUser, retry: true, refreshLevel: CredLevelUser}
}

func TestApprovedFinalSnapshotAfterCredentialResolution(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		mutate     func(*approvalFixture, context.CancelFunc)
	}{
		{"ancestor expires", "mcp_approval_stale", func(f *approvalFixture, _ context.CancelFunc) { f.rootExpired = true }},
		{"leaf expires", "mcp_approval_stale", func(f *approvalFixture, _ context.CancelFunc) { f.leafExpired = true }},
		{"registry changes", "mcp_approval_stale", func(f *approvalFixture, _ context.CancelFunc) { f.server.ConfigVersion++ }},
		{"grant revoked", "mcp_approval_stale", func(f *approvalFixture, _ context.CancelFunc) { f.root.Enabled = false }},
		{"policy changes", "mcp_approval_stale", func(f *approvalFixture, _ context.CancelFunc) { f.loader.rows[0].Priority++ }},
		{"cancelled", "mcp_approval_denied", func(_ *approvalFixture, cancel context.CancelFunc) { cancel() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := newApprovalFixture(t)
			f.server.CredentialMode = CredModeDelegated
			creds := approvedTestCred()
			f.proxy.WithCredsSource(approvalCredMutation{creds, func() { tc.mutate(f, cancel) }})
			id, req := Identity{AgentID: f.agent}, InvokeRequest{Server: "knowledge", Tool: "search"}
			binding := fixtureBinding(t, f, id, req)
			_, err := f.proxy.InvokeApproved(ctx, f.org, id, req, binding)
			requireApprovalCode(t, err, tc.code)
			require.EqualValues(t, 1, creds.authCalls.Load())
			require.Empty(t, f.sawArgs())
		})
	}
}

func TestApprovedUnverifiedCredentialsHaveNoEffect(t *testing.T) {
	for _, tc := range []struct{ mode, level, header string }{
		{"delegated", "", "X-Test-Authorization"}, {"service", "", "X-Test-Authorization"},
		{"delegated", "user", "idempotency-key"}, {"delegated", "user", "x-idempotency-key"},
		{"delegated", "user", "X-Yabanin-Team-Id"},
	} {
		t.Run(tc.mode+"-"+tc.level+"-"+tc.header, func(t *testing.T) {
			f := newApprovalFixture(t)
			f.server.CredentialMode = tc.mode
			creds := approvedTestCred()
			creds.level, creds.headers = tc.level, map[string][]string{tc.header: {"synthetic"}}
			f.proxy.WithCredsSource(creds)
			id, req := Identity{AgentID: f.agent}, InvokeRequest{Server: "knowledge", Tool: "search"}
			binding := fixtureBinding(t, f, id, req)
			_, err := f.proxy.InvokeApproved(t.Context(), f.org, id, req, binding)
			requireApprovalCode(t, err, "denied")
			require.Empty(t, f.sawArgs())
		})
	}
}

func TestApprovedTransportNeverResends(t *testing.T) {
	for _, status := range []int{307, 308, 401, 403, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			f := newApprovalFixture(t)
			dest, redirected := approvalRecipient(t, nil)
			up, calls := approvalRecipient(t, approvalReply(t, status, dest.URL))
			f.server.URL, f.server.CredentialMode = up.URL, CredModeDelegated
			f.proxy.cfg.HTTP = &http.Client{}
			creds := approvedTestCred()
			f.proxy.WithCredsSource(creds)
			id, req := Identity{AgentID: f.agent}, InvokeRequest{Server: "knowledge", Tool: "search"}
			binding := fixtureBinding(t, f, id, req)
			_, err := f.proxy.InvokeApproved(t.Context(), f.org, id, req, binding)
			require.Error(t, err)
			require.Equal(t, []string{"{}"}, calls())
			require.Empty(t, redirected())
			require.Zero(t, creds.unauthCalls.Load())
		})
	}
}

func approvalReply(t *testing.T, status int, location string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, _ *http.Request) {
		if status != 0 {
			w.Header().Set("Location", location)
			w.WriteHeader(status)
			return
		}
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("simulate response loss: %v", err)
			return
		}
		_ = conn.Close()
	}
}

func TestApprovedWireArgumentsAreAlsoGuarded(t *testing.T) {
	f := newApprovalFixture(t)
	f.loader.rows[0].Rules = json.RawMessage(`{"args":{"deny_regex":["\\\\u003c"]}}`)
	id, req := Identity{AgentID: f.agent}, InvokeRequest{Server: "knowledge", Tool: "search", Params: json.RawMessage(`{ "q": "<" }`)}
	d, err := f.proxy.AuthorizeForApproval(t.Context(), f.org, id, req)
	require.NoError(t, err)
	require.False(t, d.Allowed)
	_, err = f.proxy.InvokeApproved(t.Context(), f.org, id, req, d.Binding)
	requireApprovalCode(t, err, "mcp_approval_denied")
	require.Empty(t, f.sawArgs())
	f.loader.rows[0].Rules = nil
	binding := fixtureBinding(t, f, id, req)
	_, err = f.proxy.InvokeApproved(t.Context(), f.org, id, req, binding)
	require.NoError(t, err)
	require.Equal(t, []string{`{"q":"\u003c"}`}, f.sawArgs())
}

func TestApprovedStoreErrorsAndExpiredAfterApproval(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		mutate     func(*approvalFixture)
	}{
		{"server error", "mcp_approval_denied", func(f *approvalFixture) { f.serverErr = errors.New("server read failed") }},
		{"grant error", "mcp_approval_denied", func(f *approvalFixture) { f.grantErr = errors.New("grant read failed") }},
		{"leaf expiry", "mcp_approval_stale", func(f *approvalFixture) { f.leafExpired = true }},
		{"ancestor expiry", "mcp_approval_stale", func(f *approvalFixture) { f.rootExpired = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newApprovalFixture(t)
			id, req := Identity{AgentID: f.agent}, InvokeRequest{Server: "knowledge", Tool: "search"}
			binding := fixtureBinding(t, f, id, req)
			tc.mutate(f)
			_, err := f.proxy.InvokeApproved(t.Context(), f.org, id, req, binding)
			requireApprovalCode(t, err, tc.code)
			require.Empty(t, f.sawArgs())
		})
	}
}
