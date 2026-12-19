package delegation

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBridgeExecutor_LoopbackOnly(t *testing.T) {
	b := NewBridgeExecutor("codex", "https://evil.example")
	if b.Available(context.Background()) {
		t.Fatal("non-loopback must be unavailable")
	}
	_, err := b.Run(context.Background(), Request{Task: "x", Mode: ModeAnalyze})
	if err == nil {
		t.Fatal("expected loopback error")
	}
}

func TestBridgeExecutor_FakeSidecar(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path != "/v1/delegate" {
			http.NotFound(w, r)
			return
		}
		var in map[string]any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Errorf("decode: %v", err)
		}
		if in["provider"] != "codex" || in["task"] == "" {
			t.Errorf("bad payload %+v", in)
		}
		_ = json.NewEncoder(w).Encode(Result{Status: "ok", Executor: "codex", Summary: "done", ChangedFiles: []string{"a.go"}})
	}))
	defer srv.Close()

	b := NewBridgeExecutor("codex", srv.URL)
	if !b.Available(context.Background()) {
		t.Fatal("expected available")
	}
	out, err := b.Run(context.Background(), Request{Task: "add tests", Mode: ModeImplement, Workspace: "/tmp/ws"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != "ok" || out.Executor != "codex" || len(out.ChangedFiles) != 1 {
		t.Fatalf("got %+v", out)
	}
}

func TestBridgeExecutor_OverflowAfterWriteStopsImplementFailover(t *testing.T) {
	root := newBridgeWorkspace(t)
	url := startFailureBridge(t, root.Name(), "overflow")
	o := NewOrchestrator(root.Name(), NewBridgeExecutor("codex", url), NewBridgeExecutor("cursor", url))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := o.Delegate(ctx, Request{Task: "overflow", Mode: ModeImplement, Provider: ProviderAuto})
	assertWorkspaceFile(t, root, "written-before-overflow", "first executor wrote\n")
	if _, statErr := root.Stat("fallback-ran"); !os.IsNotExist(statErr) {
		t.Fatalf("expected no fallback write, stat error: %v", statErr)
	}
	if err == nil || err.Error() != "executor_error" {
		t.Fatalf("expected a sanitized overflow error, got %v", err)
	}
	assertOverflowResult(t, out)
}

func assertOverflowResult(t *testing.T, out Result) {
	t.Helper()
	body, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "child-output-canary") {
		t.Fatal("public error response leaked child output")
	}
	var public map[string]any
	if err := json.Unmarshal(body, &public); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"status": "error", "executor": "codex", "summary": "", "changed_files": nil,
		"error": "executor_error", "select_reason": "auto:codex", "write_state": "unknown",
		"truncation":         map[string]any{"stdout_bytes": float64(1048577), "stderr_bytes": float64(1048578)},
		"termination_reason": "output_limit", "termination_signal": "SIGKILL",
	}
	if !reflect.DeepEqual(public, want) {
		t.Fatalf("public overflow response = %s, want %+v", body, want)
	}
}

func newBridgeWorkspace(t *testing.T) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	return root
}

func startFailureBridge(t *testing.T, root, scenario string) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is needed to run the subscription bridge")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	bridge := exec.CommandContext(ctx, node, "--experimental-strip-types", "testdata/failure-bridge.mjs", root, scenario) // #nosec G204 -- Node runs a checked-in fixture with a test-owned directory and scenario.
	bridge.Env = []string{}
	bridge.Stderr = os.Stderr
	stdout, err := bridge.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := bridge.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = bridge.Wait()
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read subscription bridge address: %v", err)
	}
	return strings.TrimSpace(line)
}

// The bridge never follows redirects — a 3xx from the sidecar must
// fail the request with zero payloads delivered to the destination, whether
// the Location points at another loopback port or somewhere external. The
// capture server records every hit; only the redirecting source may see
// traffic (exactly one request). Fully local: no external network.
func TestTP19_BridgeRefusesRedirects(t *testing.T) {
	var destHits int32
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&destHits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer dest.Close()

	for _, code := range []int{
		http.StatusMovedPermanently,  // 301
		http.StatusFound,             // 302
		http.StatusTemporaryRedirect, // 307 (replays the POST body)
		http.StatusPermanentRedirect, // 308 (replays the POST body)
	} {
		for name, location := range map[string]string{
			"other-loopback": dest.URL + "/catch",
			"external-look":  "http://external.invalid/catch",
		} {
			t.Run(fmt.Sprintf("%d_%s", code, name), func(t *testing.T) {
				var sourceHits int32
				src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					atomic.AddInt32(&sourceHits, 1)
					http.Redirect(w, r, location, code)
				}))
				defer src.Close()

				b := NewBridgeExecutor("codex", src.URL)
				out, err := b.Run(context.Background(), Request{Task: "secret-task", Mode: ModeAnalyze, Workspace: "/tmp/ws"})
				if err == nil || !strings.Contains(err.Error(), "refused") {
					t.Fatalf("redirect must be refused explicitly, got err=%v out=%+v", err, out)
				}
				if out.Status != "error" {
					t.Fatalf("redirected run must be an error result: %+v", out)
				}
				if got := atomic.LoadInt32(&sourceHits); got != 1 {
					t.Fatalf("source must see exactly one request, got %d", got)
				}
				if got := atomic.LoadInt32(&destHits); got != 0 {
					t.Fatalf("destination must receive zero payloads, got %d hits", got)
				}
				if b.Available(context.Background()) {
					t.Fatal("a redirecting healthz must not count as available")
				}
			})
		}
	}
	if got := atomic.LoadInt32(&destHits); got != 0 {
		t.Fatalf("capture server must stay untouched across all cases, got %d hits", got)
	}
}
