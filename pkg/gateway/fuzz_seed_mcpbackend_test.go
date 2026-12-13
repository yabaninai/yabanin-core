package cli

// Native discovery and REST invocation use the same aggregator. Its SQL
// boundary and HTTP transport are scripted so only the gateway and proxy own
// authorization, error translation and response writing.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/labels"
	"github.com/reireirei/yabanin/pkg/mcpagg"
	"github.com/reireirei/yabanin/pkg/mcpserver"
	"github.com/reireirei/yabanin/pkg/requestid"
	"github.com/reireirei/yabanin/pkg/ssrf"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

const (
	seedMcpBackendOrg    = "seed-catalog-org"
	seedMcpBackendAgent  = "seed-catalog-agent"
	seedMcpBackendResult = `{"content":[{"type":"text","text":"index ready"}]}`
)

type seedMcpBackendPosture func(*testing.T, string)

func seedMcpBackendRun(seedMcpBackendF *fuzzSeedRegistrar, seedMcpBackendCases []seedMcpBackendPosture) {
	for seedMcpBackendIndex := range seedMcpBackendCases {
		seedMcpBackendF.Add(byte(seedMcpBackendIndex), "history and maps")
	}
	seedMcpBackendF.Fuzz(func(t *testing.T, seedMcpBackendSelector byte, seedMcpBackendText string) {
		t.Helper()
		seedMcpBackendCases[int(seedMcpBackendSelector)%len(seedMcpBackendCases)](t, seedMcpBackendText[:min(len(seedMcpBackendText), 256)])
	})
}

func fuzzSeedMcpBackendToolCalls(seedMcpBackendF *fuzzSeedRegistrar) {
	seedMcpBackendRun(seedMcpBackendF, []seedMcpBackendPosture{
		seedMcpBackendCatalogCeilings, seedMcpBackendCatalogPartial,
		seedMcpBackendCatalogFailure("grants"), seedMcpBackendCatalogFailure("chain"), seedMcpBackendCatalogFailure("server"),
		seedMcpBackendAmbiguous, seedMcpBackendPolicyHidden, seedMcpBackendInvalidName,
		seedMcpBackendCallFailure(&mcpagg.AuthRequiredError{Kind: "oauth", URL: "/api/mcp/auth/docs/begin", Message: "authorize docs"},
			&mcpserver.ToolCallError{Code: "mcp_auth_required", Kind: "oauth", URL: "/api/mcp/auth/docs/begin", Message: "authorize docs"}),
		seedMcpBackendCallFailure(&mcpagg.InvokeError{Code: "mcp_tool_blocked", Message: "arguments refused"},
			&mcpserver.ToolCallError{Code: "mcp_tool_blocked", Message: "arguments refused"}),
		seedMcpBackendCallFailure(errors.New("registry offline"), nil),
		seedMcpBackendPrincipalRefusal("", seedMcpBackendAgent, http.StatusUnauthorized, "authentication"),
		seedMcpBackendPrincipalRefusal(seedMcpBackendOrg, "", http.StatusForbidden, "agent_only"),
		seedMcpBackendNativeWire,
		seedMcpBackendInvokeEarly("disabled", http.StatusNotFound, "", ""),
		seedMcpBackendInvokeEarly("org missing", http.StatusUnauthorized, "authentication_error", "org resolution failed"),
		seedMcpBackendInvokeEarly("non-agent", http.StatusForbidden, "agent_only", "require an agent-principal"),
		seedMcpBackendInvokeEarly("invalid JSON", http.StatusBadRequest, "invalid_request_error", "malformed JSON body"),
		seedMcpBackendInvokeEarly("builtin", http.StatusServiceUnavailable, "unavailable", "built-in tools are not configured"),
		seedMcpBackendInvokeEarly("policy", http.StatusForbidden, "policy_denied", `tool "search" is denied`),
		seedMcpBackendInvokeError("missing", 0, http.StatusNotFound, "not_found", "not available for this org", 0),
		seedMcpBackendInvokeError("registry", 0, http.StatusInternalServerError, "internal", "internal error", 0),
		seedMcpBackendInvokeError("guard URL", 0, http.StatusBadRequest, "ssrf_blocked", "https", 0),
		seedMcpBackendInvokeError("hook", 0, http.StatusConflict, "denied", "params rejected by hook", 0),
		seedMcpBackendInvokeError("args", 0, http.StatusBadRequest, "mcp_tool_blocked", "server-specific args denial", 0),
		seedMcpBackendInvokeError("timeout", 0, http.StatusGatewayTimeout, "timeout", "upstream timeout", 1),
		seedMcpBackendInvokeError("status", http.StatusServiceUnavailable, http.StatusBadGateway, "upstream", "503", 1),
		seedMcpBackendInvokeAuth,
		seedMcpBackendInvokeOutput(false), seedMcpBackendInvokeOutput(true),
	})
}

func seedMcpBackendPrincipal() mcpserver.Principal {
	return mcpserver.Principal{OrgID: seedMcpBackendOrg, AgentID: seedMcpBackendAgent, AgentName: "Atlas", TeamID: "maps", RequestID: "mcp-req", TaskID: "mcp-task"}
}

func seedMcpBackendRequest(seedMcpBackendCtx context.Context, seedMcpBackendPath, seedMcpBackendBody string) *http.Request {
	seedMcpBackendP := seedMcpBackendPrincipal()
	seedMcpBackendR := httptest.NewRequestWithContext(requestid.NewContext(seedMcpBackendCtx, requestid.ID(seedMcpBackendP.RequestID)), http.MethodPost, seedMcpBackendPath, strings.NewReader(seedMcpBackendBody))
	seedMcpBackendR.Header.Set("Content-Type", "application/json")
	seedMcpBackendR.Header.Set("Accept", "application/json")
	seedMcpBackendR.Header.Set("X-Org-Id", seedMcpBackendP.OrgID)
	seedMcpBackendR.Header.Set("X-Agent-Id", seedMcpBackendP.AgentID)
	seedMcpBackendR.Header.Set("X-Team-Id", seedMcpBackendP.TeamID)
	seedMcpBackendR.Header.Set("X-Yabanin-Task", seedMcpBackendP.TaskID)
	return seedMcpBackendR
}

type seedMcpBackendCatalogScript struct {
	seedMcpBackendGrants                             []*mcpagg.Grant
	seedMcpBackendTools                              map[string][]mcpagg.ToolDescriptor
	seedMcpBackendCaps                               map[string][]string
	seedMcpBackendMissing, seedMcpBackendDead        string
	seedMcpBackendLookups, seedMcpBackendDiscoveries []string
}

func (seedMcpBackendS *seedMcpBackendCatalogScript) seedMcpBackendBind(t *testing.T) mcpServerBackend {
	t.Helper()
	return mcpServerBackend{
		gw: testGatewayForMCP(t),
		listGrants: func(_ context.Context, seedMcpBackendOrgID, seedMcpBackendAgentID string) ([]*mcpagg.Grant, error) {
			require.Equal(t, seedMcpBackendOrg, seedMcpBackendOrgID)
			require.Equal(t, seedMcpBackendAgent, seedMcpBackendAgentID)
			return seedMcpBackendS.seedMcpBackendGrants, nil
		},
		getServer: seedMcpBackendS.seedMcpBackendGet,
		listUpstreamTools: func(_ context.Context, seedMcpBackendOrgID string, seedMcpBackendID mcpagg.Identity, seedMcpBackendServer string) ([]mcpagg.ToolDescriptor, error) {
			require.Equal(t, seedMcpBackendOrg, seedMcpBackendOrgID)
			require.Equal(t, mcpagg.Identity{AgentID: seedMcpBackendAgent, AgentName: "Atlas", TeamID: "maps", RequestID: "mcp-req", TaskID: "mcp-task"}, seedMcpBackendID)
			return seedMcpBackendS.seedMcpBackendList(seedMcpBackendServer)
		},
	}
}

func (seedMcpBackendS *seedMcpBackendCatalogScript) seedMcpBackendGet(_ context.Context, _ string, seedMcpBackendName string) (*mcpagg.Server, error) {
	seedMcpBackendS.seedMcpBackendLookups = append(seedMcpBackendS.seedMcpBackendLookups, seedMcpBackendName)
	if seedMcpBackendName == seedMcpBackendS.seedMcpBackendMissing {
		return nil, fmt.Errorf("inactive registry row: %w", mcpagg.ErrNotFound)
	}
	return &mcpagg.Server{Name: seedMcpBackendName, Enabled: true, AllowedTools: seedMcpBackendS.seedMcpBackendCaps[seedMcpBackendName]}, nil
}

