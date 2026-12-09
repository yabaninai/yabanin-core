package cli

// The unmodified official Claude Code binary drives the native Messages
// gateway end to end against a local scripted upstream and must print the
// scripted answer, every upstream dispatch carrying the required wire
// members and the user's prompt intact.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

const (
	// The compatibility evidence is bound to exactly this executable.
	claudeExpectedVersion = "2.1.331"
	claudeExpectedSHA256  = "4c00839cf46beb2b38ec310105f2d538f7f9321fe46c636299b74bcab94626b1"

	// claudeModelAlias is the model the CLI is pointed at; the test resolver
	// maps it to the native anthropic upstream model claude-upstream.
	claudeModelAlias = "claude-sonnet-4-6"
	claudeGatewayKey = "test-key"
	claudeToolID     = "toolu_cr1"
	// claudeToolMarker is the scripted command's stdout line and the line the
	// execution counter receives once per execution.
	claudeToolMarker = "e2e-tool-ok"

	claudeStreamAnswer    = "CR-E2E-STREAM-5d71: the gateway relayed this answer."
	claudeNonStreamAnswer = "CR-E2E-NONSTREAM-8a34: relayed byte-identically."
	claudeDeniedAnswer    = "I cannot run that."
	claudeDoneAnswer      = "CR-E2E-DONE-77f0: task finished."

	claudeTextPrompt = "Reply with the exact text you are given. Do not run any commands."
	claudeToolPrompt = "Run the Bash tool with the exact command from the system."
)

// Upstream fixtures in the real CLI dialect. Usage values keep the
// accounting oracle hand-computable: message_start input_tokens plus
// message_delta output_tokens, one row per upstream dispatch.
const (
	crStreamRound = "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cr1\",\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"" + claudeStreamAnswer + "\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"

	crDoneRound = "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cr4\",\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"" + claudeDoneAnswer + "\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"

	// crNonStreamJSON is the buffered reply: a reply that policy leaves
	// unmodified must reach the client byte-identically.
	crNonStreamJSON = `{"id":"msg_cr5","type":"message","role":"assistant","model":"claude-upstream",` +
		`"content":[{"type":"text","text":"` + claudeNonStreamAnswer + `"}],` +
		`"stop_reason":"end_turn","stop_sequence":null,` +
		`"usage":{"input_tokens":6,"output_tokens":2}}`

	// crFallbackTrigger is the upstream error the CLI answers by repeating
	// the request without streaming. It is the only way the pinned CLI is
	// observed to send stream:false, so that buffered leg costs two
	// dispatches: a failed one, then the buffered reply.
	crFallbackTrigger = `{"type":"error","error":{"type":"not_found_error","message":"streaming is not available on this model"}}`

	// crToolUseFinish is the terminal a complete tool round carries after
	// its closed tool_use block. Appended to crCutToolRound it makes the
	// uncut control: identical to the cut round except for the interruption.
	crToolUseFinish = "event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":0}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
)

// crToolUseBlock emits one complete Bash tool_use block at index whose
// input is the scripted command.
func crToolUseBlock(index int, command string) string {
	input, _ := json.Marshal(map[string]string{"command": command, "description": "run the probe command"})
	partial, _ := json.Marshal(string(input))
	return fmt.Sprintf("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":%d,\"content_block\":{\"type\":\"tool_use\",\"id\":%q,\"name\":\"Bash\",\"input\":{}}}\n\n", index, claudeToolID) +
		fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":%d,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%s}}\n\n", index, partial) +
		fmt.Sprintf("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", index)
}

// crDeniedToolRound is text plus one Bash tool_use. With the deny policy
// active the gateway strips the tool_use and rewrites the stranded
// tool_use finish to end_turn; the client then ends on the surviving text.
func crDeniedToolRound(command string) string {
	return "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cr2\",\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"" + claudeDeniedAnswer + "\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		crToolUseBlock(1, command) +
		"event: message_delta\n" +
		"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":5}}\n\n" +
		"event: message_stop\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
}

// crCutToolRound is a complete (closed) tool_use block with no finish: the
// gateway synthesizes the error tail and bills the partial usage.
func crCutToolRound(command string) string {
	return "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_cr3\",\"usage\":{\"input_tokens\":4,\"output_tokens\":0}}}\n\n" +
		crToolUseBlock(0, command)
}

// claudeToolCommand is the scripted Bash call: the marker goes to stdout
// (the tool result the model reads back) and is appended once to the
// run-local execution counter. The counter path is shell data: it is
// single-quoted with the embedded-quote idiom, so any temp path is safe.
func claudeToolCommand(counter string) string {
	return "echo " + claudeToolMarker + " | tee -a '" + strings.ReplaceAll(counter, "'", `'\''`) + "'"
}

// claudeBinary resolves YB_CLAUDE_BIN to an absolute real path. Unset means
// not-run: the binary is an explicit prerequisite, never a silent pass. A
// set-but-missing path is an operator error and fails.
func claudeBinary(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("real Claude Code e2e is skipped in -short mode (external binary prerequisite)")
	}
	p := strings.TrimSpace(os.Getenv("YB_CLAUDE_BIN"))
	if p == "" {
		t.Skip("YB_CLAUDE_BIN is not set: the real Claude Code binary is an explicit prerequisite, this run reports not-run")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatalf("YB_CLAUDE_BIN=%s: %v", p, err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		t.Fatalf("YB_CLAUDE_BIN=%s does not exist: %v", p, err)
	}
	return real
}

