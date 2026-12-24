package mcpagg

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
	"github.com/stretchr/testify/require"
)

type approvalLoader struct {
	rows []toolpolicy.Policy
	err  error
}

type approvalDB struct{ *mcpMockDB }

type approvalTx struct {
	pgx.Tx
	db *approvalDB
}

func (db *approvalDB) BeginTx(_ context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	if opts.IsoLevel != pgx.RepeatableRead || opts.AccessMode != pgx.ReadOnly {
		return nil, errors.New("expected a read-only repeatable-read transaction")
	}
	return &approvalTx{db: db}, nil
}

func (tx *approvalTx) Commit(context.Context) error   { return nil }
func (tx *approvalTx) Rollback(context.Context) error { return nil }
func (tx *approvalTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return tx.db.QueryRow(ctx, sql, args...)
}

type approvalHook func()

func (h approvalHook) Scan(_ context.Context, args []byte) ([]byte, string, string) {
	h()
	return args, "", "off"
}

func (l *approvalLoader) ListEnabled(context.Context, string) ([]toolpolicy.Policy, error) {
	return l.rows, l.err
}

func (l *approvalLoader) ListEnabledInTx(_ context.Context, tx pgx.Tx, _ string) ([]toolpolicy.Policy, error) {
	if _, ok := tx.(*approvalTx); !ok {
		return nil, errors.New("policy read missing caller transaction")
	}
	return l.rows, l.err
}

type approvalFixture struct {
	proxy                    *Proxy
	loader                   *approvalLoader
	server                   *Server
	leaf, root               *Grant
	audit                    []AuditEvent
	sawArgs                  func() []string
	org, agent               string
	grantErr, serverErr      error
	leafExpired, rootExpired bool
}

func newApprovalFixture(t *testing.T) *approvalFixture {
	t.Helper()
	return newScopedApprovalFixture(t, "org-1", "ag-1")
}

func newScopedApprovalFixture(t *testing.T, org, agent string) *approvalFixture {
	t.Helper()
	up, sawArgs := approvalRecipient(t, nil)
	f := &approvalFixture{server: testServer(up.URL, "search"), leaf: testGrant("ag-1", "search"),
		root: testGrant("root-1", "search"), sawArgs: sawArgs, org: org, agent: agent,
		loader: &approvalLoader{rows: []toolpolicy.Policy{
			{OrgID: "org-1", Name: "search", Subject: "ag-1", Server: "knowledge", Tool: "search", Action: "allow", Enabled: true},
			{OrgID: "org-1", Name: "size-ceiling", Subject: "*", Server: "*", Tool: "*", Action: "allow", Enabled: true,
				Rules: json.RawMessage(`{"args":{"max_bytes":128}}`)},
		}},
	}
	f.root.ID = "root-grant"
	f.server.ConfigVersion = 1
	f.server.OrgID, f.leaf.OrgID, f.root.OrgID, f.leaf.AgentID = org, org, org, agent
	for i := range f.loader.rows {
		f.loader.rows[i].OrgID = org
	}
	f.loader.rows[0].Subject = agent
	f.proxy = NewProxy(NewStore(&approvalDB{&mcpMockDB{queryRowFn: f.queryRow}}), approvalTestConfig(up), loopbackAllow(t), nil,
		&recordingAudit{events: &f.audit}).WithToolGuard(toolpolicy.NewEngine(f.loader, time.Hour))
	return f
}

func (f *approvalFixture) queryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if args[0] != f.org {
		return &serverRow{}
	}
	switch {
	case isChainQuery(sql):
		return f.chainRow(sql, args[1])
	case isGrantQuery(sql):
		return &grantRow{g: f.leaf}
	default:
		return &serverRow{srv: f.server, err: f.serverErr}
	}
}

func (f *approvalFixture) chainRow(sql string, agent any) pgx.Row {
	if agent != f.agent {
		return &chainAggregateRow{}
	}
	if sql == approvalChainSQL && f.leafExpired {
		return &chainAggregateRow{}
	}
	return &chainAggregateRow{chainN: 2, rooted: sql != approvalChainSQL || !f.rootExpired,
		grants: approvalEnabledGrants(f.leaf, f.root), err: f.grantErr}
}

func approvalEnabledGrants(grants ...*Grant) []*Grant {
	var enabled []*Grant
	for _, g := range grants {
		if g != nil && g.Enabled {
			enabled = append(enabled, g)
		}
	}
	return enabled
}