func (seedMcpBackendS *seedMcpBackendCatalogScript) seedMcpBackendList(seedMcpBackendName string) ([]mcpagg.ToolDescriptor, error) {
	seedMcpBackendS.seedMcpBackendDiscoveries = append(seedMcpBackendS.seedMcpBackendDiscoveries, seedMcpBackendName)
	if seedMcpBackendName == seedMcpBackendS.seedMcpBackendDead {
		return nil, errors.New("upstream discovery unavailable")
	}
	return seedMcpBackendS.seedMcpBackendTools[seedMcpBackendName], nil
}

func seedMcpBackendCatalogCeilings(t *testing.T, seedMcpBackendDescription string) {
	t.Helper()
	seedMcpBackendS := seedMcpBackendCatalogScript{
		seedMcpBackendGrants: []*mcpagg.Grant{
			{ServerName: "ancestor-denied", Enabled: true},
			{ServerName: "docs", Enabled: true, AllowedTools: []string{"view", "export", "edit", "index"}},
		},
		seedMcpBackendCaps: map[string][]string{"docs": {"index", "view", "edit", "publish"}},
		seedMcpBackendTools: map[string][]mcpagg.ToolDescriptor{"docs": {
			{Name: "view", Description: seedMcpBackendDescription}, {Name: "publish"}, {Name: "edit"}, {Name: "export"}, {Name: "index"},
		}},
	}
	seedMcpBackendB := seedMcpBackendS.seedMcpBackendBind(t)
	seedMcpBackendB.chainAllowance = func(_ context.Context, seedMcpBackendOrgID, seedMcpBackendAgentID string) (mcpagg.ChainAllowance, error) {
		require.Equal(t, seedMcpBackendOrg, seedMcpBackendOrgID)
		require.Equal(t, seedMcpBackendAgent, seedMcpBackendAgentID)
		return mcpagg.ChainAllowance{"docs": {"index", "view", "publish", "export"}}, nil
	}
	seedMcpBackendTools, seedMcpBackendErr := seedMcpBackendB.Tools(t.Context(), seedMcpBackendPrincipal())
	require.NoError(t, seedMcpBackendErr)
	require.Equal(t, []mcpserver.ToolDesc{{Name: "index"}, {Name: "view", Description: seedMcpBackendDescription}}, seedMcpBackendTools)
	require.Equal(t, []string{"docs"}, seedMcpBackendS.seedMcpBackendLookups)
	require.Equal(t, []string{"docs"}, seedMcpBackendS.seedMcpBackendDiscoveries)
}

func seedMcpBackendCatalogPartial(t *testing.T, _ string) {
	t.Helper()
	seedMcpBackendS := seedMcpBackendCatalogScript{
		seedMcpBackendGrants:  []*mcpagg.Grant{{ServerName: "retired", Enabled: true}, {ServerName: "offline", Enabled: true}, {ServerName: "active", Enabled: true}},
		seedMcpBackendTools:   map[string][]mcpagg.ToolDescriptor{"active": {{Name: "view", InputSchema: json.RawMessage(`{"type":"object"}`)}}},
		seedMcpBackendMissing: "retired", seedMcpBackendDead: "offline",
	}
	seedMcpBackendB := seedMcpBackendS.seedMcpBackendBind(t)
	seedMcpBackendTools, seedMcpBackendErr := seedMcpBackendB.Tools(t.Context(), seedMcpBackendPrincipal())
	require.NoError(t, seedMcpBackendErr)
	require.Len(t, seedMcpBackendTools, 1)
	require.Equal(t, "view", seedMcpBackendTools[0].Name)
	require.JSONEq(t, `{"type":"object"}`, string(seedMcpBackendTools[0].InputSchema))
	require.Equal(t, []string{"retired", "offline", "active"}, seedMcpBackendS.seedMcpBackendLookups)
	require.Equal(t, []string{"offline", "active"}, seedMcpBackendS.seedMcpBackendDiscoveries)
}

func seedMcpBackendCatalogFailure(seedMcpBackendStage string) seedMcpBackendPosture {
	return func(t *testing.T, _ string) {
		t.Helper()
		seedMcpBackendDown := errors.New("metadata store unavailable")
		seedMcpBackendS := seedMcpBackendCatalogScript{seedMcpBackendGrants: []*mcpagg.Grant{{ServerName: "docs", Enabled: true}}}
		seedMcpBackendB := seedMcpBackendS.seedMcpBackendBind(t)
		seedMcpBackendAt := seedMcpBackendFailCatalogAt(&seedMcpBackendB, seedMcpBackendStage, seedMcpBackendDown)
		seedMcpBackendTools, seedMcpBackendErr := seedMcpBackendB.Tools(t.Context(), seedMcpBackendPrincipal())
		require.Nil(t, seedMcpBackendTools)
		require.ErrorIs(t, seedMcpBackendErr, seedMcpBackendDown)
		require.ErrorContains(t, seedMcpBackendErr, seedMcpBackendAt)
		seedMcpBackendResult, seedMcpBackendErr := seedMcpBackendB.Call(t.Context(), seedMcpBackendPrincipal(), "view", nil)
		require.Empty(t, seedMcpBackendResult)
		require.ErrorIs(t, seedMcpBackendErr, seedMcpBackendDown, "bare resolution must propagate a catalog outage, not turn it into a miss")
		require.Empty(t, seedMcpBackendS.seedMcpBackendDiscoveries)
	}
}

func seedMcpBackendFailCatalogAt(seedMcpBackendB *mcpServerBackend, seedMcpBackendStage string, seedMcpBackendErr error) string {
	switch seedMcpBackendStage {
	case "grants":
		seedMcpBackendB.listGrants = func(context.Context, string, string) ([]*mcpagg.Grant, error) { return nil, seedMcpBackendErr }
		return "list grants"
	case "chain":
		seedMcpBackendB.chainAllowance = func(context.Context, string, string) (mcpagg.ChainAllowance, error) { return nil, seedMcpBackendErr }
		return "delegation chain allowance"
	default:
		seedMcpBackendB.getServer = func(context.Context, string, string) (*mcpagg.Server, error) { return nil, seedMcpBackendErr }
		return `lookup server "docs"`
	}
}

func seedMcpBackendCollision(t *testing.T) (mcpServerBackend, *[]mcpagg.InvokeRequest) {
	t.Helper()
	seedMcpBackendS := seedMcpBackendCatalogScript{
		seedMcpBackendGrants: []*mcpagg.Grant{{ServerName: "z-docs", Enabled: true}, {ServerName: "a-docs", Enabled: true}},
		seedMcpBackendTools:  map[string][]mcpagg.ToolDescriptor{"z-docs": {{Name: "view"}}, "a-docs": {{Name: "view"}, {Name: "index"}}},
	}
	seedMcpBackendB := seedMcpBackendS.seedMcpBackendBind(t)
	var seedMcpBackendCalls []mcpagg.InvokeRequest
	seedMcpBackendB.invoke = func(_ context.Context, _ string, _ mcpagg.Identity, seedMcpBackendReq mcpagg.InvokeRequest) (json.RawMessage, error) {
		seedMcpBackendCalls = append(seedMcpBackendCalls, seedMcpBackendReq)
		return json.RawMessage(seedMcpBackendResult), nil
	}
	return seedMcpBackendB, &seedMcpBackendCalls
}

func seedMcpBackendAmbiguous(t *testing.T, seedMcpBackendText string) {
	t.Helper()
	seedMcpBackendB, seedMcpBackendCalls := seedMcpBackendCollision(t)
	seedMcpBackendArgs := seedMcpBackendArguments(t, seedMcpBackendText)
	seedMcpBackendErr := seedMcpBackendCallError(t, seedMcpBackendB, "view", "not_found")
	require.Contains(t, seedMcpBackendErr.Message, "a-docs:view, z-docs:view")
	require.Empty(t, *seedMcpBackendCalls, "ambiguity must never pick a server")
	seedMcpBackendReply, seedMcpBackendCallErr := seedMcpBackendB.Call(t.Context(), seedMcpBackendPrincipal(), "z-docs:view", seedMcpBackendArgs)
	require.NoError(t, seedMcpBackendCallErr)
	require.Equal(t, []mcpagg.InvokeRequest{{Server: "z-docs", Tool: "view", Params: seedMcpBackendArgs}}, *seedMcpBackendCalls)
	require.JSONEq(t, seedMcpBackendResult, string(seedMcpBackendReply))
}