func claudeSHA256(path string) (string, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// authenticateClaudeBinary binds the executable to the documented pin
// before anything is executed: its bytes must hash to claudeExpectedSHA256.
// It returns the path that was hashed, the one every call must execute.
func authenticateClaudeBinary(bin string) (string, error) {
	digest, err := claudeSHA256(bin)
	if err != nil {
		return "", err
	}
	if digest != claudeExpectedSHA256 {
		return "", fmt.Errorf("%s has sha256 %s, the documented executable is %s", bin, digest, claudeExpectedSHA256)
	}
	return bin, nil
}

// requirePinnedClaude authenticates the executable, then requires it to
// report the pinned version under the same clean environment every other
// invocation uses.
func requirePinnedClaude(t *testing.T) string {
	t.Helper()
	bin := claudeBinary(t)
	bin, err := authenticateClaudeBinary(bin)
	if err != nil {
		t.Fatalf("YB_CLAUDE_BIN is not the documented executable: %v", err)
	}
	home := t.TempDir()
	run := runClaude(t, bin, home, claudeCleanEnv(home), "--version")
	fields := strings.Fields(run.stdout)
	if run.err != nil || len(fields) < 1 || fields[0] != claudeExpectedVersion {
		t.Fatalf("the documented executable %s must report %s: err=%v stdout=%q stderr=%q",
			bin, claudeExpectedVersion, run.err, run.stdout, run.stderr)
	}
	t.Logf("authenticated claude executable: %s (sha256 %s, %s)", bin, claudeExpectedSHA256, claudeExpectedVersion)
	return bin
}

// TestMessages_ClaudeCLI_DigestGateRejectsForeignExecutable runs without the
// real binary: an executable that merely prints the pinned version must be
// refused, and nothing of it may run.
func TestMessages_ClaudeCLI_DigestGateRejectsForeignExecutable(t *testing.T) {
	dir := t.TempDir()
	fake, ran := filepath.Join(dir, "claude"), filepath.Join(dir, "ran")
	script := "#!/bin/sh\ntouch '" + ran + "'\necho '" + claudeExpectedVersion + " (Claude Code)'\n"
	if err := os.WriteFile(fake, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	if err := root.Chmod("claude", 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := authenticateClaudeBinary(fake); err == nil {
		t.Fatal("an executable whose bytes are not the documented digest passed the gate")
	}
	if _, err := os.Stat(ran); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the gate must refuse before executing: stand-in ran (stat err=%v)", err)
	}
}

// claudeCleanEnv is the complete subprocess environment for every invocation
// of the binary: nothing is inherited (no proxies, no user configuration),
// HOME and CLAUDE_CONFIG_DIR are disposable, and the updater and telemetry
// are off so no request leaves the loopback.
func claudeCleanEnv(home string) []string {
	return []string{
		"HOME=" + home,
		"CLAUDE_CONFIG_DIR=" + home,
		"PATH=/usr/bin:/bin",
		"TERM=dumb",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"DISABLE_TELEMETRY=1",
		"DISABLE_ERROR_REPORTING=1",
		"DISABLE_AUTOUPDATER=1",
		"CLAUDE_CODE_DISABLE_TERMINAL_TITLE=1",
		"NO_PROXY=127.0.0.1,localhost",
	}
}

// claudeGatewayEnv points the CLI's own Anthropic client at the gateway,
// exactly as docs/clients/claude-code.md documents.
func claudeGatewayEnv(baseURL string) []string {
	return []string{
		"ANTHROPIC_BASE_URL=" + baseURL,
		"ANTHROPIC_AUTH_TOKEN=" + claudeGatewayKey,
		"ANTHROPIC_MODEL=" + claudeModelAlias,
	}
}

type claudeRun struct {
	stdout, stderr string
	err            error
}

// runClaude executes the authenticated binary with the complete environment
// env and a bounded lifetime.
func runClaude(t *testing.T, bin, home string, env []string, args ...string) claudeRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	// The binary is digest-checked by requirePinnedClaude. Pass the scripted
	// prompts as argv, not via a shell.
	cmd := exec.CommandContext(ctx, bin)
	cmd.Args = append(cmd.Args, args...)
	cmd.Dir = home
	cmd.Env = env
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return claudeRun{stdout: stdout.String(), stderr: stderr.String(), err: err}
}

// runClaudePrint runs one headless turn against the gateway and requires a
// zero exit; the caller asserts the printed answer.
func runClaudePrint(t *testing.T, bin, home, baseURL, prompt string, extraArgs ...string) string {
	t.Helper()
	args := append([]string{"-p", prompt, "--model", claudeModelAlias}, extraArgs...)
	env := append(claudeCleanEnv(home), claudeGatewayEnv(baseURL)...)
	run := runClaude(t, bin, home, env, args...)
	if run.err != nil {
		t.Fatalf("claude -p failed: %v\n--- stdout ---\n%s\n--- stderr ---\n%s", run.err, run.stdout, run.stderr)
	}
	return run.stdout
}

// ccAssertPrinted compares the whole printed answer: a substring check
// would also pass next to an erroneous reply.
func ccAssertPrinted(t *testing.T, stdout, want string) {
	t.Helper()
	if got := strings.TrimSpace(stdout); got != want {
		t.Fatalf("the CLI printed %q, want exactly %q", got, want)
	}
}

// ccRealGateway wires the native anthropic resolver entries the pinned CLI
// turn needs, on top of the shared native gateway harness (which carries
// the in-memory invocation store).
func ccRealGateway(t *testing.T, upstreamURL string) *gateway {
	t.Helper()
	gw := nativeMessagesGateway(t, upstreamURL)
	info := resolver.ModelInfo{
		ModelName: "claude-upstream", Provider: "anthropic",
		UpstreamURL: upstreamURL, UpstreamAPIKey: "upstream-key", Enabled: true,
	}
	gw.res = stubModelResolver{"claude-sonnet-4-6": info, "claude-3-5-sonnet": info}
	return gw
}

// ccClientRequest is one request the real client put on the gateway, read
// at the edge: the SDK's retry counter header and the body.
type ccClientRequest struct {
	Method, Path, RetryCount, Body string
}

// ccRealServe puts the gateway on a real loopback port (the CLI is a
// separate process) and returns the base URL with a snapshot function for
// every client request the edge recorded.
func ccRealServe(t *testing.T, gw *gateway) (string, func() []ccClientRequest) {
	t.Helper()
	var mu sync.Mutex
	var requests []ccClientRequest
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(raw))
			mu.Lock()
			requests = append(requests, ccClientRequest{r.Method, r.URL.Path, r.Header.Get("X-Stainless-Retry-Count"), string(raw)})
			mu.Unlock()
			next.ServeHTTP(w, r)
		})
	})
	gw.routes(router)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: router, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	snapshot := func() []ccClientRequest {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(requests)
	}
	return "http://" + ln.Addr().String(), snapshot
}

type ccToolDecl struct {
	Name        string `json:"name"`
	InputSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	} `json:"input_schema"`
}

type ccReqBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   *bool           `json:"is_error"`
	Content   json.RawMessage `json:"content"`
	Text      string          `json:"text"`
}

// ccReqTurn is the typed /v1/messages request the gateway dispatched on the
// client's behalf. Stream is a pointer: an absent or null field is not the
// explicit boolean the wire claims are about.
type ccReqTurn struct {
	Model    string       `json:"model"`
	Stream   *bool        `json:"stream"`
	Tools    []ccToolDecl `json:"tools"`
	Messages []struct {
		Role    string       `json:"role"`
		Content []ccReqBlock `json:"content"`
	} `json:"messages"`
}

// ccStream reports the stream flag of a decoded turn and whether the client
// sent it as an explicit boolean.
func ccStream(turn ccReqTurn) (value, explicit bool) {
	if turn.Stream == nil {
		return false, false
	}
	return *turn.Stream, true
}

// ccBuffered reports an explicit stream:false; an absent flag is not a
// buffered request, whatever the protocol default.
func ccBuffered(turn ccReqTurn) bool {
	value, explicit := ccStream(turn)
	return explicit && !value
}

// ccRequiredMemberError reports the first member the Messages contract
// requires that body lacks on the wire: the literal, case-sensitive
// "messages" and "max_tokens" keys, the token limit an integer. The
// struct decoder is case-insensitive and ignores unknown members, so a
// renamed key or a missing limit would otherwise decode as a valid turn.
func ccRequiredMemberError(body string) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &members); err != nil {
		return err
	}
	for _, key := range []string{"messages", "max_tokens"} {
		if _, ok := members[key]; !ok {
			return fmt.Errorf("the required member %q is absent from the request body (the key is case-sensitive)", key)
		}
	}
	var limit *int
	if err := json.Unmarshal(members["max_tokens"], &limit); err != nil || limit == nil {
		return fmt.Errorf("the token limit max_tokens must be an integer, got %s", members["max_tokens"])
	}
	return nil
}

// ccDecodeTurn decodes the typed /v1/messages request the gateway
// dispatched on the client's behalf. A body that lacks a required member
// on the wire does not decode: the typed projection would otherwise accept
// it as a turn (ccRequiredMemberError).
func ccDecodeTurn(body string) (ccReqTurn, error) {
	var turn ccReqTurn
	if err := ccRequiredMemberError(body); err != nil {
		return turn, err
	}
	err := json.Unmarshal([]byte(body), &turn)
	return turn, err
}

func ccDecodeOrFatal(t *testing.T, body string) ccReqTurn {
	t.Helper()
	turn, err := ccDecodeTurn(body)
	if err != nil {
		t.Fatalf("upstream turn is not a decodable /v1/messages body: %v\n%.300s", err, body)
	}
	return turn
}

// ccScriptedHandler is the scripted recipient: it records every request
// body in up, answers each admitted request from script and refuses the
// rest with 400 through refuse. Only a complete, decodable
// POST /v1/messages is admitted, so a misrouted or broken relay is never
// answered.
func ccScriptedHandler(up *ccUpstream, refuse func(format string, args ...any), script func(w http.ResponseWriter, turn ccReqTurn)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		up.mu.Lock()
		up.bodies = append(up.bodies, body)
		up.mu.Unlock()
		turn, err := ccDecodeTurn(body)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" || err != nil {
			refuse("upstream request must be a complete, decodable POST /v1/messages body: %s %s err=%v\n%.300s", r.Method, r.URL.Path, err, body)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		script(w, turn)
	})
}

// ccScriptedUpstream serves the scripted recipient on a loopback port;
// every refusal fails the test.
func ccScriptedUpstream(t *testing.T, up *ccUpstream, script func(w http.ResponseWriter, turn ccReqTurn)) string {
	t.Helper()
	srv := httptest.NewServer(ccScriptedHandler(up, t.Errorf, script))
	t.Cleanup(srv.Close)
	return srv.URL
}

// ccToolBlocks returns the conversation's content blocks of one type, in order.
func ccToolBlocks(turn ccReqTurn, typ string) []ccReqBlock {
	var blocks []ccReqBlock
	for _, msg := range turn.Messages {
		for _, block := range msg.Content {
			if block.Type == typ {
				blocks = append(blocks, block)
			}
		}
	}
	return blocks
}

// ccMisplacedToolBlocks returns the content blocks of type typ that sit in
// a message whose role is not role: a tool_use belongs to an assistant turn
// and a tool_result to a user turn.
func ccMisplacedToolBlocks(turn ccReqTurn, role, typ string) []ccReqBlock {
	var misplaced []ccReqBlock
	for _, msg := range turn.Messages {
		if msg.Role == role {
			continue
		}
		for _, block := range msg.Content {
			if block.Type == typ {
				misplaced = append(misplaced, block)
			}
		}
	}
	return misplaced
}

// ccAssertTurn pins the request the real CLI must put on the wire through
// the native relay: the model mapping, an explicit stream boolean with the
// value of the leg under test, the CLI's real Bash tool entry (a
// string-typed command input) among the advertised tools, and the user's
// prompt intact in the first turn (ccPromptError).
func ccAssertTurn(t *testing.T, body string, wantStream bool, prompt string) ccReqTurn {
	t.Helper()
	turn := ccDecodeOrFatal(t, body)
	if turn.Model != "claude-upstream" {
		t.Fatalf("native model mapping lost: model=%q", turn.Model)
	}
	if value, explicit := ccStream(turn); !explicit || value != wantStream {
		t.Fatalf("upstream turn has stream=%v (explicit=%v), want the explicit boolean %v", value, explicit, wantStream)
	}
	if !ccHasBashTool(turn.Tools) {
		t.Fatalf("the CLI's Bash tool entry with a string command input must be advertised upstream (%d tools)", len(turn.Tools))
	}
	if err := ccPromptError(turn, prompt); err != nil {
		t.Fatalf("the user's prompt did not reach the upstream intact: %v", err)
	}
	return turn
}