func TestInvokeApprovedBindings(t *testing.T) {
	cases := []struct {
		name   string
		change func(*approvalFixture, *InvokeRequest, *ApprovalBinding)
		code   string
	}{
		{name: "unchanged"},
		{name: "changed still-allowing non-winner", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.loader.rows[1].Rules = json.RawMessage(`{"args":{"max_bytes":256}}`)
		}, code: "mcp_approval_stale"},
		{name: "result rules change", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.loader.rows[0].Rules = json.RawMessage(`{"result":{"deny_regex":["private"],"mode":"deny"}}`)
		}, code: "mcp_approval_stale"},
		{name: "credential mode changes", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.loader.rows[0].Rules = json.RawMessage(`{"credential_mode":"auto"}`)
		}, code: "mcp_approval_stale"},
		{name: "precedence changes", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.loader.rows[0].Priority++
		}, code: "mcp_approval_stale"},
		{name: "changed connection", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.server.ConfigVersion = 2
		}, code: "mcp_approval_stale"},
		{name: "replaced leaf", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.leaf.ID = "replacement"
		}, code: "mcp_approval_stale"},
		{name: "narrowed ancestor still allows", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.root.AllowedActions = []string{"invoke"}
		}, code: "mcp_approval_stale"},
		{name: "ancestor invoke revoked", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.root.AllowedActions = []string{"list"}
		}, code: "mcp_approval_stale"},
		{name: "revoked leaf", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.leaf.Enabled = false
		}, code: "mcp_approval_stale"},
		{name: "unknown leaf", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.leaf = nil
		}, code: "mcp_approval_stale"},
		{name: "unknown expected reference", change: func(_ *approvalFixture, _ *InvokeRequest, b *ApprovalBinding) {
			b.GrantRef = "no-such-grant"
		}, code: "mcp_approval_stale"},
		{name: "altered arguments", change: func(_ *approvalFixture, req *InvokeRequest, _ *ApprovalBinding) {
			req.Params = json.RawMessage(`{"q":"other"}`)
		}, code: "mcp_approval_stale"},
		{name: "hook cannot alter approved args", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.proxy.hook = &staticHook{redacted: []byte(`{"q":"other"}`)}
		}, code: "mcp_approval_stale"},
		{name: "policy edit during preparation", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.proxy.hook = approvalHook(func() { f.loader.rows[0].Priority++ })
		}, code: "mcp_approval_stale"},
		{name: "grant revoked during preparation", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.proxy.hook = approvalHook(func() { f.root.Enabled = false })
		}, code: "mcp_approval_stale"},
		{name: "policy removed", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.loader.rows = nil
		}, code: "mcp_approval_stale"},
		{name: "internal error", change: func(f *approvalFixture, _ *InvokeRequest, _ *ApprovalBinding) {
			f.loader.err = errors.New("policy store unavailable")
		}, code: "mcp_approval_denied"},
		{name: "incomplete binding", change: func(_ *approvalFixture, _ *InvokeRequest, b *ApprovalBinding) {
			b.PolicyRevision = ""
		}, code: "mcp_approval_denied"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newApprovalFixture(t)
			ctx, id := t.Context(), Identity{AgentID: "ag-1"}
			req := InvokeRequest{Server: "knowledge", Tool: "search", Params: json.RawMessage(`{"q":"approved"}`)}
			auth, err := f.proxy.AuthorizeForApproval(ctx, "org-1", id, req)
			require.NoError(t, err)
			require.True(t, auth.Allowed)
			if tc.change != nil {
				tc.change(f, &req, &auth.Binding)
			}
			_, err = f.proxy.InvokeApproved(ctx, "org-1", id, req, auth.Binding)
			require.Len(t, f.audit, 1)
			if tc.code == "" {
				require.NoError(t, err)
				require.Equal(t, []string{`{"q":"approved"}`}, f.sawArgs())
				require.Equal(t, "ok", f.audit[0].Outcome)
				return
			}
			var refusal *InvokeError
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, tc.code, refusal.Code)
			require.Empty(t, f.sawArgs())
			require.Equal(t, tc.code, f.audit[0].Outcome)
		})
	}
}

func TestApprovalMissingPolicyKeepsLegacyInvoke(t *testing.T) {
	f := newApprovalFixture(t)
	f.loader.rows = nil
	ctx, id := t.Context(), Identity{AgentID: "ag-1"}
	req := InvokeRequest{Server: "knowledge", Tool: "search"}
	verdict, err := f.proxy.AuthorizeForApproval(ctx, "org-1", id, req)
	require.NoError(t, err)
	require.False(t, verdict.Allowed)
	require.Empty(t, f.sawArgs())
	_, err = f.proxy.Invoke(ctx, "org-1", id, req)
	require.NoError(t, err)
	require.Equal(t, []string{"{}"}, f.sawArgs())
}

func TestInvokeApprovedDelegatedCredentialCannotUseServiceLayer(t *testing.T) {
	f := newApprovalFixture(t)
	f.loader.rows[0].Rules = json.RawMessage(`{"credential_mode":"delegated"}`)
	creds := &levelCredSource{headers: map[string][]string{"X-Test-Authorization": {"synthetic"}}, kind: CredKindHeaders, level: CredLevelServer}
	f.proxy.WithCredsSource(creds)
	ctx, id := t.Context(), Identity{AgentID: "ag-1"}
	req := InvokeRequest{Server: "knowledge", Tool: "search"}
	verdict, err := f.proxy.AuthorizeForApproval(ctx, "org-1", id, req)
	require.NoError(t, err)
	require.True(t, verdict.Allowed)
	_, err = f.proxy.InvokeApproved(ctx, "org-1", id, req, verdict.Binding)
	var refusal *InvokeError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, "denied", refusal.Code)
	require.Empty(t, f.sawArgs())
	creds.level = CredLevelUser
	_, err = f.proxy.InvokeApproved(ctx, "org-1", id, req, verdict.Binding)
	require.NoError(t, err)
	require.Equal(t, []string{"{}"}, f.sawArgs())
}