func seedMcpBackendPolicyHidden(t *testing.T, _ string) {
	t.Helper()
	seedMcpBackendB, seedMcpBackendCalls := seedMcpBackendCollision(t)
	seedMcpBackendB.decide = func(_ context.Context, _, _, seedMcpBackendServer, seedMcpBackendTool string) toolpolicy.Decision {
		if seedMcpBackendServer == "a-docs" && seedMcpBackendTool == "index" {
			return toolpolicy.Decision{Action: toolpolicy.ActionDeny}
		}
		return toolpolicy.Decision{}
	}
	seedMcpBackendErr := seedMcpBackendCallError(t, seedMcpBackendB, "index", "not_found")
	require.NotContains(t, seedMcpBackendErr.Message, "a-docs")
	require.Equal(t, "policy_denied", seedMcpBackendCallError(t, seedMcpBackendB, "a-docs:index", "policy_denied").Code)
	require.Empty(t, *seedMcpBackendCalls)
}

func seedMcpBackendInvalidName(t *testing.T, _ string) {
	t.Helper()
	seedMcpBackendB, seedMcpBackendCalls := seedMcpBackendCollision(t)
	seedMcpBackendErr := seedMcpBackendCallError(t, seedMcpBackendB, "docs:", "not_found")
	require.Contains(t, seedMcpBackendErr.Message, "see tools/list")
	require.Empty(t, *seedMcpBackendCalls)
}

func seedMcpBackendCallError(t *testing.T, seedMcpBackendB mcpServerBackend, seedMcpBackendName, seedMcpBackendCode string) *mcpserver.ToolCallError {
	t.Helper()
	seedMcpBackendReply, seedMcpBackendErr := seedMcpBackendB.Call(t.Context(), seedMcpBackendPrincipal(), seedMcpBackendName, nil)
	var seedMcpBackendTyped *mcpserver.ToolCallError
	require.ErrorAs(t, seedMcpBackendErr, &seedMcpBackendTyped)
	require.Equal(t, seedMcpBackendCode, seedMcpBackendTyped.Code)
	require.Empty(t, seedMcpBackendReply)
	return seedMcpBackendTyped
}

func seedMcpBackendCallFailure(seedMcpBackendFault error, seedMcpBackendWant *mcpserver.ToolCallError) seedMcpBackendPosture {
	return func(t *testing.T, seedMcpBackendText string) {
		t.Helper()
		seedMcpBackendArgs := seedMcpBackendArguments(t, seedMcpBackendText)
		seedMcpBackendB := mcpServerBackend{gw: testGatewayForMCP(t)}
		seedMcpBackendB.invoke = func(_ context.Context, seedMcpBackendOrgID string, _ mcpagg.Identity, seedMcpBackendReq mcpagg.InvokeRequest) (json.RawMessage, error) {
			require.Equal(t, seedMcpBackendOrg, seedMcpBackendOrgID)
			require.Equal(t, mcpagg.InvokeRequest{Server: "docs", Tool: "view:v2", Params: seedMcpBackendArgs}, seedMcpBackendReq)
			return nil, fmt.Errorf("invoke adapter: %w", seedMcpBackendFault)
		}
		if seedMcpBackendWant != nil {
			seedMcpBackendReply, seedMcpBackendErr := seedMcpBackendB.Call(t.Context(), seedMcpBackendPrincipal(), "docs:view:v2", seedMcpBackendArgs)
			var seedMcpBackendTyped *mcpserver.ToolCallError
			require.ErrorAs(t, seedMcpBackendErr, &seedMcpBackendTyped)
			require.Equal(t, seedMcpBackendWant, seedMcpBackendTyped)
			require.Empty(t, seedMcpBackendReply)
			return
		}
		seedMcpBackendReply, seedMcpBackendErr := seedMcpBackendB.Call(t.Context(), seedMcpBackendPrincipal(), "docs:view:v2", seedMcpBackendArgs)
		require.ErrorIs(t, seedMcpBackendErr, seedMcpBackendFault)
		require.Empty(t, seedMcpBackendReply)
	}
}

func seedMcpBackendPrincipalRefusal(seedMcpBackendOrgID, seedMcpBackendAgentID string, seedMcpBackendStatus int, seedMcpBackendCode string) seedMcpBackendPosture {
	return func(t *testing.T, _ string) {
		t.Helper()
		seedMcpBackendG := testGatewayForMCP(t)
		seedMcpBackendG.mcpAgentName = func(context.Context, string) string {
			t.Error("rejected identities must never reach the agent name lookup")
			return "unexpected"
		}
		seedMcpBackendR := seedMcpBackendRequest(t.Context(), "/mcp", "{}")
		seedMcpBackendR.Header.Set("X-Org-Id", seedMcpBackendOrgID)
		seedMcpBackendR.Header.Set("X-Agent-Id", seedMcpBackendAgentID)
		seedMcpBackendP, seedMcpBackendErr := mcpStreamablePrincipal(seedMcpBackendG)(seedMcpBackendR)
		var seedMcpBackendTyped *mcpserver.PrincipalError
		require.ErrorAs(t, seedMcpBackendErr, &seedMcpBackendTyped)
		require.Equal(t, seedMcpBackendStatus, seedMcpBackendTyped.Status)
		require.Equal(t, seedMcpBackendCode, seedMcpBackendTyped.Code)
		require.Zero(t, seedMcpBackendP)
	}
}

func seedMcpBackendArguments(t *testing.T, seedMcpBackendText string) json.RawMessage {
	t.Helper()
	seedMcpBackendRaw, seedMcpBackendErr := json.Marshal(map[string]string{"query": strings.ToValidUTF8(seedMcpBackendText, "\uFFFD")})
	require.NoError(t, seedMcpBackendErr)
	return seedMcpBackendRaw
}

type seedMcpBackendRow []any

func (seedMcpBackendR seedMcpBackendRow) Scan(seedMcpBackendDest ...any) error {
	if len(seedMcpBackendR) != len(seedMcpBackendDest) {
		return fmt.Errorf("scan arity: scripted %d, requested %d", len(seedMcpBackendR), len(seedMcpBackendDest))
	}
	for seedMcpBackendI, seedMcpBackendValue := range seedMcpBackendR {
		seedMcpBackendTarget := reflect.ValueOf(seedMcpBackendDest[seedMcpBackendI]).Elem()
		seedMcpBackendFrom := reflect.ValueOf(seedMcpBackendValue)
		if !seedMcpBackendFrom.Type().AssignableTo(seedMcpBackendTarget.Type()) {
			return fmt.Errorf("scan column %d: %s cannot hold %s", seedMcpBackendI, seedMcpBackendTarget.Type(), seedMcpBackendFrom.Type())
		}
		seedMcpBackendTarget.Set(seedMcpBackendFrom)
	}
	return nil
}

type seedMcpBackendGrantRows struct {
	rt06EmptyRows
	seedMcpBackendRow
	seedMcpBackendSeen bool
}

func (seedMcpBackendR *seedMcpBackendGrantRows) Next() bool {
	seedMcpBackendNext := !seedMcpBackendR.seedMcpBackendSeen
	seedMcpBackendR.seedMcpBackendSeen = true
	return seedMcpBackendNext
}

func (seedMcpBackendR *seedMcpBackendGrantRows) Scan(seedMcpBackendDest ...any) error {
	return seedMcpBackendR.seedMcpBackendRow.Scan(seedMcpBackendDest...)
}

type seedMcpBackendRegistry struct {
	seedMcpBackendT         *testing.T
	seedMcpBackendURL       string
	seedMcpBackendServerErr error
	seedMcpBackendReads     []string
}

func (seedMcpBackendD *seedMcpBackendRegistry) QueryRow(_ context.Context, seedMcpBackendSQL string, seedMcpBackendArgs ...any) pgx.Row {
	switch {
	case strings.Contains(seedMcpBackendSQL, "WITH RECURSIVE chain"):
		seedMcpBackendD.seedMcpBackendReads = append(seedMcpBackendD.seedMcpBackendReads, "chain")
		require.Equal(seedMcpBackendD.seedMcpBackendT, []any{seedMcpBackendOrg, seedMcpBackendAgent}, seedMcpBackendArgs)
		return seedMcpBackendRow{1, true, []byte(`[{"server":"docs","tools":[]}]`)}
	case strings.Contains(seedMcpBackendSQL, "FROM mcp_servers"):
		seedMcpBackendD.seedMcpBackendReads = append(seedMcpBackendD.seedMcpBackendReads, "server")
		require.Equal(seedMcpBackendD.seedMcpBackendT, []any{seedMcpBackendOrg, "docs"}, seedMcpBackendArgs)
		if seedMcpBackendD.seedMcpBackendServerErr != nil {
			return scanRow{err: seedMcpBackendD.seedMcpBackendServerErr}
		}
		return seedMcpBackendRow{"srv-id", seedMcpBackendOrg, "docs", (*string)(nil), seedMcpBackendD.seedMcpBackendURL,
			"http-sse", []byte(`[]`), true, "auto", int64(1), time.Time{}, time.Time{}}
	case strings.Contains(seedMcpBackendSQL, "FROM mcp_server_grants"):
		seedMcpBackendD.seedMcpBackendReads = append(seedMcpBackendD.seedMcpBackendReads, "grant")
		require.Equal(seedMcpBackendD.seedMcpBackendT, []any{seedMcpBackendOrg, seedMcpBackendAgent, "docs"}, seedMcpBackendArgs)
		return seedMcpBackendGrant()
	default:
		seedMcpBackendD.seedMcpBackendT.Errorf("unexpected registry lookup: %s", seedMcpBackendSQL)
		return scanRow{err: errors.New("unexpected lookup")}
	}
}

