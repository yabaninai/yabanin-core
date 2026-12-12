package mcp

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestSpendReportPublishedSchema(t *testing.T) {
	response := NewMCPHandlerWithDelegation(NewGatewayClient("", "", "", ""), nil).HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	jsonResponse, ok := response.(mcp.JSONRPCResponse)
	if !ok {
		t.Fatalf("tools/list returned %T", response)
	}
	result, ok := jsonResponse.Result.(mcp.ListToolsResult)
	if !ok {
		t.Fatalf("tools/list result is %T", jsonResponse.Result)
	}
	assertSpendReportSchema(t, findSpendReportTool(t, result.Tools))
}

func findSpendReportTool(t *testing.T, tools []mcp.Tool) mcp.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name != "tr_spend_report" {
			continue
		}
		return tool
	}
	t.Fatal("tr_spend_report missing from published tools/list")
	return mcp.Tool{}
}

func assertSpendReportSchema(t *testing.T, tool mcp.Tool) {
	t.Helper()
	days, ok := tool.InputSchema.Properties["days"].(map[string]any)
	if !ok {
		t.Fatalf("days schema is %T", tool.InputSchema.Properties["days"])
	}
	if tool.InputSchema.Type != "object" || days["type"] != "integer" || days["minimum"] != 1 || days["maximum"] != 366 || days["default"] != 7 {
		t.Fatalf("unexpected published spend-report schema: %#v", tool.InputSchema)
	}
	if len(tool.InputSchema.Required) != 1 || tool.InputSchema.Required[0] != "org_id" {
		t.Fatalf("unexpected required arguments: %#v", tool.InputSchema.Required)
	}
}

type spendReportCase struct {
	name      string
	arguments string
	wantDays  string
	wantError bool
}

func TestSpendReportDaysJSONArguments(t *testing.T) {
	cases := []spendReportCase{
		{name: "omitted defaults", arguments: `{"org_id":"org-test"}`, wantDays: "7"},
		{name: "minimum", arguments: `{"org_id":"org-test","days":1}`, wantDays: "1"},
		{name: "maximum", arguments: `{"org_id":"org-test","days":366}`, wantDays: "366"},
		{name: "one above maximum", arguments: `{"org_id":"org-test","days":367}`, wantError: true},
		{name: "zero", arguments: `{"org_id":"org-test","days":0}`, wantError: true},
		{name: "fractional", arguments: `{"org_id":"org-test","days":1.5}`, wantError: true},
		{name: "string", arguments: `{"org_id":"org-test","days":"7"}`, wantError: true},
		{name: "null", arguments: `{"org_id":"org-test","days":null}`, wantError: true},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertSpendReportJSONCase(t, index+1, tc)
		})
	}
}

func assertSpendReportJSONCase(t *testing.T, requestID int, tc spendReportCase) {
	t.Helper()
	calls, receivedDays := 0, ""
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		receivedDays = r.URL.Query().Get("days")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer upstream.Close()

	mcpServer := NewMCPHandlerWithDelegation(NewGatewayClient("", upstream.URL, "", ""), nil)
	request := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"tr_spend_report","arguments":%s}}`, requestID, tc.arguments)
	response := mcpServer.HandleMessage(t.Context(), []byte(request))
	jsonResponse, ok := response.(mcp.JSONRPCResponse)
	if !ok {
		t.Fatalf("tools/call returned %T", response)
	}
	result, ok := jsonResponse.Result.(*mcp.CallToolResult)
	if !ok {
		t.Fatalf("tools/call result is %T", jsonResponse.Result)
	}
	if tc.wantError {
		if !result.IsError || calls != 0 {
			t.Errorf("invalid days: error=%v calls=%d", result.IsError, calls)
		}
		return
	}
	if result.IsError || calls != 1 || receivedDays != tc.wantDays {
		t.Errorf("valid days: error=%v calls=%d received=%q want=%q", result.IsError, calls, receivedDays, tc.wantDays)
	}
}