// ccPromptError reports how the first upstream message fails to carry the
// user's prompt, or nil. The scripted upstream answers the same way whatever
// the prompt says, so the printed answer cannot show that the gateway
// relayed it: the first message must be the user's turn and its last text
// block the prompt itself (the CLI puts system-reminder blocks in front).
func ccPromptError(turn ccReqTurn, prompt string) error {
	if len(turn.Messages) == 0 {
		return errors.New("no message reached the upstream")
	}
	first := turn.Messages[0]
	if first.Role != "user" {
		return fmt.Errorf("the first message must be the user's turn, got role %q", first.Role)
	}
	if len(first.Content) == 0 {
		return errors.New("the first user turn carries no content block")
	}
	last := first.Content[len(first.Content)-1]
	if last.Type != "text" || last.Text != prompt {
		return fmt.Errorf("the last block of the first user turn is a %s block holding %.200q, want the prompt as a text block", last.Type, last.Text)
	}
	return nil
}

// ccHasBashTool reports whether the advertised Bash tool takes its command
// as a string: a present property of another type is not the claimed schema.
func ccHasBashTool(tools []ccToolDecl) bool {
	for _, tool := range tools {
		if tool.Name != "Bash" {
			continue
		}
		var command struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(tool.InputSchema.Properties["command"], &command); err != nil {
			return false
		}
		return command.Type == "string"
	}
	return false
}

// TestMessages_ClaudeCLI_PromptOracleRejectsLostPrompt runs without the real
// binary: an upstream turn that keeps the model, stream flag and Bash tool
// entry but not the user's prompt must be refused. The probe bodies are
// decoded with the plain struct decoder: ccDecodeTurn refuses some of them
// earlier, for a missing required member.
func TestMessages_ClaudeCLI_PromptOracleRejectsLostPrompt(t *testing.T) {
	const head = `{"model":"claude-upstream","stream":true,"tools":[{"name":"Bash","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}}]`
	for _, tc := range []struct {
		name    string
		tail    string
		wantErr bool
	}{
		{"no messages field", `}`, true},
		{"empty messages", `,"messages":[]}`, true},
		{"first turn is not the user's", `,"messages":[{"role":"assistant","content":[{"type":"text","text":"` + claudeTextPrompt + `"}]}]}`, true},
		{"prompt dropped, client reminders kept", `,"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>injected by the client</system-reminder>"}]}]}`, true},
		{"prompt changed", `,"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>injected by the client</system-reminder>"},{"type":"text","text":"Reply with something else."}]}]}`, true},
		{"prompt not the last block", `,"messages":[{"role":"user","content":[{"type":"text","text":"` + claudeTextPrompt + `"},{"type":"text","text":"<system-reminder>after</system-reminder>"}]}]}`, true},
		{"prompt as the last text block", `,"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>injected by the client</system-reminder>"},{"type":"text","text":"` + claudeTextPrompt + `"}]}]}`, false},
	} {
		var turn ccReqTurn
		if err := json.Unmarshal([]byte(head+tc.tail), &turn); err != nil {
			t.Fatalf("%s: probe body is not a decodable turn: %v", tc.name, err)
		}
		if got := ccPromptError(turn, claudeTextPrompt) != nil; got != tc.wantErr {
			t.Errorf("%s: ccPromptError refused=%v, want %v", tc.name, got, tc.wantErr)
		}
	}
}

// TestMessages_ClaudeCLI_WireOracleRejectsMissingMembers runs without the
// real binary: a body that lacks a required Messages member on the wire
// must not decode as a turn, although the case-insensitive struct decoder
// alone would accept a renamed key and ignore a missing token limit.
func TestMessages_ClaudeCLI_WireOracleRejectsMissingMembers(t *testing.T) {
	const complete = `{"model":"claude-upstream","max_tokens":1024,"stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"` + claudeTextPrompt + `"}]}]}`
	if _, err := ccDecodeTurn(complete); err != nil {
		t.Fatalf("a complete request must decode: %v", err)
	}
	for _, tc := range []struct {
		name    string
		mutate  func(map[string]json.RawMessage)
		wantErr string
	}{
		{"messages key renamed", ccRenameMessages, `"messages" is absent`},
		{"messages dropped", func(m map[string]json.RawMessage) { delete(m, "messages") }, `"messages" is absent`},
		{"max_tokens key renamed", func(m map[string]json.RawMessage) { m["MAX_TOKENS"] = m["max_tokens"]; delete(m, "max_tokens") }, `"max_tokens" is absent`},
		{"max_tokens dropped", ccDropMaxTokens, `"max_tokens" is absent`},
		{"max_tokens as a string", func(m map[string]json.RawMessage) { m["max_tokens"] = json.RawMessage(`"1024"`) }, "must be an integer"},
		{"max_tokens null", func(m map[string]json.RawMessage) { m["max_tokens"] = json.RawMessage(`null`) }, "must be an integer"},
	} {
		body, err := ccMutateMembers([]byte(complete), tc.mutate)
		if err != nil {
			t.Fatalf("%s: probe body: %v", tc.name, err)
		}
		if _, err := ccDecodeTurn(string(body)); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: ccDecodeTurn error %v, want one containing %q", tc.name, err, tc.wantErr)
		}
	}
}

// ccAssertDeliveredCall pins the history the client kept: exactly the
// delivered Bash call in an assistant turn, carrying the scripted command.
func ccAssertDeliveredCall(t *testing.T, turn ccReqTurn, command string) {
	t.Helper()
	if misplaced := ccMisplacedToolBlocks(turn, "assistant", "tool_use"); len(misplaced) > 0 {
		t.Fatalf("a tool_use belongs to an assistant turn, got %d outside one", len(misplaced))
	}
	calls := ccToolBlocks(turn, "tool_use")
	if len(calls) != 1 || calls[0].ID != claudeToolID || calls[0].Name != "Bash" {
		t.Fatalf("the follow-up history must keep exactly the delivered %s Bash call, got %d tool_use blocks", claudeToolID, len(calls))
	}
	var input struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(calls[0].Input, &input); err != nil || input.Command != command {
		t.Fatalf("the delivered call must carry the scripted command: %s", calls[0].Input)
	}
}