func (seedMcpBackendD *seedMcpBackendRegistry) Query(_ context.Context, seedMcpBackendSQL string, seedMcpBackendArgs ...any) (pgx.Rows, error) {
	seedMcpBackendD.seedMcpBackendReads = append(seedMcpBackendD.seedMcpBackendReads, "grants")
	require.Contains(seedMcpBackendD.seedMcpBackendT, seedMcpBackendSQL, "FROM mcp_server_grants")
	require.Equal(seedMcpBackendD.seedMcpBackendT, []any{seedMcpBackendOrg, seedMcpBackendAgent}, seedMcpBackendArgs)
	return &seedMcpBackendGrantRows{seedMcpBackendRow: seedMcpBackendGrant()}, nil
}

func (seedMcpBackendD *seedMcpBackendRegistry) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	seedMcpBackendD.seedMcpBackendT.Error("discovery and invoke must not mutate registry rows")
	return pgconn.CommandTag{}, errors.New("unexpected registry mutation")
}

func seedMcpBackendGrant() seedMcpBackendRow {
	return seedMcpBackendRow{"grant-id", seedMcpBackendOrg, seedMcpBackendAgent, "docs", []byte(`[]`), []byte(`["invoke","list"]`), true, time.Time{}, time.Time{}}
}

type seedMcpBackendUpstream struct {
	seedMcpBackendT       *testing.T
	seedMcpBackendStatus  int
	seedMcpBackendErr     error
	seedMcpBackendMethods []string
	seedMcpBackendArgs    json.RawMessage
}

func (seedMcpBackendU *seedMcpBackendUpstream) RoundTrip(seedMcpBackendR *http.Request) (*http.Response, error) {
	defer func() { require.NoError(seedMcpBackendU.seedMcpBackendT, seedMcpBackendR.Body.Close()) }()
	seedMcpBackendT := seedMcpBackendU.seedMcpBackendT
	require.Equal(seedMcpBackendT, http.MethodPost, seedMcpBackendR.Method)
	require.Equal(seedMcpBackendT, "https://127.0.0.1/tools", seedMcpBackendR.URL.String())
	require.Equal(seedMcpBackendT, seedMcpBackendAgent, seedMcpBackendR.Header.Get("X-Yabanin-Agent-Id"))
	require.Equal(seedMcpBackendT, "Atlas", seedMcpBackendR.Header.Get("X-Yabanin-Agent-Name"))
	require.Equal(seedMcpBackendT, "maps", seedMcpBackendR.Header.Get("X-Yabanin-Team-Id"))
	require.Empty(seedMcpBackendT, seedMcpBackendR.Header.Get("Authorization"))
	var seedMcpBackendRPC struct {
		Method string `json:"method"`
		Params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"params"`
	}
	require.NoError(seedMcpBackendT, json.NewDecoder(seedMcpBackendR.Body).Decode(&seedMcpBackendRPC))
	seedMcpBackendU.seedMcpBackendMethods = append(seedMcpBackendU.seedMcpBackendMethods, seedMcpBackendRPC.Method)
	if seedMcpBackendU.seedMcpBackendErr != nil {
		return nil, seedMcpBackendU.seedMcpBackendErr
	}
	seedMcpBackendReply := seedMcpBackendResult
	if seedMcpBackendRPC.Method == "tools/list" {
		seedMcpBackendReply = `{"tools":[{"name":"search","description":"Search the map index"}]}`
	} else {
		require.Equal(seedMcpBackendT, "tools/call", seedMcpBackendRPC.Method)
		require.Equal(seedMcpBackendT, "search", seedMcpBackendRPC.Params.Name)
		require.JSONEq(seedMcpBackendT, string(seedMcpBackendU.seedMcpBackendArgs), string(seedMcpBackendRPC.Params.Arguments))
	}
	return &http.Response{StatusCode: seedMcpBackendU.seedMcpBackendStatus, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":` + seedMcpBackendReply + `}`))}, nil
}

type seedMcpBackendProxyFixture struct {
	seedMcpBackendGateway   *gateway
	seedMcpBackendProxy     *mcpagg.Proxy
	seedMcpBackendDB        *seedMcpBackendRegistry
	seedMcpBackendTransport *seedMcpBackendUpstream
	seedMcpBackendAudit     []mcpagg.AuditEvent
	seedMcpBackendNames     []string
	seedMcpBackendLogs      bytes.Buffer
}

func (seedMcpBackendX *seedMcpBackendProxyFixture) Log(_ context.Context, seedMcpBackendEvent mcpagg.AuditEvent) error {
	seedMcpBackendX.seedMcpBackendAudit = append(seedMcpBackendX.seedMcpBackendAudit, seedMcpBackendEvent)
	return nil
}

func seedMcpBackendProxy(t *testing.T, seedMcpBackendStatus int, seedMcpBackendArgs json.RawMessage, seedMcpBackendHook mcpagg.Hook) *seedMcpBackendProxyFixture {
	t.Helper()
	seedMcpBackendDB := &seedMcpBackendRegistry{seedMcpBackendT: t, seedMcpBackendURL: "https://127.0.0.1/tools"}
	seedMcpBackendTransport := &seedMcpBackendUpstream{seedMcpBackendT: t, seedMcpBackendStatus: seedMcpBackendStatus, seedMcpBackendArgs: seedMcpBackendArgs}
	seedMcpBackendX := &seedMcpBackendProxyFixture{seedMcpBackendDB: seedMcpBackendDB, seedMcpBackendTransport: seedMcpBackendTransport}
	seedMcpBackendAllow, seedMcpBackendErr := ssrf.NewAllowListTrustingExactPins([]string{"127.0.0.1"})
	require.NoError(t, seedMcpBackendErr)
	seedMcpBackendConfig := mcpagg.NewDefaultConfig()
	seedMcpBackendConfig.HTTP = &http.Client{Transport: seedMcpBackendTransport}
	seedMcpBackendStore := mcpagg.NewStore(seedMcpBackendDB)
	seedMcpBackendX.seedMcpBackendProxy = mcpagg.NewProxy(seedMcpBackendStore, seedMcpBackendConfig, seedMcpBackendAllow, seedMcpBackendHook, seedMcpBackendX)
	seedMcpBackendX.seedMcpBackendGateway = &gateway{
		mcpStore: seedMcpBackendStore,
		mcpProxy: seedMcpBackendX.seedMcpBackendProxy,
		log:      slog.New(slog.NewTextHandler(&seedMcpBackendX.seedMcpBackendLogs, nil)),
		mcpAgentName: func(_ context.Context, seedMcpBackendID string) string {
			seedMcpBackendX.seedMcpBackendNames = append(seedMcpBackendX.seedMcpBackendNames, seedMcpBackendID)
			return "Atlas"
		},
	}
	return seedMcpBackendX
}

