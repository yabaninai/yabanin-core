package mcpagg

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func approvalRecipient(t *testing.T, reply http.HandlerFunc) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var calls []string
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		if r.Proto != "HTTP/1.1" || r.TLS == nil {
			t.Errorf("recipient requires TLS HTTP/1.1, got %s (TLS: %t)", r.Proto, r.TLS != nil)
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
	up.EnableHTTP2 = true
	up.StartTLS()
	t.Cleanup(up.Close)
	return up, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), calls...)
	}
}

func approvalTestConfig(up *httptest.Server) Config {
	cfg := testConfig()
	cfg.testRoots = x509.NewCertPool()
	cfg.testRoots.AddCert(up.Certificate())
	return cfg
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
		mixed := tc.own
		mixed.CallRef = tc.foreign.CallRef
		_, err = tc.f.proxy.InvokeApproved(t.Context(), tc.f.org, tc.id, req, mixed)
		requireApprovalCode(t, err, "mcp_approval_stale")
		require.Empty(t, tc.f.sawArgs())
		_, err = tc.f.proxy.InvokeApproved(t.Context(), tc.f.org, tc.id, req, tc.own)
		require.NoError(t, err)
		require.Equal(t, []string{"{}"}, tc.f.sawArgs())
	}
}

func TestApprovedCallRefSeparatesOrgFromAgent(t *testing.T) {
	req := InvokeRequest{Server: "knowledge", Tool: "search"}
	a := newScopedApprovalFixture(t, "org-1", "ag-1")
	for _, scope := range [][2]string{{"org-2", "ag-1"}, {"org-1", "ag-2"}} {
		b := newScopedApprovalFixture(t, scope[0], scope[1])
		idA, idB := Identity{AgentID: a.agent}, Identity{AgentID: b.agent}
		bindA, bindB := fixtureBinding(t, a, idA, req), fixtureBinding(t, b, idB, req)
		bindA.CallRef = bindB.CallRef
		_, err := a.proxy.InvokeApproved(t.Context(), a.org, idA, req, bindA)
		requireApprovalCode(t, err, "mcp_approval_stale")
	}
	require.Empty(t, a.sawArgs())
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
	for _, status := range []int{302, 303, 307, 308, 401, 403, 0} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			f := newApprovalFixture(t)
			var redirected atomic.Int64
			dest := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				redirected.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(dest.Close)
			up, calls := approvalRecipient(t, approvalReply(t, status, dest.URL))
			f.server.URL, f.server.CredentialMode = up.URL, CredModeDelegated
			f.proxy.cfg = approvalTestConfig(up)
			f.proxy.cfg.testRoots.AddCert(dest.Certificate())
			var injected atomic.Int64
			f.proxy.cfg.HTTP = &http.Client{Transport: rejectedApprovalTransport{&injected}}
			creds := approvedTestCred()
			f.proxy.WithCredsSource(creds)
			id, req := Identity{AgentID: f.agent}, InvokeRequest{Server: "knowledge", Tool: "search"}
			binding := fixtureBinding(t, f, id, req)
			_, err := f.proxy.InvokeApproved(t.Context(), f.org, id, req, binding)
			require.Error(t, err)
			require.Equal(t, []string{"{}"}, calls())
			require.Zero(t, redirected.Load())
			require.Zero(t, creds.unauthCalls.Load())
			require.Zero(t, injected.Load())
		})
	}
}

type rejectedApprovalTransport struct{ calls *atomic.Int64 }

func (r rejectedApprovalTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls.Add(1)
	return nil, errors.New("injected client must not be used")
}

func TestApprovedTransportDefaultsAndProxyBypass(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	client := (Config{}).approvedClient()
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)
	// ProxyFromEnvironment itself bypasses loopback, so a recipient count
	// alone cannot distinguish a nil proxy selector from the legacy selector.
	require.Nil(t, transport.Proxy)
	require.NotNil(t, transport.Protocols)
	require.True(t, transport.Protocols.HTTP1())
	require.False(t, transport.Protocols.HTTP2())
	require.NotNil(t, transport.DialContext)
	require.Positive(t, transport.TLSHandshakeTimeout)
	require.Positive(t, transport.ResponseHeaderTimeout)
	require.Positive(t, client.Timeout)
	require.Zero(t, (Config{}).Client().Timeout)
}