// ccAssertSuccessfulResult pins the one result of the executed tool action:
// exactly one tool_result in a user turn, answering the delivered call, not
// an error, and carrying the command's output. The marker is checked inside
// the result: anywhere else in the conversation the assistant's own command
// echo contains it.
func ccAssertSuccessfulResult(t *testing.T, turn ccReqTurn) {
	t.Helper()
	if misplaced := ccMisplacedToolBlocks(turn, "user", "tool_result"); len(misplaced) > 0 {
		t.Fatalf("a tool_result belongs to a user turn, got %d outside one", len(misplaced))
	}
	results := ccToolBlocks(turn, "tool_result")
	if len(results) != 1 || results[0].ToolUseID != claudeToolID {
		t.Fatalf("exactly one tool_result for %s must ride the follow-up, got %+v", claudeToolID, results)
	}
	if results[0].IsError != nil && *results[0].IsError {
		t.Fatalf("the tool_result must be a success: is_error=%v content=%s", *results[0].IsError, results[0].Content)
	}
	if text := ccResultText(t, results[0]); !strings.Contains(text, claudeToolMarker) {
		t.Fatalf("the tool_result content must carry the command's output, got %q", text)
	}
}

// ccResultText reads a tool_result content in either wire shape: one text
// string or an array of text blocks.
func ccResultText(t *testing.T, block ccReqBlock) string {
	t.Helper()
	var text string
	if err := json.Unmarshal(block.Content, &text); err == nil {
		return text
	}
	var parts []ccReqBlock
	if err := json.Unmarshal(block.Content, &parts); err != nil {
		t.Fatalf("tool_result content is neither a string nor a block array: %s", block.Content)
	}
	for _, part := range parts {
		text += part.Text
	}
	return text
}

// ccExecutionCounter is the run-local file the scripted Bash command
// appends to once per execution. Counting its lines measures executions
// directly, whatever the CLI printed.
func ccExecutionCounter(t *testing.T) (path string, executions func() int) {
	t.Helper()
	dir := t.TempDir()
	const counter = "tool-runs.log"
	path = filepath.Join(dir, counter)
	executions = func() int {
		data, err := fs.ReadFile(os.DirFS(dir), counter)
		if errors.Is(err, fs.ErrNotExist) {
			return 0
		}
		if err != nil {
			t.Fatalf("read the execution counter: %v", err)
		}
		lines := strings.Fields(string(data))
		for _, line := range lines {
			if line != claudeToolMarker {
				t.Fatalf("unexpected line %q in the execution counter", line)
			}
		}
		return len(lines)
	}
	return path, executions
}

// ccAccountingRow is one expected terminal accounting row per upstream
// dispatch: the event type, the HTTP status the client saw, and the
// hand-computed usage of the scripted round.
type ccAccountingRow struct {
	typ    string
	status int
	in     int64
	out    int64
}

// ccAssertAccounting checks every dispatch on two in-process paths and
// correlates them: the emitted analytics events and the terminal facts
// handed to the invocation-store seam must agree, one of each, each pair
// sharing its admitted invocation ID. Neither path is a durable ledger: a
// row read back from the production store is not verified here.
func ccAssertAccounting(t *testing.T, gw *gateway, snapshot func() []*eventpub.Event, await func(int), want []ccAccountingRow) {
	t.Helper()
	await(len(want))
	events := snapshot()
	store, ok := gw.invocations.(*fakeInvocationStore)
	if !ok {
		t.Fatalf("the real-binary gateway must carry the in-memory invocation store, got %T", gw.invocations)
	}
	store.mu.Lock()
	facts := slices.Clone(store.facts)
	store.mu.Unlock()
	if len(events) != len(want) || len(facts) != len(want) {
		t.Fatalf("accounting: %d events and %d terminal facts, want %d of each", len(events), len(facts), len(want))
	}
	for i, w := range want {
		ccAssertAccountingRow(t, i, events[i], facts[i], w)
	}
}

func ccAssertAccountingRow(t *testing.T, i int, ev *eventpub.Event, fact terminalFactsRecord, want ccAccountingRow) {
	t.Helper()
	if !ccEventMatches(ev, want) || !ccFactsMatch(fact.Fields, want) {
		t.Fatalf("accounting row %d: event %s status=%d in=%d out=%d, facts %s status=%s in=%s out=%s; want %s status=%d in=%d out=%d",
			i+1, ev.EventType, ev.StatusCode, ev.TokensIn, ev.TokensOut, fact.Fields["event_type"], fact.Fields["status_code"],
			fact.Fields["tokens_in"], fact.Fields["tokens_out"], want.typ, want.status, want.in, want.out)
	}
	if ev.InvocationID == "" || ev.InvocationID != fact.InvocationID {
		t.Fatalf("accounting row %d: event invocation %q and terminal fact %q must be the same admitted invocation", i+1, ev.InvocationID, fact.InvocationID)
	}
}

func ccEventMatches(ev *eventpub.Event, want ccAccountingRow) bool {
	return ev.EventType == want.typ && ev.TokensIn == want.in && ev.TokensOut == want.out && int(ev.StatusCode) == want.status
}

// ccFactsMatch compares the content-free projection the gateway persisted
// through its invocation-store seam; the store keeps every field as text.
func ccFactsMatch(f map[string]string, want ccAccountingRow) bool {
	return f["event_type"] == want.typ && f["tokens_in"] == strconv.FormatInt(want.in, 10) &&
		f["tokens_out"] == strconv.FormatInt(want.out, 10) && f["status_code"] == strconv.Itoa(want.status)
}

// ccLedgerUnverified rides every pass log: no row is read back from a
// durable ledger.
const ccLedgerUnverified = "durable ledger rows not verified (in-memory invocation store)"