func seedMcpBackendNativeWire(t *testing.T, seedMcpBackendText string) {
	t.Helper()
	seedMcpBackendArgs := seedMcpBackendArguments(t, seedMcpBackendText)
	seedMcpBackendX := seedMcpBackendProxy(t, http.StatusOK, seedMcpBackendArgs, nil)
	seedMcpBackendG := seedMcpBackendX.seedMcpBackendGateway
	seedMcpBackendG.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{
		{OrgID: seedMcpBackendOrg, Name: "allow-docs", Subject: "*", Server: "docs", Tool: "search", Action: toolpolicy.ActionAllow, Enabled: true},
	}}, 0)
	seedMcpBackendHandler := mcpserver.New(mcpserver.Config{Principal: mcpStreamablePrincipal(seedMcpBackendG)}, mcpServerBackend{gw: seedMcpBackendG}, seedMcpBackendG.log, []byte("fixture-signing-material"))
	seedMcpBackendList := seedMcpBackendNativeRPC(t, seedMcpBackendHandler, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var seedMcpBackendCatalog struct {
		Tools []mcpserver.ToolDesc `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(seedMcpBackendList, &seedMcpBackendCatalog))
	require.Equal(t, []mcpserver.ToolDesc{{Name: "search", Description: "Search the map index"}}, seedMcpBackendCatalog.Tools)
	seedMcpBackendCall := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%s,"arguments":%s}}`,
		mustJSON(t, seedMcpBackendCatalog.Tools[0].Name), seedMcpBackendArgs)
	require.JSONEq(t, seedMcpBackendResult, string(seedMcpBackendNativeRPC(t, seedMcpBackendHandler, seedMcpBackendCall)))
	require.Equal(t, []string{"tools/list", "tools/list", "tools/call"}, seedMcpBackendX.seedMcpBackendTransport.seedMcpBackendMethods)
	require.Equal(t, []string{seedMcpBackendAgent, seedMcpBackendAgent}, seedMcpBackendX.seedMcpBackendNames)
	seedMcpBackendCheckAudit(t, seedMcpBackendX, seedMcpBackendArgs)
}

func seedMcpBackendNativeRPC(t *testing.T, seedMcpBackendHandler http.Handler, seedMcpBackendBody string) json.RawMessage {
	t.Helper()
	seedMcpBackendW := httptest.NewRecorder()
	seedMcpBackendHandler.ServeHTTP(seedMcpBackendW, seedMcpBackendRequest(t.Context(), "/mcp", seedMcpBackendBody))
	require.Equal(t, http.StatusOK, seedMcpBackendW.Code, seedMcpBackendW.Body.String())
	var seedMcpBackendReply struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	require.NoError(t, json.Unmarshal(seedMcpBackendW.Body.Bytes(), &seedMcpBackendReply))
	require.Empty(t, seedMcpBackendReply.Error)
	require.NotEmpty(t, seedMcpBackendReply.Result)
	return seedMcpBackendReply.Result
}

func seedMcpBackendCheckAudit(t *testing.T, seedMcpBackendX *seedMcpBackendProxyFixture, seedMcpBackendArgs json.RawMessage) {
	t.Helper()
	require.Len(t, seedMcpBackendX.seedMcpBackendAudit, 1)
	seedMcpBackendEvent := seedMcpBackendX.seedMcpBackendAudit[0]
	require.Equal(t, seedMcpBackendOrg, seedMcpBackendEvent.OrgID)
	require.Equal(t, seedMcpBackendAgent, seedMcpBackendEvent.AgentID)
	require.Equal(t, "maps", seedMcpBackendEvent.TeamID)
	require.Equal(t, "mcp-req", seedMcpBackendEvent.RequestID)
	require.Equal(t, "mcp-task", seedMcpBackendEvent.TaskID)
	require.Equal(t, "docs", seedMcpBackendEvent.ServerName)
	require.Equal(t, "search", seedMcpBackendEvent.Tool)
	require.Equal(t, "ok", seedMcpBackendEvent.Outcome)
	require.Equal(t, http.StatusOK, seedMcpBackendEvent.UpstreamStatus)
	require.JSONEq(t, string(seedMcpBackendArgs), string(seedMcpBackendEvent.ParamsRedacted))
}

type seedMcpBackendErrorBody struct {
	Code    string `json:"code"`
	Type    string `json:"type"`
	Message string `json:"message"`
	Kind    string `json:"kind"`
	URL     string `json:"url"`
}

func seedMcpBackendHTTPError(t *testing.T, seedMcpBackendW *httptest.ResponseRecorder, seedMcpBackendStatus int, seedMcpBackendCode, seedMcpBackendMessage string) seedMcpBackendErrorBody {
	t.Helper()
	require.Equal(t, seedMcpBackendStatus, seedMcpBackendW.Code, seedMcpBackendW.Body.String())
	var seedMcpBackendBody struct {
		Error seedMcpBackendErrorBody `json:"error"`
	}
	require.NoError(t, json.Unmarshal(seedMcpBackendW.Body.Bytes(), &seedMcpBackendBody))
	if seedMcpBackendCode == "mcp_auth_required" {
		require.Equal(t, seedMcpBackendCode, seedMcpBackendBody.Error.Code)
		require.Empty(t, seedMcpBackendBody.Error.Type)
	} else {
		require.Equal(t, seedMcpBackendCode, seedMcpBackendBody.Error.Type)
		require.Empty(t, seedMcpBackendBody.Error.Code)
	}
	require.Contains(t, seedMcpBackendBody.Error.Message, seedMcpBackendMessage)
	return seedMcpBackendBody.Error
}

func seedMcpBackendInvokeRequest(t *testing.T, seedMcpBackendArgs json.RawMessage) *http.Request {
	t.Helper()
	return seedMcpBackendRequest(t.Context(), "/api/mcp/invoke", `{"server":"docs","tool":"search","params":`+string(seedMcpBackendArgs)+`}`)
}

func seedMcpBackendInvokeEarly(seedMcpBackendStage string, seedMcpBackendStatus int, seedMcpBackendCode, seedMcpBackendMessage string) seedMcpBackendPosture {
	return func(t *testing.T, seedMcpBackendText string) {
		t.Helper()
		seedMcpBackendArgs := seedMcpBackendArguments(t, seedMcpBackendText)
		seedMcpBackendX := seedMcpBackendProxy(t, http.StatusOK, seedMcpBackendArgs, nil)
		seedMcpBackendR := seedMcpBackendInvokeRequest(t, seedMcpBackendArgs)
		seedMcpBackendPrepareEarly(seedMcpBackendX.seedMcpBackendGateway, seedMcpBackendR, seedMcpBackendStage)
		seedMcpBackendW := httptest.NewRecorder()
		seedMcpBackendX.seedMcpBackendGateway.mcpInvoke(seedMcpBackendW, seedMcpBackendR)
		if seedMcpBackendCode == "" {
			require.Equal(t, seedMcpBackendStatus, seedMcpBackendW.Code)
			require.Empty(t, seedMcpBackendW.Body.String())
		} else {
			seedMcpBackendHTTPError(t, seedMcpBackendW, seedMcpBackendStatus, seedMcpBackendCode, seedMcpBackendMessage)
		}
		require.Empty(t, seedMcpBackendX.seedMcpBackendDB.seedMcpBackendReads)
		require.Empty(t, seedMcpBackendX.seedMcpBackendTransport.seedMcpBackendMethods)
		require.Empty(t, seedMcpBackendX.seedMcpBackendAudit)
	}
}

func seedMcpBackendPrepareEarly(seedMcpBackendG *gateway, seedMcpBackendR *http.Request, seedMcpBackendStage string) {
	switch seedMcpBackendStage {
	case "disabled":
		seedMcpBackendG.mcpProxy = nil
	case "org missing":
		seedMcpBackendR.Header.Del("X-Org-Id")
	case "non-agent":
		seedMcpBackendR.Header.Del("X-Agent-Id")
	case "invalid JSON":
		seedMcpBackendR.Body = io.NopCloser(strings.NewReader(`{"server":`))
	case "builtin":
		seedMcpBackendR.Body = io.NopCloser(strings.NewReader(`{"server":"yabanin","tool":"search"}`))
	case "policy":
		seedMcpBackendG.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{
			{OrgID: seedMcpBackendOrg, Name: "deny-search", Subject: "*", Server: "*", Tool: "search", Action: toolpolicy.ActionDeny, Enabled: true},
		}}, 0)
	}
}

type seedMcpBackendDenyHook struct{}

func (seedMcpBackendDenyHook) Scan(_ context.Context, seedMcpBackendParams []byte) ([]byte, string, string) {
	return seedMcpBackendParams, "params rejected by hook", "enforce"
}