func TestApprovedChainSQLScopeAndExpiryContract(t *testing.T) {
	sql := strings.Join(strings.Fields(approvalChainSQL), " ")
	for _, fragment := range []string{
		"WHERE id = $2::uuid AND org_id = $1::uuid AND active AND (expires_at IS NULL OR expires_at > statement_timestamp())",
		"AND k.active AND k.org_id = $1::uuid AND (k.expires_at IS NULL OR k.expires_at > statement_timestamp())",
		"JOIN mcp_server_grants g ON g.agent_id::text = c.id WHERE g.org_id = $1::uuid AND g.enabled",
	} {
		require.Contains(t, sql, fragment)
	}
	require.NotContains(t, delegationChainSQL, "expires_at")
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

func TestApprovedArgumentJSONSemantics(t *testing.T) {
	for _, tc := range []struct {
		name, args string
		allowed    bool
	}{
		{"duplicate decoded keys", `{"n":9007199254740992,"\u006e":9007199254740993}`, false},
		{"nested duplicate", `{"n":9007199254740993,"extra":[{"x":1,"x":2}]}`, false},
		{"invalid UTF-8", "{\"n\":9007199254740993,\"x\":\"\xff\"}", false},
		{"invalid escape", `{"n":9007199254740993,"x":"\q"}`, false},
		{"lone high surrogate", `{"n":9007199254740993,"x":"\ud800"}`, false},
		{"lone low surrogate", `{"n":9007199254740993,"x":"\udfff"}`, false},
		{"paired surrogates", `{"n":9007199254740993,"x":"\ud800\udc00"}`, true},
		{"exact large integer", `{"n":9007199254740993}`, true},
		{"adjacent large integer", `{"n":9007199254740992}`, false},
		{"equivalent exponent", `{"n":9.007199254740993e15}`, true},
		{"adjacent exponent", `{"n":9.007199254740992e15}`, false},
		{"unbounded exponent", `{"n":1e99999999999999999999}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) { checkApprovedArgument(t, tc.args, tc.allowed) })
	}
}

func checkApprovedArgument(t *testing.T, args string, allowed bool) {
	t.Helper()
	f := newApprovalFixture(t)
	f.loader.rows[0].Rules = json.RawMessage(`{"args":{"schema":{"type":"object","properties":{"n":{"type":"integer","const":9007199254740993}},"required":["n"]}}}`)
	id := Identity{AgentID: f.agent}
	req := InvokeRequest{Server: "knowledge", Tool: "search", Params: json.RawMessage(args)}
	b := fixtureBinding(t, f, id, InvokeRequest{Server: req.Server, Tool: req.Tool, Params: json.RawMessage(`{"n":9007199254740993}`)})
	d, err := f.proxy.AuthorizeForApproval(t.Context(), f.org, id, req)
	require.Equal(t, allowed, d.Allowed)
	if allowed {
		require.NoError(t, err)
		if args != `{"n":9007199254740993}` {
			require.NotEqual(t, b.CallRef, d.Binding.CallRef)
			_, err = f.proxy.InvokeApproved(t.Context(), f.org, id, req, b)
			requireApprovalCode(t, err, "mcp_approval_stale")
			require.Empty(t, f.sawArgs())
		}
		_, err = f.proxy.InvokeApproved(t.Context(), f.org, id, req, d.Binding)
		require.NoError(t, err)
		require.Equal(t, []string{args}, f.sawArgs())
		return
	}
	_, err = f.proxy.InvokeApproved(t.Context(), f.org, id, req, b)
	require.Error(t, err)
	require.Empty(t, f.sawArgs())
}

func TestApprovedArgumentNumberLimits(t *testing.T) {
	for _, tc := range []struct {
		name, number string
		allowed      bool
	}{
		{"1024-byte token", strings.Repeat("1", 1024), true},
		{"1025-byte token", strings.Repeat("1", 1025), false},
		{"exponent +1024", "1e+1024", true},
		{"exponent +1025", "1e+1025", false},
		{"exponent -1024", "1e-1024", true},
		{"exponent -1025", "1e-1025", false},
	} {
		t.Run(tc.name, func(t *testing.T) { checkApprovedNumberLimit(t, tc.number, tc.allowed) })
	}
}

func checkApprovedNumberLimit(t *testing.T, number string, allowed bool) {
	t.Helper()
	f := newApprovalFixture(t)
	// Remove the fixture's byte cap so only the protected numeric limits apply.
	f.loader.rows = f.loader.rows[:1]
	f.loader.rows[0].Rules = json.RawMessage(`{"args":{"schema":{"type":"object","properties":{"n":{"type":"number"}}}}}`)
	id := Identity{AgentID: f.agent}
	req := InvokeRequest{Server: "knowledge", Tool: "search"}
	binding := fixtureBinding(t, f, id, req)
	args := `{"n":` + number + `}`
	req.Params = json.RawMessage(args)
	d, err := f.proxy.AuthorizeForApproval(t.Context(), f.org, id, req)
	if allowed {
		require.NoError(t, err)
		require.True(t, d.Allowed)
		_, err = f.proxy.InvokeApproved(t.Context(), f.org, id, req, d.Binding)
		require.NoError(t, err)
		require.Equal(t, []string{args}, f.sawArgs())
		return
	}
	require.ErrorContains(t, err, "number exceeds exact evaluation limits")
	require.False(t, d.Allowed)
	_, err = f.proxy.InvokeApproved(t.Context(), f.org, id, req, binding)
	requireApprovalCode(t, err, "mcp_approval_denied")
	require.Empty(t, f.sawArgs())
}

func TestApprovedRecipientRequiresTrustedCertificate(t *testing.T) {
	f := newApprovalFixture(t)
	id, req := Identity{AgentID: f.agent}, InvokeRequest{Server: "knowledge", Tool: "search"}
	binding := fixtureBinding(t, f, id, req)
	testRoots := f.proxy.cfg.testRoots
	f.proxy.cfg.testRoots = nil
	_, err := f.proxy.InvokeApproved(t.Context(), f.org, id, req, binding)
	requireApprovalCode(t, err, "upstream")
	require.Empty(t, f.sawArgs())
	f.proxy.cfg.testRoots = testRoots
	_, err = f.proxy.InvokeApproved(t.Context(), f.org, id, req, binding)
	require.NoError(t, err)
	require.Equal(t, []string{"{}"}, f.sawArgs())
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