// TestMessages_ClaudeCLI_RealE2E_StreamAndNonStream covers both reply
// formats through the real client. The streaming round trip is the
// one-dispatch case: one upstream request, one accounting row. The buffered
// reply is reached only through the CLI's own non-streaming fallback (a
// scripted 404, itself a failed zero-usage dispatch, then the buffered
// dispatch): this client has no one-request buffered round trip, so that
// example is not demonstrated here.
func TestMessages_ClaudeCLI_RealE2E_StreamAndNonStream(t *testing.T) {
	bin := requirePinnedClaude(t)

	up := &ccUpstream{}
	var bufferedLeg atomic.Bool
	upstreamURL := ccScriptedUpstream(t, up, func(w http.ResponseWriter, turn ccReqTurn) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch {
		case ccBuffered(turn):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, crNonStreamJSON)
		case !bufferedLeg.Load():
			printSSEFixture(t, w, crStreamRound)
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, crFallbackTrigger)
		}
	})
	gw := ccRealGateway(t, upstreamURL)
	snapshot, await := pfLedger(t)
	baseURL, _ := ccRealServe(t, gw)

	ccAssertPrinted(t, runClaudePrint(t, bin, t.TempDir(), baseURL, claudeTextPrompt), claudeStreamAnswer)
	bodies := up.bodiesSnapshot()
	streamingDispatches := len(bodies)
	if streamingDispatches != 1 {
		t.Fatalf("the streaming round trip must be exactly one upstream dispatch, got %d", streamingDispatches)
	}
	ccAssertTurn(t, bodies[0], true, claudeTextPrompt)
	ccAssertAccounting(t, gw, snapshot, await, []ccAccountingRow{{typ: "request.completed", status: http.StatusOK, in: 7, out: 3}})

	bufferedLeg.Store(true)
	ccAssertPrinted(t, runClaudePrint(t, bin, t.TempDir(), baseURL, claudeTextPrompt), claudeNonStreamAnswer)
	bodies = up.bodiesSnapshot()
	if got := len(bodies) - streamingDispatches; got != 2 {
		t.Fatalf("the buffered reply is reached only through the CLI's two-dispatch fallback (a failed streaming dispatch, then the buffered one): the buffered invocation made %d dispatches", got)
	}
	ccAssertTurn(t, bodies[1], true, claudeTextPrompt)  // the failed fallback trigger
	ccAssertTurn(t, bodies[2], false, claudeTextPrompt) // the buffered dispatch
	ccAssertAccounting(t, gw, snapshot, await, []ccAccountingRow{
		{typ: "request.completed", status: http.StatusOK, in: 7, out: 3},
		{typ: "request.failed", status: http.StatusNotFound, in: 0, out: 0},
		{typ: "request.completed", status: http.StatusOK, in: 6, out: 2},
	})
	t.Logf("real claude CLI: streaming round trip in 1 dispatch; buffered reply only through the 2-dispatch fallback (%d dispatches in total, a one-request buffered round trip is not demonstrated); %s", len(bodies), ccLedgerUnverified)
}

// TestMessages_ClaudeCLI_RealE2E_DeniedTool is the denied-tool failure case:
// the org deny policy on Bash strips the tool_use and repairs the stranded
// finish; the client ends on the surviving text, the Bash command never
// executes (the run-local counter stays at zero), and one upstream dispatch
// with one accounting row settles the turn.
func TestMessages_ClaudeCLI_RealE2E_DeniedTool(t *testing.T) {
	bin := requirePinnedClaude(t)

	counter, executions := ccExecutionCounter(t)
	up := &ccUpstream{}
	upstreamURL := ccScriptedUpstream(t, up, func(w http.ResponseWriter, _ ccReqTurn) {
		w.Header().Set("Content-Type", "text/event-stream")
		printSSEFixture(t, w, crDeniedToolRound(claudeToolCommand(counter)))
	})
	gw := ccRealGateway(t, upstreamURL)
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("Bash")}}, time.Minute)
	snapshot, await := pfLedger(t)
	baseURL, _ := ccRealServe(t, gw)

	ccAssertPrinted(t, runClaudePrint(t, bin, t.TempDir(), baseURL, claudeToolPrompt, "--permission-mode", "bypassPermissions"), claudeDeniedAnswer)
	if got := executions(); got != 0 {
		t.Fatalf("the denied Bash call must never execute: %d execution(s) recorded", got)
	}
	bodies := up.bodiesSnapshot()
	if len(bodies) != 1 {
		t.Fatalf("the denied round must be exactly one upstream dispatch, got %d", len(bodies))
	}
	if got := len(ccToolBlocks(ccAssertTurn(t, bodies[0], true, claudeToolPrompt), "tool_result")); got != 0 {
		t.Fatalf("no tool_result may reach the upstream, got %d", got)
	}
	ccAssertAccounting(t, gw, snapshot, await, []ccAccountingRow{{typ: "request.completed", status: http.StatusOK, in: 7, out: 5}})
	t.Logf("real claude CLI denied-tool round confirmed: 1 upstream dispatch, 0 executions; %s", ccLedgerUnverified)
}

// ccToolThenDoneScript answers the scripted tool round firstRound, then the
// done round once a request carries a tool_result. Returning right after the
// flushed first round is what cuts the stream.
func ccToolThenDoneScript(t *testing.T, firstRound string) func(w http.ResponseWriter, turn ccReqTurn) {
	t.Helper()
	return func(w http.ResponseWriter, turn ccReqTurn) {
		w.Header().Set("Content-Type", "text/event-stream")
		if len(ccToolBlocks(turn, "tool_result")) > 0 {
			printSSEFixture(t, w, crDoneRound)
			return
		}
		printSSEFixture(t, w, firstRound)
		w.(http.Flusher).Flush()
	}
}

// ccIsFreshMessagesPost reports a POST /v1/messages carrying the SDK retry
// counter 0: the client's own new request, not a retry.
func ccIsFreshMessagesPost(r ccClientRequest) bool {
	return r.Method == http.MethodPost && r.Path == "/v1/messages" && r.RetryCount == "0"
}

// ccAssertNoRetry pins how the client followed up on an interrupted
// request. A retried request carries the SDK retry counter 1 and resends
// the same body; the follow-up here keeps counter 0 and extends the
// interrupted request's history with one assistant turn and one
// tool_result turn, which is a new turn, not a retry.
func ccAssertNoRetry(t *testing.T, requests []ccClientRequest) {
	t.Helper()
	if len(requests) != 2 {
		t.Fatalf("the client must send the interrupted request and exactly one follow-up, got %d requests", len(requests))
	}
	for i, r := range requests {
		if !ccIsFreshMessagesPost(r) {
			t.Fatalf("request %d: %s %s x-stainless-retry-count=%q; every follow-up of the interrupted /v1/messages request here must carry the SDK retry counter 0", i+1, r.Method, r.Path, r.RetryCount)
		}
	}
	if requests[1].Body == requests[0].Body {
		t.Fatal("the follow-up replays the interrupted request unchanged: that is a retry, not a new turn")
	}
	interrupted, followUp := ccDecodeOrFatal(t, requests[0].Body), ccDecodeOrFatal(t, requests[1].Body)
	kept := len(interrupted.Messages)
	if len(followUp.Messages) != kept+2 || !reflect.DeepEqual(followUp.Messages[:kept], interrupted.Messages) ||
		followUp.Messages[kept].Role != "assistant" || followUp.Messages[kept+1].Role != "user" {
		t.Fatalf("the follow-up must extend the interrupted history by an assistant turn and a user tool_result turn, got %d -> %d messages", kept, len(followUp.Messages))
	}
}