func seedMcpBackendInvokeError(seedMcpBackendStage string, seedMcpBackendUpStatus, seedMcpBackendStatus int, seedMcpBackendCode, seedMcpBackendMessage string, seedMcpBackendHits int) seedMcpBackendPosture {
	return func(t *testing.T, seedMcpBackendText string) {
		t.Helper()
		seedMcpBackendArgs := seedMcpBackendArguments(t, seedMcpBackendText)
		var seedMcpBackendHook mcpagg.Hook
		if seedMcpBackendStage == "hook" {
			seedMcpBackendHook = seedMcpBackendDenyHook{}
		}
		seedMcpBackendX := seedMcpBackendProxy(t, seedMcpBackendUpStatus, seedMcpBackendArgs, seedMcpBackendHook)
		seedMcpBackendPrepareError(seedMcpBackendX, seedMcpBackendStage)
		seedMcpBackendW := httptest.NewRecorder()
		seedMcpBackendX.seedMcpBackendGateway.mcpInvoke(seedMcpBackendW, seedMcpBackendInvokeRequest(t, seedMcpBackendArgs))
		seedMcpBackendHTTPError(t, seedMcpBackendW, seedMcpBackendStatus, seedMcpBackendCode, seedMcpBackendMessage)
		require.Len(t, seedMcpBackendX.seedMcpBackendTransport.seedMcpBackendMethods, seedMcpBackendHits)
		if seedMcpBackendStage == "registry" {
			require.NotContains(t, seedMcpBackendW.Body.String(), "registry disconnected")
			require.Contains(t, seedMcpBackendX.seedMcpBackendLogs.String(), "registry disconnected")
			require.Empty(t, seedMcpBackendX.seedMcpBackendAudit)
			return
		}
		require.Len(t, seedMcpBackendX.seedMcpBackendAudit, 1)
		require.Equal(t, seedMcpBackendUpStatus, seedMcpBackendX.seedMcpBackendAudit[0].UpstreamStatus)
	}
}

type seedMcpBackendDenyArgs struct{}

func (seedMcpBackendDenyArgs) GuardArgs(context.Context, string, string, string, string, json.RawMessage) toolpolicy.ArgsReport {
	return toolpolicy.ArgsReport{Denied: true, Reason: "server-specific args denial"}
}

func (seedMcpBackendDenyArgs) GuardResult(context.Context, string, string, string, string, json.RawMessage) toolpolicy.ResultReport {
	return toolpolicy.ResultReport{}
}

func seedMcpBackendPrepareError(seedMcpBackendX *seedMcpBackendProxyFixture, seedMcpBackendStage string) {
	switch seedMcpBackendStage {
	case "missing":
		seedMcpBackendX.seedMcpBackendDB.seedMcpBackendServerErr = pgx.ErrNoRows
	case "registry":
		seedMcpBackendX.seedMcpBackendDB.seedMcpBackendServerErr = errors.New("registry disconnected")
	case "guard URL":
		seedMcpBackendX.seedMcpBackendDB.seedMcpBackendURL = "http://127.0.0.1/tools"
	case "args":
		seedMcpBackendX.seedMcpBackendProxy.WithToolGuard(seedMcpBackendDenyArgs{})
	case "timeout":
		seedMcpBackendX.seedMcpBackendTransport.seedMcpBackendErr = context.DeadlineExceeded
	}
}

type seedMcpBackendNoCredential struct {
	seedMcpBackendCalls     [][]string
	seedMcpBackendRefreshes int
}

func (seedMcpBackendC *seedMcpBackendNoCredential) AuthHeaders(_ context.Context, seedMcpBackendOrgID, seedMcpBackendServer, seedMcpBackendAgentID string) (map[string][]string, string, error) {
	seedMcpBackendC.seedMcpBackendCalls = append(seedMcpBackendC.seedMcpBackendCalls, []string{seedMcpBackendOrgID, seedMcpBackendServer, seedMcpBackendAgentID})
	return nil, mcpagg.CredKindNone, nil
}

func (seedMcpBackendC *seedMcpBackendNoCredential) OnUpstreamUnauthorized(context.Context, string, string, string, string) (map[string][]string, bool, error) {
	seedMcpBackendC.seedMcpBackendRefreshes++
	return nil, false, errors.New("cannot refresh a missing credential")
}

func seedMcpBackendInvokeAuth(t *testing.T, seedMcpBackendText string) {
	t.Helper()
	seedMcpBackendArgs := seedMcpBackendArguments(t, seedMcpBackendText)
	seedMcpBackendX := seedMcpBackendProxy(t, http.StatusUnauthorized, seedMcpBackendArgs, nil)
	seedMcpBackendCred := &seedMcpBackendNoCredential{}
	seedMcpBackendX.seedMcpBackendProxy.WithCredsSource(seedMcpBackendCred)
	seedMcpBackendW := httptest.NewRecorder()
	seedMcpBackendX.seedMcpBackendGateway.mcpInvoke(seedMcpBackendW, seedMcpBackendInvokeRequest(t, seedMcpBackendArgs))
	seedMcpBackendBody := seedMcpBackendHTTPError(t, seedMcpBackendW, http.StatusUnauthorized, "mcp_auth_required", "no usable credential")
	require.Equal(t, "application/json; charset=utf-8", seedMcpBackendW.Header().Get("Content-Type"))
	require.Equal(t, "nosniff", seedMcpBackendW.Header().Get("X-Content-Type-Options"))
	require.Equal(t, "headers", seedMcpBackendBody.Kind)
	require.Equal(t, "/api/mcp/credentials/docs", seedMcpBackendBody.URL)
	require.Equal(t, [][]string{{seedMcpBackendOrg, "docs", seedMcpBackendAgent}}, seedMcpBackendCred.seedMcpBackendCalls)
	require.Zero(t, seedMcpBackendCred.seedMcpBackendRefreshes)
	require.Equal(t, []string{"tools/call"}, seedMcpBackendX.seedMcpBackendTransport.seedMcpBackendMethods)
	require.Len(t, seedMcpBackendX.seedMcpBackendAudit, 1)
	require.Equal(t, "auth_required", seedMcpBackendX.seedMcpBackendAudit[0].Outcome)
}

type seedMcpBackendBrokenWriter struct {
	*httptest.ResponseRecorder
	seedMcpBackendWrites int
}

func (seedMcpBackendW *seedMcpBackendBrokenWriter) Write([]byte) (int, error) {
	seedMcpBackendW.seedMcpBackendWrites++
	return 0, errors.New("downstream connection closed")
}

func seedMcpBackendInvokeOutput(seedMcpBackendDisconnect bool) seedMcpBackendPosture {
	return func(t *testing.T, seedMcpBackendText string) {
		t.Helper()
		seedMcpBackendArgs := seedMcpBackendArguments(t, seedMcpBackendText)
		seedMcpBackendX := seedMcpBackendProxy(t, http.StatusOK, seedMcpBackendArgs, nil)
		seedMcpBackendW := httptest.NewRecorder()
		seedMcpBackendBroken := &seedMcpBackendBrokenWriter{ResponseRecorder: seedMcpBackendW}
		var seedMcpBackendWriter http.ResponseWriter = seedMcpBackendW
		if seedMcpBackendDisconnect {
			seedMcpBackendWriter = seedMcpBackendBroken
		}
		seedMcpBackendX.seedMcpBackendGateway.mcpInvoke(seedMcpBackendWriter, seedMcpBackendInvokeRequest(t, seedMcpBackendArgs))
		require.Equal(t, http.StatusOK, seedMcpBackendW.Code)
		require.Equal(t, "application/json", seedMcpBackendW.Header().Get("Content-Type"))
		require.Equal(t, []string{"tools/call"}, seedMcpBackendX.seedMcpBackendTransport.seedMcpBackendMethods)
		seedMcpBackendCheckAudit(t, seedMcpBackendX, seedMcpBackendArgs)
		if seedMcpBackendDisconnect {
			require.Equal(t, 1, seedMcpBackendBroken.seedMcpBackendWrites, "a failed response write must not be retried")
			require.Contains(t, seedMcpBackendX.seedMcpBackendLogs.String(), "downstream connection closed")
			require.Empty(t, seedMcpBackendW.Body.String())
			return
		}
		require.JSONEq(t, seedMcpBackendResult, seedMcpBackendW.Body.String())
	}
}

func fuzzSeedMcpBackendAudit(seedMcpBackendF *fuzzSeedRegistrar) {
	seedMcpBackendRun(seedMcpBackendF, []seedMcpBackendPosture{
		seedMcpBackendAuditPublish,
		seedMcpBackendAuditFailure("upstream_error", http.StatusBadGateway, "https://docs.invalid/mcp", "mcp:upstream_error (upstream 502)"),
		seedMcpBackendAuditFailure("denied", 0, "", "mcp:denied"),
		seedMcpBackendAuditDisabled,
	})
}

