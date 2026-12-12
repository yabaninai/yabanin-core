package mcp

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
)

func TestSpendReportDaysBoundary(t *testing.T) {
	cases := []struct {
		name  string
		value any
		omit  bool
		want  string
	}{
		{"default", nil, true, "7"}, {"one", float64(1), false, "1"},
		{"maximum", float64(366), false, "366"}, {"too large", float64(400), false, ""},
		{"overflow", math.Exp2(64), false, ""}, {"fraction", 366.5, false, ""},
		{"string", "400", false, ""}, {"null", nil, false, ""},
		{"zero", float64(0), false, ""}, {"negative", float64(-1), false, ""},
		{"nan", math.NaN(), false, ""}, {"infinity", math.Inf(1), false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls, days := 0, ""
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				days = r.URL.Query().Get("days")
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()
			args := map[string]any{"org_id": "org-test"}
			if !tc.omit {
				args["days"] = tc.value
			}
			result, err := handleSpendReport(NewGatewayClient("", srv.URL, "", "test"))(context.Background(), mcp.CallToolRequest{
				Params: mcp.CallToolParams{Arguments: args},
			})
			if err != nil || result == nil {
				t.Fatalf("tool result: %v, %v", result, err)
			}
			assertSpendReportRecipient(t, result.IsError, calls, days, tc.want)
		})
	}
}

func assertSpendReportRecipient(t *testing.T, isError bool, calls int, days, want string) {
	t.Helper()
	if want == "" {
		if !isError || calls != 0 {
			t.Errorf("invalid input: error=%v calls=%d days=%q", isError, calls, days)
		}
	} else if isError || calls != 1 || days != want {
		t.Errorf("valid input: error=%v calls=%d days=%q want=%q", isError, calls, days, want)
	}
}