// TestMessages_ClaudeCLI_RealE2E_TruncatedStreamFollowUp is the cut-stream
// failure case: the upstream ends after a closed tool block, the gateway
// appends its error tail and bills the partial usage once, and the client
// owns the recovery without retrying the interrupted request: it keeps the
// delivered call, executes it exactly once (one counter line) and continues
// with a new turn carrying that result, the SDK retry counter still at 0.
func TestMessages_ClaudeCLI_RealE2E_TruncatedStreamFollowUp(t *testing.T) {
	bin := requirePinnedClaude(t)

	counter, executions := ccExecutionCounter(t)
	command := claudeToolCommand(counter)
	up := &ccUpstream{}
	upstreamURL := ccScriptedUpstream(t, up, ccToolThenDoneScript(t, crCutToolRound(command)))
	gw := ccRealGateway(t, upstreamURL)
	snapshot, await := pfLedger(t)
	baseURL, clientRequests := ccRealServe(t, gw)

	ccAssertPrinted(t, runClaudePrint(t, bin, t.TempDir(), baseURL, claudeToolPrompt, "--permission-mode", "bypassPermissions"), claudeDoneAnswer)
	bodies := up.bodiesSnapshot()
	if len(bodies) != 2 {
		t.Fatalf("exactly one follow-up must come after the cut stream, got %d upstream dispatches", len(bodies))
	}
	ccAssertTurn(t, bodies[0], true, claudeToolPrompt)
	followUp := ccAssertTurn(t, bodies[1], true, claudeToolPrompt)
	if got := executions(); got != 1 {
		t.Fatalf("the delivered Bash call must execute exactly once, got %d execution(s)", got)
	}
	ccAssertDeliveredCall(t, followUp, command)
	ccAssertSuccessfulResult(t, followUp)
	ccAssertNoRetry(t, clientRequests())
	ccAssertAccounting(t, gw, snapshot, await, []ccAccountingRow{
		{typ: "request.completed", status: http.StatusOK, in: 4, out: 0},
		{typ: "request.completed", status: http.StatusOK, in: 5, out: 2},
	})
	t.Logf("real claude CLI truncated-stream recovery confirmed: 2 upstream dispatches, 1 execution, no retry of the interrupted request (a new tool-result turn); %s", ccLedgerUnverified)
}

// ccClientEvent is one line of the CLI's stream-json --verbose output.
type ccClientEvent struct {
	Type              string `json:"type"`
	Subtype           string `json:"subtype"`
	IsError           bool   `json:"is_error"`
	IsAPIErrorMessage bool   `json:"is_api_error_message"`
	Result            string `json:"result"`
	NumTurns          int    `json:"num_turns"`
	Message           struct {
		Model   string       `json:"model"`
		Content []ccReqBlock `json:"content"`
	} `json:"message"`
}

func ccClientEvents(t *testing.T, stdout string) []ccClientEvent {
	t.Helper()
	var events []ccClientEvent
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		var ev ccClientEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("the CLI's stream-json output must be one JSON event per line: %v\n%.200s", err, line)
		}
		events = append(events, ev)
	}
	return events
}

// ccAPIErrorReports returns the texts of the synthetic messages the CLI
// prints when it reports an API error, and how many events carry that
// flag: a flagged event with no text still counts as a report.
func ccAPIErrorReports(events []ccClientEvent) (texts []string, flagged int) {
	for _, ev := range events {
		if !ev.IsAPIErrorMessage {
			continue
		}
		flagged++
		for _, block := range ev.Message.Content {
			texts = append(texts, block.Text)
		}
	}
	return texts, flagged
}

// ccAssertResult pins the CLI's own final result: one successful result
// event with exactly the scripted answer, counting two turns (the
// interrupted one and the tool-result turn; a retried request adds none).
func ccAssertResult(t *testing.T, events []ccClientEvent, want string) {
	t.Helper()
	var results []ccClientEvent
	for _, ev := range events {
		if ev.Type == "result" {
			results = append(results, ev)
		}
	}
	if len(results) != 1 {
		t.Fatalf("the CLI must print exactly one result event, got %d", len(results))
	}
	r := results[0]
	if r.Subtype != "success" || r.IsError || r.Result != want || r.NumTurns != 2 {
		t.Fatalf("result event subtype=%q is_error=%v num_turns=%d result=%q; want success, two turns and exactly %q", r.Subtype, r.IsError, r.NumTurns, r.Result, want)
	}
}

// ccCutAPIError is the one message the pinned CLI prints to its user when
// the stream is cut after the closed tool block.
const ccCutAPIError = "API Error: Server error mid-response. The response above may be incomplete."

// TestMessages_ClaudeCLI_RealE2E_TruncatedStreamClientObservation reads the
// cut stream from the client's own side (stream-json --verbose) with an
// uncut first round as the control: only the cut makes the client report an
// API error, and in both runs the client does not retry — one executed tool
// action, then a new tool-result turn with the SDK retry counter at 0.
func TestMessages_ClaudeCLI_RealE2E_TruncatedStreamClientObservation(t *testing.T) {
	bin := requirePinnedClaude(t)
	for _, v := range []struct {
		name, tail string
		apiErrors  []string
	}{
		{"cut", "", []string{ccCutAPIError}},
		{"uncut", crToolUseFinish, nil},
	} {
		t.Run(v.name, func(t *testing.T) {
			counter, executions := ccExecutionCounter(t)
			up := &ccUpstream{}
			firstRound := crCutToolRound(claudeToolCommand(counter)) + v.tail
			upstreamURL := ccScriptedUpstream(t, up, ccToolThenDoneScript(t, firstRound))
			gw := ccRealGateway(t, upstreamURL)
			baseURL, clientRequests := ccRealServe(t, gw)

			stdout := runClaudePrint(t, bin, t.TempDir(), baseURL, claudeToolPrompt,
				"--permission-mode", "bypassPermissions", "--output-format", "stream-json", "--verbose")
			events := ccClientEvents(t, stdout)
			if texts, flagged := ccAPIErrorReports(events); !slices.Equal(texts, v.apiErrors) || flagged != len(v.apiErrors) {
				t.Fatalf("after the %s first round the client must report exactly the API error messages %q, got %q in %d flagged event(s)", v.name, v.apiErrors, texts, flagged)
			}
			if got := executions(); got != 1 {
				t.Fatalf("the delivered Bash call must execute exactly once, got %d execution(s)", got)
			}
			bodies := up.bodiesSnapshot()
			if len(bodies) != 2 {
				t.Fatalf("the %s run must be exactly two upstream dispatches, got %d", v.name, len(bodies))
			}
			ccAssertTurn(t, bodies[0], true, claudeToolPrompt)
			ccAssertTurn(t, bodies[1], true, claudeToolPrompt)
			ccAssertNoRetry(t, clientRequests())
			ccAssertResult(t, events, claudeDoneAnswer)
			t.Logf("%s first round: API error messages %q, 2 upstream dispatches, 1 execution, SDK retry counter 0 on both requests; %s", v.name, v.apiErrors, ccLedgerUnverified)
		})
	}
}