func seedMcpBackendAuditFailure(seedMcpBackendOutcome string, seedMcpBackendStatus int, seedMcpBackendURL, seedMcpBackendError string) seedMcpBackendPosture {
	return func(t *testing.T, _ string) {
		t.Helper()
		seedMcpBackendEvent := mcpAuditEvent(mcpagg.AuditEvent{
			OrgID: seedMcpBackendOrg, AgentID: seedMcpBackendAgent, ServerName: "docs", Tool: "view", RequestID: "failure-req",
			Outcome: seedMcpBackendOutcome, UpstreamStatus: seedMcpBackendStatus, UpstreamURL: seedMcpBackendURL,
		})
		require.Equal(t, "request.failed", seedMcpBackendEvent.EventType)
		require.Equal(t, "mcp:docs:view", seedMcpBackendEvent.ModelUsed)
		require.Equal(t, "failure-req", seedMcpBackendEvent.RequestID)
		require.Equal(t, int64(seedMcpBackendStatus), seedMcpBackendEvent.StatusCode)
		require.Equal(t, seedMcpBackendURL, seedMcpBackendEvent.UpstreamURL)
		require.Equal(t, seedMcpBackendError, seedMcpBackendEvent.Error)
		require.Empty(t, seedMcpBackendEvent.Payload)
	}
}

func seedMcpBackendAuditDisabled(t *testing.T, seedMcpBackendText string) {
	t.Helper()
	var seedMcpBackendLogs bytes.Buffer
	seedMcpBackendA := mcpAuditLogger{log: slog.New(slog.NewTextHandler(&seedMcpBackendLogs, nil))}
	require.NoError(t, seedMcpBackendA.Log(t.Context(), mcpagg.AuditEvent{ParamsRedacted: seedMcpBackendArguments(t, seedMcpBackendText), Outcome: "denied"}))
	require.Empty(t, seedMcpBackendLogs.String())
}

type seedMcpBackendRedisCapture chan []any

func (seedMcpBackendRedisCapture) DialHook(seedMcpBackendNext redis.DialHook) redis.DialHook {
	return seedMcpBackendNext
}

func (seedMcpBackendRedisCapture) ProcessPipelineHook(seedMcpBackendNext redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return seedMcpBackendNext
}

func (seedMcpBackendC seedMcpBackendRedisCapture) ProcessHook(seedMcpBackendNext redis.ProcessHook) redis.ProcessHook {
	return func(seedMcpBackendCtx context.Context, seedMcpBackendCmd redis.Cmder) error {
		seedMcpBackendAdd, seedMcpBackendOK := seedMcpBackendCmd.(*redis.StringCmd)
		if !seedMcpBackendOK || seedMcpBackendAdd.Name() != "xadd" {
			return seedMcpBackendNext(seedMcpBackendCtx, seedMcpBackendCmd)
		}
		if seedMcpBackendErr := seedMcpBackendCtx.Err(); seedMcpBackendErr != nil {
			return seedMcpBackendErr
		}
		seedMcpBackendAdd.SetVal("1-0")
		seedMcpBackendC <- seedMcpBackendAdd.Args()
		return nil
	}
}

func seedMcpBackendRejectDial(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("audit seed only permits scripted XADD")
}

func seedMcpBackendAuditPublish(t *testing.T, seedMcpBackendText string) {
	t.Helper()
	seedMcpBackendRedis := redis.NewClient(&redis.Options{Dialer: seedMcpBackendRejectDial, MaxRetries: -1})
	t.Cleanup(func() { require.NoError(t, seedMcpBackendRedis.Close()) })
	seedMcpBackendCapture := make(seedMcpBackendRedisCapture, 8)
	seedMcpBackendRedis.AddHook(seedMcpBackendCapture)
	seedMcpBackendA := mcpAuditLogger{publisher: eventpub.NewRedisPublisher(seedMcpBackendRedis, "mcp-test-events"), log: testLogger()}
	seedMcpBackendCtx, seedMcpBackendCancel := context.WithCancel(t.Context())
	seedMcpBackendCancel()
	seedMcpBackendQuery := fmt.Sprintf("redacted catalog query, %d bytes", len(seedMcpBackendText))
	seedMcpBackendPayload := seedMcpBackendArguments(t, seedMcpBackendQuery)
	requirePublishQuiescence(t)
	t.Cleanup(func() { requirePublishQuiescence(t) })
	require.NoError(t, seedMcpBackendA.Log(seedMcpBackendCtx, mcpagg.AuditEvent{
		OrgID: seedMcpBackendOrg, AgentID: seedMcpBackendAgent, TeamID: "maps", RequestID: "audit-req", TaskID: "audit-task",
		ServerName: "docs", Tool: "view", ParamsRedacted: seedMcpBackendPayload, LatencyMS: 17,
		Outcome: "ok", UpstreamStatus: http.StatusOK, UpstreamURL: "https://docs.invalid/mcp",
	}))
	seedMcpBackendValues := seedMcpBackendAuditValues(t, seedMcpBackendCapture)
	seedMcpBackendCheckAuditValues(t, seedMcpBackendValues)
	seedMcpBackendPayloadWire, seedMcpBackendOK := seedMcpBackendValues["payload"].(string)
	require.True(t, seedMcpBackendOK)
	var seedMcpBackendDecoded map[string]string
	require.NoError(t, json.Unmarshal([]byte(seedMcpBackendPayloadWire), &seedMcpBackendDecoded))
	require.Equal(t, map[string]string{"query": seedMcpBackendQuery}, seedMcpBackendDecoded)
}

func seedMcpBackendAuditValues(t *testing.T, seedMcpBackendC seedMcpBackendRedisCapture) map[string]any {
	t.Helper()
	select {
	case seedMcpBackendArgs := <-seedMcpBackendC:
		require.Greater(t, len(seedMcpBackendArgs), 6)
		require.Equal(t, []any{"xadd", "mcp-test-events"}, seedMcpBackendArgs[:2])
		require.Equal(t, "*", seedMcpBackendArgs[5])
		require.Zero(t, len(seedMcpBackendArgs)%2)
		seedMcpBackendValues := make(map[string]any)
		for seedMcpBackendI := 6; seedMcpBackendI < len(seedMcpBackendArgs); seedMcpBackendI += 2 {
			seedMcpBackendName, seedMcpBackendOK := seedMcpBackendArgs[seedMcpBackendI].(string)
			require.True(t, seedMcpBackendOK)
			seedMcpBackendValues[seedMcpBackendName] = seedMcpBackendArgs[seedMcpBackendI+1]
		}
		return seedMcpBackendValues
	case <-time.After(time.Second):
		t.Fatal("no audit XADD after caller canceled")
		return nil
	}
}

func seedMcpBackendCheckAuditValues(t *testing.T, seedMcpBackendValues map[string]any) {
	t.Helper()
	for seedMcpBackendName, seedMcpBackendWant := range map[string]string{
		"event_type": "request.completed", "source": "gateway", "model_requested": "mcp", "model_used": "mcp:docs:view",
		"org_id": seedMcpBackendOrg, "agent_id": seedMcpBackendAgent, "team_id": "maps", "task_id": "audit-task", "request_id": "audit-req",
		"status_code": "200", "duration_ms": "17", "tokens_in": "0", "tokens_out": "0", "method": "POST", "error": "",
		"upstream_url": "https://docs.invalid/mcp", "labels": "",
	} {
		require.Equal(t, seedMcpBackendWant, seedMcpBackendValues[seedMcpBackendName], seedMcpBackendName)
	}
	require.NotContains(t, seedMcpBackendValues, "upstream_payload")
	require.NotContains(t, seedMcpBackendValues, "upstream_response")
}

func fuzzSeedMcpBackendSessionKeys(seedMcpBackendF *fuzzSeedRegistrar) {
	seedMcpBackendRun(seedMcpBackendF, []seedMcpBackendPosture{
		seedMcpBackendSessionPool, seedMcpBackendMintLabelRejection, seedMcpBackendMintInsertFailure,
		seedMcpBackendRevokeNoPurge("", true), seedMcpBackendRevokeNoPurge("resolver-row-hash", false),
		seedMcpBackendSessionBadID, seedMcpBackendUsageModelOutage, seedMcpBackendUsageBadGroup,
	})
}

func seedMcpBackendSessionPool(t *testing.T, _ string) {
	t.Helper()
	// Session visibility is checked before the pool is allowed to acquire a connection.
	seedMcpBackendPool := &pgxpool.Pool{}
	seedMcpBackendG := &gateway{dbPool: seedMcpBackendPool}
	require.Same(t, seedMcpBackendPool, seedMcpBackendG.sessions())
	seedMcpBackendW := httptest.NewRecorder()
	seedMcpBackendG.mintSessionKey(seedMcpBackendW, mintReq(t, principal{APIKeyID: "read-only"}, "{}"))
	seedMcpBackendHTTPError(t, seedMcpBackendW, http.StatusForbidden, "session_mint_not_allowed", "cannot mint session keys")
}

