package delegation

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBridgeExecutor_TruncatedSummary(t *testing.T) {
	root := t.TempDir()
	bridgeURL := startFailureBridge(t, root, "truncate-summary")
	b := NewBridgeExecutor("codex", bridgeURL)
	out, err := b.Run(t.Context(), Request{Task: "truncate-summary", Mode: ModeImplement, Workspace: root})
	assertBridgeSummary(t, out, err, strings.Repeat("a", 3999)+"\uFFFD")
}

func TestBridgeExecutor_UnguardedReplyMembers(t *testing.T) {
	for _, tc := range []struct{ name, reply, want string }{
		{"legacy-summary-case", `{"status":"ok","Summary":"done"}`, "done"},
		{"duplicate-summary", `{"status":"ok","summary":"first","summary":"last"}`, "last"},
		{"nested-guards", `{"status":"ok","summary":"done","extra":{"wrote":null,"wrote":"unknown","Write_State":null}}`, "done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer server.Close()
			b := NewBridgeExecutor("codex", server.URL)
			out, err := b.Run(t.Context(), Request{Task: "summarize", Mode: ModeAnalyze})
			assertBridgeSummary(t, out, err, tc.want)
		})
	}
}

func assertBridgeSummary(t *testing.T, out Result, err error, want string) {
	t.Helper()
	if err != nil || out.Status != "ok" {
		t.Fatalf("expected a successful bridge result, got status %q (%v)", out.Status, err)
	}
	if out.Summary != want {
		t.Fatalf("summary mismatch: got %d bytes, want %d bytes", len(out.Summary), len(want))
	}
}

func TestBridgeExecutor_ImplementFailoverRequiresNotStarted(t *testing.T) {
	for _, tc := range []struct{ name, wantErr, reply string }{
		{"nonzero", "provider_not_authorized", ""},
		{"lost-response", "bridge_unavailable", ""},
		{"unreadable-response", "invalid JSON", `{"status":"error","write_state":"not_started","wrote":"not a boolean"}`},
		{"oversized-response", "bridge response exceeds body limit", `{"status":"error","write_state":"not_started"}` + strings.Repeat(" ", 1<<20) + "trailing garbage"},
		{"duplicate-status", "invalid JSON", `{"status":"ok","status":"error","write_state":"not_started"}`},
		{"duplicate-wrote", "invalid JSON", `{"status":"error","write_state":"not_started","wrote":true,"wrote":false}`},
		{"escaped-duplicate-wrote", "invalid JSON", `{"status":"error","write_state":"not_started","wrote":true,"\u0077rote":false}`},
		{"duplicate-write-state", "invalid JSON", `{"status":"error","write_state":"unknown","write_state":"not_started"}`},
		{"duplicate-changed-files", "invalid JSON", `{"status":"error","write_state":"not_started","changed_files":["written-before-failure"],"changed_files":[]}`},
		{"case-variant-status", "invalid JSON", `{"Status":"error","write_state":"not_started"}`},
		{"case-variant-write-state", "invalid JSON", `{"status":"error","Write_State":"not_started"}`},
		{"case-variant-wrote", "invalid JSON", `{"status":"error","write_state":"not_started","WROTE":true,"wrote":false}`},
		{"case-variant-changed-files", "invalid JSON", `{"status":"error","write_state":"not_started","Changed_Files":["written-before-failure"]}`},
		{"null-status", "invalid JSON", `{"status":null,"write_state":"not_started"}`},
		{"null-wrote", "invalid JSON", `{"status":"error","write_state":"not_started","wrote":null}`},
		{"null-write-state", "invalid JSON", `{"status":"error","write_state":null}`},
		{"null-changed-files", "invalid JSON", `{"status":"error","write_state":"not_started","changed_files":null}`},
		{"null-changed-file", "invalid JSON", `{"status":"error","write_state":"not_started","changed_files":[null]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bridgeURL := startFailureBridge(t, root, tc.name)
			primaryURL := bridgeURL
			if tc.name != "nonzero" {
				primaryURL = interruptBridgeReply(t, bridgeURL, tc.reply)
			}
			out, err := delegateImplement(t, root, primaryURL, bridgeURL)
			assertWorkspaceFile(t, root, "written-before-failure", "first executor wrote\n")
			if calls, readErr := os.ReadFile(filepath.Join(root, "fallback-ran")); !os.IsNotExist(readErr) {
				t.Fatalf("expected zero fallback calls, got %q (read error: %v)", calls, readErr)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || out.Executor != "codex" {
				t.Fatalf("expected first executor's %q error, got %+v (%v)", tc.wantErr, out, err)
			}
		})
	}
}

func TestBridgeExecutor_PreLaunchFailureAllowsImplementFailover(t *testing.T) {
	root := t.TempDir()
	bridgeURL := startFailureBridge(t, root, "spawn-error")
	out, err := delegateImplement(t, root, bridgeURL, bridgeURL)
	if err != nil || out.Status != "ok" || out.SelectReason != "failover:cursor" {
		t.Fatalf("expected successful failover, got %+v (%v)", out, err)
	}
	if _, err := os.Stat(filepath.Join(root, "written-before-failure")); !os.IsNotExist(err) {
		t.Fatalf("primary must not have written, stat error: %v", err)
	}
	assertWorkspaceFile(t, root, "fallback-ran", "call\n")
	assertWorkspaceFile(t, root, "fallback-wrote", "second executor wrote\n")
}

func delegateImplement(t *testing.T, root, primaryURL, fallbackURL string) (Result, error) {
	t.Helper()
	o := NewOrchestrator(root, NewBridgeExecutor("codex", primaryURL), NewBridgeExecutor("cursor", fallbackURL))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return o.Delegate(ctx, Request{Task: "write", Mode: ModeImplement, Provider: ProviderAuto})
}

func assertWorkspaceFile(t *testing.T, root, path, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, path))
	if err != nil || string(got) != want {
		t.Fatalf("%s = %q (%v), want %q", path, got, err, want)
	}
}

func interruptBridgeReply(t *testing.T, bridgeURL, reply string) string {
	t.Helper()
	target, err := url.Parse(bridgeURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		if resp.Request.URL.Path != "/v1/delegate" {
			return nil
		}
		if reply == "" {
			return errors.New("drop completed delegate response")
		}
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(strings.NewReader(reply))
		resp.ContentLength = int64(len(reply))
		resp.Header.Del("Content-Length")
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	return server.URL
}