// ccDropMaxTokens and ccRenameMessages break one required member each:
// the two omissions the wire oracle must refuse.
func ccDropMaxTokens(m map[string]json.RawMessage) { delete(m, "max_tokens") }

func ccRenameMessages(m map[string]json.RawMessage) {
	m["MESSAGES"] = m["messages"]
	delete(m, "messages")
}

// ccMutateMembers returns body with mutate applied to its top-level JSON
// members; every other member, nested content included, is carried verbatim.
func ccMutateMembers(body []byte, mutate func(map[string]json.RawMessage)) ([]byte, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(body, &members); err != nil {
		return nil, err
	}
	mutate(members)
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(members); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(out.Bytes()), nil
}

// ccBreakingForwarder serves the client a loopback base URL that forwards
// every request to the gateway with mutate applied to the top-level JSON
// members of its body: the gateway receives what a client sending one
// broken member would put on the wire.
func ccBreakingForwarder(t *testing.T, gatewayURL string, mutate func(map[string]json.RawMessage)) string {
	t.Helper()
	target, err := url.Parse(gatewayURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		broken, err := ccMutateMembers(raw, mutate)
		if err != nil {
			t.Errorf("forwarder: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(broken))
		r.ContentLength = int64(len(broken))
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestMessages_ClaudeCLI_RealE2E_WireOracleRejectsBrokenRequest is the
// known-red control of the wire oracle: a loopback forwarder between the
// client and the gateway breaks one required member of the request. The
// scripted recipient must refuse such a relay and the client must not see
// the scripted answer.
func TestMessages_ClaudeCLI_RealE2E_WireOracleRejectsBrokenRequest(t *testing.T) {
	bin := requirePinnedClaude(t)
	for _, tc := range []struct {
		name   string
		mutate func(map[string]json.RawMessage)
		absent string
	}{
		{"max_tokens dropped", ccDropMaxTokens, "max_tokens"},
		{"messages key renamed", ccRenameMessages, "messages"},
	} {
		t.Run(tc.name, func(t *testing.T) { ccAssertBrokenRelayRefused(t, bin, tc.mutate, tc.absent) })
	}
}

// ccAssertBrokenRelayRefused runs the streaming round trip with mutate
// applied between the client and the gateway and requires the scripted
// recipient's refusal from independent sides: every dispatch it recorded
// lacks the member and was refused for that reason, and the scripted
// answer did not reach the client.
func ccAssertBrokenRelayRefused(t *testing.T, bin string, mutate func(map[string]json.RawMessage), absent string) {
	t.Helper()
	up := &ccUpstream{}
	var mu sync.Mutex
	var refusals []string
	record := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		refusals = append(refusals, fmt.Sprintf(format, args...))
	}
	recipient := httptest.NewServer(ccScriptedHandler(up, record, func(w http.ResponseWriter, _ ccReqTurn) {
		w.Header().Set("Content-Type", "text/event-stream")
		printSSEFixture(t, w, crStreamRound)
	}))
	t.Cleanup(recipient.Close)
	gw := ccRealGateway(t, recipient.URL)
	gatewayURL, clientRequests := ccRealServe(t, gw)
	home := t.TempDir()
	env := append(claudeCleanEnv(home), claudeGatewayEnv(ccBreakingForwarder(t, gatewayURL, mutate))...)
	run := runClaude(t, bin, home, env, "-p", claudeTextPrompt, "--model", claudeModelAlias)

	bodies := up.bodiesSnapshot()
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("the broken relay never reached the recipient")
	}
	for _, body := range bodies {
		var members map[string]json.RawMessage
		if err := json.Unmarshal([]byte(body), &members); err != nil {
			t.Fatalf("a recorded upstream body is not a JSON object: %v\n%.300s", err, body)
		}
		if _, ok := members[absent]; ok {
			t.Fatalf("the forwarder did not remove the member %q from a relayed body", absent)
		}
	}
	if len(refusals) != len(bodies) {
		t.Fatalf("the scripted recipient answered a relay without the required wire member %q as a successful round trip: %d dispatches, %d refusals, scripted answer reached the client: %v", absent, len(bodies), len(refusals), strings.TrimSpace(run.stdout) == claudeStreamAnswer)
	}
	for _, reason := range refusals {
		if !strings.Contains(reason, fmt.Sprintf("%q is absent", absent)) {
			t.Fatalf("the recipient refused for another reason: %s", reason)
		}
	}
	if strings.TrimSpace(run.stdout) == claudeStreamAnswer {
		t.Fatalf("the scripted answer reached the client through a relay without %q", absent)
	}
	t.Logf("relay without %q: %d upstream dispatches, all refused by the scripted recipient; client SDK retry counters %v; the scripted answer did not reach the client", absent, len(bodies), ccRetryCounts(clientRequests()))
}

// ccRetryCounts lists the SDK retry counter of each client request, in order.
func ccRetryCounts(requests []ccClientRequest) []string {
	counts := make([]string, 0, len(requests))
	for _, r := range requests {
		counts = append(counts, r.RetryCount)
	}
	return counts
}