func seedMcpBackendMintLabelRejection(t *testing.T, seedMcpBackendText string) {
	t.Helper()
	seedMcpBackendDB := &scriptDB{}
	seedMcpBackendKV := &memSessionKV{}
	seedMcpBackendG := mintGW(seedMcpBackendDB, seedMcpBackendKV, nil)
	seedMcpBackendPolicy := labels.DefaultPolicy()
	seedMcpBackendPolicy.OnInvalid = "reject"
	seedMcpBackendCompiled, seedMcpBackendErr := seedMcpBackendPolicy.Compile()
	require.NoError(t, seedMcpBackendErr)
	seedMcpBackendG.labelPolicy = func(context.Context, string) *labels.Compiled { return seedMcpBackendCompiled }
	seedMcpBackendBody := `{"labels":{"private%key":` + mustJSON(t, seedMcpBackendText) + `}}`
	seedMcpBackendW := httptest.NewRecorder()
	seedMcpBackendG.mintSessionKey(seedMcpBackendW, mintReq(t, principal{APIKeyID: "parent", CanMintSessions: true}, seedMcpBackendBody))
	seedMcpBackendHTTPError(t, seedMcpBackendW, http.StatusBadRequest, "invalid_labels", "private%key")
	require.Empty(t, seedMcpBackendDB.inserts)
	require.Empty(t, seedMcpBackendKV.n, "a rejected label never spends a mint slot")
}

type seedMcpBackendInsertFailure struct {
	scriptDB
	seedMcpBackendWrite []any
}

func (seedMcpBackendD *seedMcpBackendInsertFailure) QueryRow(seedMcpBackendCtx context.Context, seedMcpBackendSQL string, seedMcpBackendArgs ...any) pgx.Row {
	if strings.Contains(seedMcpBackendSQL, "INSERT INTO session_keys") {
		seedMcpBackendD.seedMcpBackendWrite = seedMcpBackendArgs
		return scanRow{err: errors.New("session row insert refused")}
	}
	return seedMcpBackendD.scriptDB.QueryRow(seedMcpBackendCtx, seedMcpBackendSQL, seedMcpBackendArgs...)
}

func seedMcpBackendMintInsertFailure(t *testing.T, _ string) {
	t.Helper()
	var seedMcpBackendLogs bytes.Buffer
	seedMcpBackendDB := &seedMcpBackendInsertFailure{}
	seedMcpBackendG := mintGW(&seedMcpBackendDB.scriptDB, nil, &seedMcpBackendLogs)
	seedMcpBackendG.sessionDB = seedMcpBackendDB
	seedMcpBackendW := httptest.NewRecorder()
	seedMcpBackendG.mintSessionKey(seedMcpBackendW, mintReq(t, principal{APIKeyID: "parent", CanMintSessions: true}, `{"name":"incident followup"}`))
	seedMcpBackendHTTPError(t, seedMcpBackendW, http.StatusInternalServerError, "session_mint_failed", "could not mint a session key")
	require.Len(t, seedMcpBackendDB.seedMcpBackendWrite, 9)
	require.Equal(t, []any{"org-1", "parent", "incident followup"}, seedMcpBackendDB.seedMcpBackendWrite[1:4])
	require.NotContains(t, seedMcpBackendW.Body.String(), "session row insert refused")
	require.NotContains(t, seedMcpBackendW.Body.String(), "ybs_")
	require.Contains(t, seedMcpBackendLogs.String(), "session mint rate limit skipped; redis unavailable")
	require.Contains(t, seedMcpBackendLogs.String(), "session row insert refused")
}

func seedMcpBackendRevokeNoPurge(seedMcpBackendHash string, seedMcpBackendRedisAvailable bool) seedMcpBackendPosture {
	return func(t *testing.T, _ string) {
		t.Helper()
		seedMcpBackendDB := &scriptDB{loads: map[string]sessionRow{"session": {id: "session", parentID: "parent", keyHash: seedMcpBackendHash}}}
		seedMcpBackendG := mintGW(seedMcpBackendDB, nil, nil)
		seedMcpBackendKV := &memSessionKV{}
		if seedMcpBackendRedisAvailable {
			seedMcpBackendG.sessionKV = seedMcpBackendKV
		}
		seedMcpBackendRouter := chi.NewRouter()
		seedMcpBackendRouter.Delete("/session-keys/{id}", seedMcpBackendG.revokeSessionKey)
		seedMcpBackendR := httptest.NewRequestWithContext(withPrincipal(t.Context(), principal{APIKeyID: "parent"}), http.MethodDelete, "/session-keys/session", nil)
		seedMcpBackendW := httptest.NewRecorder()
		seedMcpBackendRouter.ServeHTTP(seedMcpBackendW, seedMcpBackendR)
		require.Equal(t, http.StatusNoContent, seedMcpBackendW.Code)
		require.NotNil(t, seedMcpBackendDB.loads["session"].revokedAt)
		require.Empty(t, seedMcpBackendKV.dels)
	}
}

func seedMcpBackendSessionBadID(t *testing.T, _ string) {
	t.Helper()
	seedMcpBackendDB := &scriptDB{lookupErr: &pgconn.PgError{Code: "22P02", Message: "invalid input syntax for type uuid"}}
	seedMcpBackendG := mintGW(seedMcpBackendDB, nil, nil)
	seedMcpBackendRouter := chi.NewRouter()
	seedMcpBackendRouter.Get("/session-keys/{id}/usage", seedMcpBackendG.sessionKeyUsage)
	seedMcpBackendR := httptest.NewRequestWithContext(withPrincipal(t.Context(), principal{APIKeyID: "parent"}), http.MethodGet, "/session-keys/not-a-uuid/usage", nil)
	seedMcpBackendW := httptest.NewRecorder()
	seedMcpBackendRouter.ServeHTTP(seedMcpBackendW, seedMcpBackendR)
	seedMcpBackendHTTPError(t, seedMcpBackendW, http.StatusNotFound, "not_found", "session key not found")
	require.NotContains(t, seedMcpBackendW.Body.String(), "uuid")
	require.Empty(t, seedMcpBackendDB.usageArgs)
}

func seedMcpBackendUsage(t *testing.T, seedMcpBackendG *gateway, seedMcpBackendQuery string) *httptest.ResponseRecorder {
	t.Helper()
	seedMcpBackendCtx := withPrincipal(t.Context(), principal{APIKeyID: "parent", CanReadUsage: true})
	seedMcpBackendR := httptest.NewRequestWithContext(seedMcpBackendCtx, http.MethodGet, "/v1/yabanin/usage?"+seedMcpBackendQuery, nil)
	seedMcpBackendR.Header.Set("X-Org-Id", seedMcpBackendOrg)
	seedMcpBackendW := httptest.NewRecorder()
	seedMcpBackendG.ownUsage(seedMcpBackendW, seedMcpBackendR)
	return seedMcpBackendW
}

func seedMcpBackendUsageModelOutage(t *testing.T, _ string) {
	t.Helper()
	seedMcpBackendDB := &scriptDB{usage: []any{int64(12), int64(90), int64(40), int64(3), 0.25, int64(0)}}
	seedMcpBackendG := mintGW(seedMcpBackendDB, nil, nil)
	seedMcpBackendG.sessionDB = usageOutageDB{scriptDB: seedMcpBackendDB, stage: "models-query"}
	seedMcpBackendW := seedMcpBackendUsage(t, seedMcpBackendG, "from=2026-01-01T00:00:00Z&to=2026-01-02T00:00:00Z")
	seedMcpBackendHTTPError(t, seedMcpBackendW, http.StatusServiceUnavailable, "usage_unavailable", "temporarily unavailable")
	require.Len(t, seedMcpBackendDB.usageArgs, 5, "totals are already read, but no partial report should escape")
	require.Equal(t, []any{seedMcpBackendOrg, "parent"}, seedMcpBackendDB.usageArgs[:2])
	require.NotContains(t, seedMcpBackendW.Body.String(), `"requests"`)
	require.NotContains(t, seedMcpBackendW.Body.String(), "test database outage")
}

func seedMcpBackendUsageBadGroup(t *testing.T, _ string) {
	t.Helper()
	seedMcpBackendDB := &scriptDB{}
	seedMcpBackendW := seedMcpBackendUsage(t, mintGW(seedMcpBackendDB, nil, nil), "group_by=label:bad%25group")
	seedMcpBackendHTTPError(t, seedMcpBackendW, http.StatusBadRequest, "invalid_request", "group_by label key is not valid")
	require.Empty(t, seedMcpBackendDB.usageArgs)
}
