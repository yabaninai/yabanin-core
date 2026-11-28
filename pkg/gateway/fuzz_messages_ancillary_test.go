package cli

// Bounded fuzz-seed contract over the messages ancillary surface
// (pkg/gateway/messages_count.go, messages_endpoint.go,
// responses_endpoint.go). Every seed drives the real handlers through the
// real route stack (auth middleware, admission, the anthropic error
// envelope) against loopback-only upstreams and asserts the observable wire
// facts: statuses, Anthropic error shapes, the estimated / dropped /
// unsupported headers, session propagation into durable facts, the upstream
// model rewrite and the error-envelope state machine. No network beyond
// loopback dial-outs.
//
// Determinism: the fuzzed payload is embedded as ONE quoted JSON string into
// canonically rebuilt request bodies, and the loopback upstream dispatches on
// parsed JSON fields (never on raw substrings), so every execution — seed or
// fuzzer-mutated — follows the same control flow and every assertion runs;
// the -fuzz engine explores wire behavior without producing a false crasher.
// Scenarios are named functions dispatched through the ancillaryScenarios
// registry; an unknown or mutated scenario string drives the canonical
// fallback set.
//
// Production code is unchanged; the zero-hit blocks below that cannot be
// reached by any input are recorded here for independent review:
//
// messages_endpoint.go 40.4 (every AnthropicToChat error carries Status 400
// or 500, see pkg/apiformat/anthropic_to_chat.go, so the zero-status
// FormatError arm never fires), 67.3 and 79.3 (json.Marshal of an all-string
// map cannot fail), responses_endpoint.go 64.3 (cut is the constant 1024
// minus len(",…") and never negative).
//
// messages_count.go 95.4 — the deferred resp.Body.Close() error arm — is
// reachable only through a TLS upstream answering 101 Switching Protocols
// whose peer aborts with RST, so tls.Conn.Close's close_notify write fails.
// No deterministic test can construct it: the count_tokens pool.Get is
// hard-coded to provider "anthropic" (messages_count.go:78), the adapter
// factory is a closed switch whose only TLSConfigProvider is Sber
// (pkg/provider/factory.go), the anthropic adapter carries no TLSConfig,
// upstream.Options exposes no TLS field, and Pool.clients is unexported, so
// the loopback upstream's self-signed CA can never be trusted by the
// SSRF-guarded client. Plain-HTTP 101 plus a hard RST is insufficient:
// net.TCPConn.Close returns nil after a peer reset.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/reireirei/yabanin/pkg/apiformat"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
	"github.com/stretchr/testify/require"
)

const fuzzAncillaryBodyLimit = 32 << 10

var (
	errAncillaryRegistryDown = errors.New("fuzz ancillary: model registry unavailable")
	errAncillaryBodyDown     = errors.New("fuzz ancillary: body read failure")
)

// fuzzAncillaryErrResolver is a modelResolver whose checked resolution fails:
// a registry outage is terminal (RT-06) — the admission path answers 503 and
// the native probe degrades to the adapted path.
type fuzzAncillaryErrResolver struct{}

func (fuzzAncillaryErrResolver) Resolve(_ context.Context, name string) resolver.ModelInfo {
	return resolver.ModelInfo{ModelName: name, Enabled: true}
}

func (fuzzAncillaryErrResolver) ResolveChecked(context.Context, string) (resolver.ModelInfo, error) {
	return resolver.ModelInfo{}, errAncillaryRegistryDown
}

// fuzzAncillaryErrReader is a request body that always fails.
type fuzzAncillaryErrReader struct{}

func (fuzzAncillaryErrReader) Read([]byte) (int, error) { return 0, errAncillaryBodyDown }

// ancillaryAnthropicStub resolves the Anthropic native model against a
// chosen upstream; an empty credential falls back to the gateway key.
func ancillaryAnthropicStub(upstreamURL, apiKey string) stubModelResolver {
	return stubModelResolver{
		"claude-3-5-sonnet": {
			ModelName:      "claude-upstream",
			Provider:       "anthropic",
			UpstreamURL:    upstreamURL,
			UpstreamAPIKey: apiKey,
			Enabled:        true,
		},
	}
}

// ancillaryUpstream is the shared loopback upstream recording the last relay.
type ancillaryUpstream struct {
	mu   sync.Mutex
	path string
	body string
}

func (u *ancillaryUpstream) saw() (string, string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.path, u.body
}

const (
	ancillaryChatJSON = `{"id":"c1","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
	ancillaryChatSSE  = "data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"he\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n" +
		"data: [DONE]\n\n"
	ancillaryMessageJSON   = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`
	ancillaryCountJSON     = `{"input_tokens":17}`
	ancillaryResponsesJSON = `{"id":"resp_1","output":[{"type":"message"}],"usage":{"input_tokens":1,"output_tokens":1}}`
)

// ancillaryWire is the dispatch contract of the loopback upstream. Dispatch
// reads parsed JSON fields, so payload bytes embedded as JSON strings can
// never flip the fixture branch.
type ancillaryWire struct {
	Stream    bool `json:"stream"`
	FuzzError bool `json:"yb_fuzz_error"`
	FuzzNoCT  bool `json:"yb_fuzz_noct"`
}

func (u *ancillaryUpstream) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.path = r.URL.Path
		u.body = string(raw)
		u.mu.Unlock()
		var wire ancillaryWire
		_ = json.Unmarshal(raw, &wire)
		switch r.URL.Path {
		case "/v1/messages/count_tokens":
			if wire.FuzzNoCT {
				return // empty 200: no bytes, so the wire carries no Content-Type
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(ancillaryCountJSON))
		case "/v1/messages":
			if wire.FuzzError {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"upstream"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(ancillaryMessageJSON))
		case "/v1/responses":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(ancillaryResponsesJSON))
		default: // /v1/chat/completions
			if wire.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(ancillaryChatSSE))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(ancillaryChatJSON))
		}
	})
}

// ancillaryTruncationUpstream declares more body bytes than it sends: the
// gateway's read of the upstream response always fails.
func ancillaryTruncationUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "4096")
		_, _ = w.Write([]byte(`{"partial":`))
	}))
}

func ancillaryPost(t *testing.T, gw *gateway, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	router := chi.NewRouter()
	gw.routes(router)
	router.ServeHTTP(rec, req)
	return rec
}

// ancillaryObserveCompleted captures the durable terminal fact of one exec.
func ancillaryObserveCompleted(t *testing.T) func() *eventpub.Event {
	t.Helper()
	var mu sync.Mutex
	var ev *eventpub.Event
	restore := observeEvent(func(e *eventpub.Event) {
		if e != nil && e.EventType == "request.completed" {
			mu.Lock()
			ev = e
			mu.Unlock()
		}
	})
	t.Cleanup(restore)
	return func() *eventpub.Event {
		mu.Lock()
		defer mu.Unlock()
		return ev
	}
}

// ancillaryQuote embeds the fuzzed payload as one JSON string value.
func ancillaryQuote(payload []byte) string {
	encoded, err := json.Marshal(string(payload))
	if err != nil {
		return `""`
	}
	return string(encoded)
}

// Canonical request bodies; the fuzzed payload rides inside as one quoted
// JSON string value.
func ancillaryCountBody(q string) string {
	return fmt.Sprintf(`{"model":"claude-3-5-sonnet","messages":[{"role":"user","content":%s}],"yb_fuzz":%s}`, q, q)
}

func ancillaryCountEstimateBody(q string) string {
	return fmt.Sprintf(`{"model":"m","system":"abcd","messages":[{"role":"user","content":%s}],"tools":[{"name":"a"}]}`, q)
}

func ancillaryMessagesBody(q string, stream bool) string {
	return fmt.Sprintf(`{"model":"m","max_tokens":8,"top_k":3,"stream":%t,"messages":[{"role":"user","content":%s}],"yb_fuzz":%s}`, stream, q, q)
}

func ancillaryNativeBody(q string, failUpstream bool) string {
	flag := ""
	if failUpstream {
		flag = `"yb_fuzz_error":true,`
	}
	return fmt.Sprintf(`{"model":"claude-3-5-sonnet","max_tokens":8,%s"messages":[{"role":"user","content":%s}]}`, flag, q)
}

func ancillaryResponsesBody(q string, mode string) string {
	switch mode {
	case "adapted":
		return fmt.Sprintf(`{"model":"m","input":%s,"zzz_unknown":1,"prompt_cache_key":"sess-cache-1"}`, q)
	case "previous-id":
		return fmt.Sprintf(`{"model":"m","input":%s,"previous_response_id":"x"}`, q)
	default: // native
		return fmt.Sprintf(`{"model":"m","input":%s}`, q)
	}
}

// Canonical downstream error bodies for the envelope state machine: the
// fuzzed payload is the quoted message, so the envelope's prefix check
// sees a stable shape.
func ancillaryHoldBody(q string) string {
	return fmt.Sprintf(`{"error":{"message":%s,"type":"api_error"}}`, q)
}

func ancillaryPrefixedBody(q string) string {
	return fmt.Sprintf(`{"type":"error","error":{"type":"rate_limit_error","message":%s}}`, q)
}

// FuzzMessagesAncillaryContract drives one ancillaryScenarios entry with
// the payload embedded as a quoted JSON string; unknown scenario strings
// drive the canonical fallback set.
func FuzzMessagesAncillaryContract(f *testing.F) {
	up := &ancillaryUpstream{}
	server := httptest.NewServer(up.handler())
	f.Cleanup(server.Close)

	f.Add("ct-passthrough", []byte(`{"model":"claude-3-5-sonnet","messages":[{"role":"user","content":"Hi"}]}`))
	f.Add("ct-no-upstream-key", []byte(`{"model":"claude-3-5-sonnet","messages":[{"role":"user","content":"Hi"}]}`))
	f.Add("ct-estimate", []byte(`{"model":"m","system":"abcd","messages":[{"role":"user","content":"Hi"}]}`))
	f.Add("ct-pool-nil", []byte(""))
	f.Add("ct-bad-url", []byte(`{"model":"claude-3-5-sonnet"}`))
	f.Add("ct-dead-upstream", []byte(`{"model":"claude-3-5-sonnet"}`))
	f.Add("ct-truncated", []byte(`{"model":"claude-3-5-sonnet"}`))
	f.Add("ct-no-content-type", []byte(`{"model":"claude-3-5-sonnet","messages":[]}`))
	f.Add("ct-invalid-model", []byte(`{}`))
	f.Add("ct-bad-task", []byte(`{"model":"m"}`))
	f.Add("ct-resolver-error", []byte(`{"model":"m"}`))
	f.Add("ct-read-error", []byte(""))
	f.Add("msg-adapted", []byte(`{"model":"m","max_tokens":8,"top_k":3,"messages":[{"role":"user","content":"Hi"}]}`))
	f.Add("msg-adapted-stream", []byte(`{"model":"m","max_tokens":8,"top_k":3,"stream":true,"messages":[{"role":"user","content":"Hi"}]}`))
	f.Add("msg-native", []byte(`{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}]}`))
	f.Add("msg-native-upstream-error", []byte(`{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"Hi"}]}`))
	f.Add("msg-conversion-error", []byte(`{"model":"m","max_tokens":1}`))
	f.Add("msg-read-error", []byte(""))
	f.Add("msg-bad-session-id", []byte(`{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"Hi"}]}`))
	f.Add("resp-adapted", []byte(`{"model":"m","input":"Hi","zzz_unknown":1,"prompt_cache_key":"sess-cache-1"}`))
	f.Add("resp-prev-id", []byte(`{"model":"m","input":"Hi","previous_response_id":"x"}`))
	f.Add("resp-conversion-error", []byte(`{}`))
	f.Add("resp-read-error", []byte(""))
	f.Add("resp-native", []byte(`{"model":"m","input":"Hi"}`))
	f.Add("resp-native-deny", []byte(`{"model":"m","input":"Hi"}`))
	f.Add("want-false", []byte(""))
	f.Add("env-auto200", []byte("hello"))
	f.Add("env-created", []byte("created"))
	f.Add("env-flush-hold", []byte(`{"error":{"message":"down","type":"api_error"}}`))
	f.Add("env-flush-pass", []byte("hello"))
	f.Add("env-double-header", []byte(`{"error":{"message":"down","type":"api_error"}}`))
	f.Add("env-hdr-replay", []byte(`{"error":{"message":"down","type":"api_error"}}`))
	f.Add("env-prefixed", []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
	f.Add("unit-writers", []byte(""))

	f.Fuzz(func(t *testing.T, scenario string, payload []byte) {
		blob := payload
		if len(blob) > fuzzAncillaryBodyLimit {
			blob = blob[:fuzzAncillaryBodyLimit]
		}
		q := ancillaryQuote(blob)
		if run, ok := ancillaryScenarios[scenario]; ok {
			run(t, server.URL, up, q, blob)
			return
		}
		ancillaryFallbackDrive(t, server.URL, up, q)
	})
}

// ancillaryScenario is the uniform seed dispatch shape: the loopback upstream
// URL, the shared relay recorder, the JSON-quoted fuzz payload and the raw
// payload. Scenarios that need fewer inputs ignore the extras.
type ancillaryScenario func(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, blob []byte)

// ancillaryScenarios dispatches the frozen seeds; the entries mirror the
// f.Add list above one-to-one.
var ancillaryScenarios = map[string]ancillaryScenario{
	"ct-passthrough":            ancillaryCountPassthrough,
	"ct-no-upstream-key":        ancillaryCountNoUpstreamKey,
	"ct-estimate":               ancillaryCountEstimate,
	"ct-pool-nil":               ancillaryCountPoolNil,
	"ct-bad-url":                ancillaryCountBadURL,
	"ct-dead-upstream":          ancillaryCountDeadUpstream,
	"ct-truncated":              ancillaryCountTruncated,
	"ct-no-content-type":        ancillaryCountNoContentType,
	"ct-invalid-model":          ancillaryCountInvalidModel,
	"ct-bad-task":               ancillaryCountBadTask,
	"ct-resolver-error":         ancillaryCountResolverError,
	"ct-read-error":             ancillaryCountReadError,
	"msg-adapted":               ancillaryMessagesAdapted,
	"msg-adapted-stream":        ancillaryMessagesAdaptedStream,
	"msg-native":                ancillaryMessagesNative,
	"msg-native-upstream-error": ancillaryMessagesNativeUpstreamError,
	"msg-conversion-error":      ancillaryMessagesConversionError,
	"msg-read-error":            ancillaryMessagesReadError,
	"msg-bad-session-id":        ancillaryMessagesBadSessionID,
	"resp-adapted":              ancillaryResponsesAdapted,
	"resp-prev-id":              ancillaryResponsesPreviousID,
	"resp-conversion-error":     ancillaryResponsesConversionError,
	"resp-read-error":           ancillaryResponsesReadError,
	"resp-native":               ancillaryResponsesNative,
	"resp-native-deny":          ancillaryResponsesNativeDeny,
	"want-false":                ancillaryWantNativeFalse,
	"env-auto200":               ancillaryEnvelopeAuto200,
	"env-created":               ancillaryEnvelopeCreated,
	"env-flush-hold":            ancillaryEnvelopeFlushHold,
	"env-flush-pass":            ancillaryEnvelopeFlushPass,
	"env-double-header":         ancillaryEnvelopeDoubleHeader,
	"env-hdr-replay":            ancillaryEnvelopeHeaderReplay,
	"env-prefixed":              ancillaryEnvelopePrefixed,
	"unit-writers":              ancillaryUnitWriters,
}

// ancillaryFallbackDrive is the unknown-scenario path: the canonical error
// scenarios with rebuilt bodies.
func ancillaryFallbackDrive(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string) {
	t.Helper()
	ancillaryMessagesConversionError(t, upstreamURL, up, q, nil)
	ancillaryResponsesConversionError(t, upstreamURL, up, q, nil)
	ancillaryCountEstimate(t, upstreamURL, up, q, nil)
	ancillaryCountResolverError(t, upstreamURL, up, q, nil)
}

// --- count_tokens scenarios -------------------------------------------------

// Passthrough: admitted, anthropic provider, relayed verbatim with the model
// rewritten to the registry name and the upstream content type preserved.
func ancillaryCountPassthrough(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	ancillaryCountRelay(t, upstreamURL, up, ancillaryCountBody(q), "upstream-key")
}

// Same relay with an empty per-model key: the gateway key is used instead.
func ancillaryCountNoUpstreamKey(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	ancillaryCountRelay(t, upstreamURL, up, ancillaryCountBody(q), "")
}

func ancillaryCountRelay(t *testing.T, upstreamURL string, up *ancillaryUpstream, body, apiKey string) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	gw.res = ancillaryAnthropicStub(upstreamURL, apiKey)
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Equal(t, ancillaryCountJSON, rec.Body.String())
	require.Empty(t, rec.Header().Get("X-Yabanin-Estimated"))
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	path, upstreamBody := up.saw()
	require.Equal(t, "/v1/messages/count_tokens", path)
	require.Contains(t, upstreamBody, `"model":"claude-upstream"`)
}

// Estimate: a non-anthropic provider answers the local estimator contract.
func ancillaryCountEstimate(t *testing.T, upstreamURL string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryCountEstimateBody(q)
	gw := responsesTestGateway(t, upstreamURL)
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Equal(t, "true", rec.Header().Get("X-Yabanin-Estimated"))
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	var doc struct {
		System   json.RawMessage `json:"system"`
		Messages json.RawMessage `json:"messages"`
		Tools    json.RawMessage `json:"tools"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &doc))
	n := len(doc.System) + len(doc.Messages) + len(doc.Tools)
	require.Equal(t, (n+3)/4, out.InputTokens)
}

// Pool nil: the passthrough degrades to an explicit 502.
func ancillaryCountPoolNil(t *testing.T, _ string, _ *ancillaryUpstream, _ string, _ []byte) {
	t.Helper()
	gw := &gateway{log: slog.New(slog.DiscardHandler)}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages/count_tokens", nil)
	rec := httptest.NewRecorder()
	gw.countTokensPassthrough(rec, req, admitted{})
	// The direct call bypasses the route-level error envelope, so the body
	// is the canonical OpenAI-shaped gateway error.
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Contains(t, rec.Body.String(), "upstream is not configured")
	require.Contains(t, rec.Body.String(), `"type":"api_error"`)
}

// Malformed upstream URL: pool acquisition fails, explicit 502.
func ancillaryCountBadURL(t *testing.T, upstreamURL string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	gw.res = ancillaryAnthropicStub("ftp://127.0.0.1:1/nope", "upstream-key")
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
}

// Dead upstream: the relay fails at request time, explicit 502.
func ancillaryCountDeadUpstream(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, "http://127.0.0.1:9")
	gw.res = ancillaryAnthropicStub("http://127.0.0.1:1/dead", "upstream-key")
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
}

// Truncated upstream body: the read fails mid-body, explicit 502.
func ancillaryCountTruncated(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	trunc := ancillaryTruncationUpstream(t)
	t.Cleanup(trunc.Close)
	gw := responsesTestGateway(t, trunc.URL)
	gw.res = ancillaryAnthropicStub(trunc.URL, "upstream-key")
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
}

// Upstream reply without a wire Content-Type (an empty body — Go's server
// sniffs every non-empty body into one): the gateway defaults the client
// type to application/json.
func ancillaryCountNoContentType(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"model":"claude-3-5-sonnet","yb_fuzz_noct":true,"yb_fuzz":%s,"messages":[]}`, q)
	gw := responsesTestGateway(t, upstreamURL)
	gw.res = ancillaryAnthropicStub(upstreamURL, "upstream-key")
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Empty(t, rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	path, _ := up.saw()
	require.Equal(t, "/v1/messages/count_tokens", path)
}

// Missing model: explicit 400 in the Anthropic error shape.
func ancillaryCountInvalidModel(t *testing.T, upstreamURL string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"yb_fuzz":%s}`, q)
	gw := responsesTestGateway(t, upstreamURL)
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", body, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), `"type":"invalid_request_error"`)
}

// Malformed task tag: admission refuses before any upstream work.
func ancillaryCountBadTask(t *testing.T, upstreamURL string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q),
		map[string]string{"X-Yabanin-Task": "bad task!"})
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
}

// Registry outage: the terminal 503 rides the error envelope with
// x-should-retry set for the retryable status.
func ancillaryCountResolverError(t *testing.T, upstreamURL string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	gw.res = fuzzAncillaryErrResolver{}
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Equal(t, "true", rec.Header().Get("X-Should-Retry"))
}

// Request-body read failure: explicit 400.
func ancillaryCountReadError(t *testing.T, upstreamURL string, _ *ancillaryUpstream, _ string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages/count_tokens", fuzzAncillaryErrReader{})
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	router := chi.NewRouter()
	gw.routes(router)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"error"`)
}

// --- messages scenarios -----------------------------------------------------

// Adapted: the anthropic body is translated, the claude-code session id
// seeds the durable identity, and the chat answer comes back as Messages
// JSON or as a Messages SSE stream.
func ancillaryMessagesAdapted(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	ancillaryMessagesRelay(t, upstreamURL, up, ancillaryMessagesBody(q, false), false)
}

// Adapted with stream:true: the SSE stream is converted to Messages events.
func ancillaryMessagesAdaptedStream(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	ancillaryMessagesRelay(t, upstreamURL, up, ancillaryMessagesBody(q, true), true)
}

func ancillaryMessagesRelay(t *testing.T, upstreamURL string, up *ancillaryUpstream, body string, stream bool) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	completed := ancillaryObserveCompleted(t)
	rec := ancillaryPost(t, gw, "/v1/messages", body,
		map[string]string{"x-claude-code-session-id": "cc-sess-1"})
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	if stream {
		require.Contains(t, rec.Body.String(), "message_start")
		require.Contains(t, rec.Body.String(), "message_stop")
	} else {
		require.Contains(t, rec.Body.String(), `"type":"message"`)
		require.Contains(t, rec.Body.String(), `"text":"ok"`)
	}
	path, _ := up.saw()
	require.Equal(t, "/v1/chat/completions", path)
	ev := completed()
	require.NotNil(t, ev)
	require.Equal(t, "messages", ev.Endpoint)
	require.Equal(t, "cc-sess-1", ev.SessionID)
}

// Native: the anthropic body is relayed untranslated with the model
// rewritten to the registry name.
func ancillaryMessagesNative(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryNativeBody(q, false)
	gw := nativeMessagesGateway(t, upstreamURL)
	rec := ancillaryPost(t, gw, "/v1/messages", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Equal(t, ancillaryMessageJSON, rec.Body.String())
	path, upstreamBody := up.saw()
	require.Equal(t, "/v1/messages", path)
	require.Contains(t, upstreamBody, `"model":"claude-upstream"`)
}

// Native upstream failure: the upstream anthropic error body is relayed
// through the envelope unchanged (already in the anthropic shape).
func ancillaryMessagesNativeUpstreamError(t *testing.T, upstreamURL string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryNativeBody(q, true)
	gw := nativeMessagesGateway(t, upstreamURL)
	rec := ancillaryPost(t, gw, "/v1/messages", body, nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), "upstream")
}

// Conversion failure: the translation error is converted into the Anthropic
// error document.
func ancillaryMessagesConversionError(t *testing.T, upstreamURL string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"max_tokens":1,"yb_fuzz":%s}`, q)
	gw := responsesTestGateway(t, upstreamURL)
	rec := ancillaryPost(t, gw, "/v1/messages", body, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), `"type":"invalid_request_error"`)
}

// Request-body read failure: explicit 400.
func ancillaryMessagesReadError(t *testing.T, upstreamURL string, _ *ancillaryUpstream, _ string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", fuzzAncillaryErrReader{})
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	router := chi.NewRouter()
	gw.routes(router)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"error"`)
}

// Invalid claude-code session id: the identity must not be adopted.
func ancillaryMessagesBadSessionID(t *testing.T, upstreamURL string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	completed := ancillaryObserveCompleted(t)
	rec := ancillaryPost(t, gw, "/v1/messages", ancillaryMessagesBody(q, false),
		map[string]string{"x-claude-code-session-id": "bad session id!"})
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	ev := completed()
	require.NotNil(t, ev)
	require.NotEqual(t, "bad session id!", ev.SessionID)
}

// --- responses scenarios ----------------------------------------------------

// Adapted: unknown fields ride the unsupported header, prompt_cache_key
// seeds the session identity, and the answer is Responses-shaped.
func ancillaryResponsesAdapted(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryResponsesBody(q, "adapted")
	gw := responsesTestGateway(t, upstreamURL)
	completed := ancillaryObserveCompleted(t)
	rec := ancillaryPost(t, gw, "/v1/responses", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"id":"resp_`)
	require.Contains(t, rec.Header().Get("X-Yabanin-Unsupported"), "zzz_unknown")
	path, _ := up.saw()
	require.Equal(t, "/v1/chat/completions", path)
	ev := completed()
	require.NotNil(t, ev)
	require.Equal(t, "responses", ev.Endpoint)
	require.Equal(t, "sess-cache-1", ev.SessionID)
}

// previous_response_id: refused with the stateless-Responses contract.
func ancillaryResponsesPreviousID(t *testing.T, upstreamURL string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryResponsesBody(q, "previous-id")
	gw := responsesTestGateway(t, upstreamURL)
	rec := ancillaryPost(t, gw, "/v1/responses", body, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "previous_response_not_supported")
}

// Missing model: explicit 400 with the Responses error shape.
func ancillaryResponsesConversionError(t *testing.T, upstreamURL string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"yb_fuzz":%s}`, q)
	gw := responsesTestGateway(t, upstreamURL)
	rec := ancillaryPost(t, gw, "/v1/responses", body, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "model is required")
}

// Request-body read failure: explicit 400.
func ancillaryResponsesReadError(t *testing.T, upstreamURL string, _ *ancillaryUpstream, _ string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", fuzzAncillaryErrReader{})
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	router := chi.NewRouter()
	gw.routes(router)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "request body too large or malformed")
}

// Native: a listed provider with a clean policy rides the passthrough.
func ancillaryResponsesNative(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryResponsesBody(q, "native")
	gw := responsesTestGateway(t, upstreamURL)
	gw.cfg.ResponsesNativeProviders = []string{"openai"}
	gw.res = stubModelResolver{"m": {ModelName: "m", Provider: "openai", UpstreamURL: upstreamURL, Enabled: true}}
	rec := ancillaryPost(t, gw, "/v1/responses", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Equal(t, ancillaryResponsesJSON, rec.Body.String())
	path, _ := up.saw()
	require.Equal(t, "/v1/responses", path)
}

// Native with a deny policy: the request must fall back to translation.
func ancillaryResponsesNativeDeny(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryResponsesBody(q, "native")
	gw := responsesTestGateway(t, upstreamURL)
	gw.cfg.ResponsesNativeProviders = []string{"openai"}
	gw.res = stubModelResolver{"m": {ModelName: "m", Provider: "openai", UpstreamURL: upstreamURL, Enabled: true}}
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("shell")}}, time.Minute)
	rec := ancillaryPost(t, gw, "/v1/responses", body, map[string]string{"X-Org-Id": "org-1"})
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	path, _ := up.saw()
	require.Equal(t, "/v1/chat/completions", path)
}

// wantResponsesNative decision matrix: no providers, unreadable body,
// registry outage, provider miss.
func ancillaryWantNativeFalse(t *testing.T, upstreamURL string, _ *ancillaryUpstream, _ string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", nil)
	require.False(t, gw.wantResponsesNative(req, []byte(`{"model":"m"}`)))
	gw.cfg.ResponsesNativeProviders = []string{"openai"}
	require.False(t, gw.wantResponsesNative(req, []byte("torn")))
	gw.res = fuzzAncillaryErrResolver{}
	require.False(t, gw.wantResponsesNative(req, []byte(`{"model":"m"}`)))
	gw.res = stubModelResolver{"m": {ModelName: "m", Provider: "anthropic", UpstreamURL: upstreamURL, Enabled: true}}
	require.False(t, gw.wantResponsesNative(req, []byte(`{"model":"m"}`)))
}

// --- envelope compositions --------------------------------------------------

// ancillaryServeEnvelope drives the real error envelope with a synthetic
// downstream handler to pin the envelope state machine.
func ancillaryServeEnvelope(t *testing.T, next http.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(body))
	anthropicErrorEnvelope(next).ServeHTTP(rec, req)
	return rec
}

// A handler that writes without a header gets the implicit 200 passthrough.
func ancillaryEnvelopeAuto200(t *testing.T, _ string, _ *ancillaryUpstream, _ string, blob []byte) {
	t.Helper()
	body := string(blob)
	rec := ancillaryServeEnvelope(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}, body)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, body, rec.Body.String())
}

// A success status passes through untouched.
func ancillaryEnvelopeCreated(t *testing.T, _ string, _ *ancillaryUpstream, _ string, blob []byte) {
	t.Helper()
	body := string(blob)
	rec := ancillaryServeEnvelope(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(body))
	}, body)
	require.Equal(t, http.StatusCreated, rec.Code)
	require.Equal(t, body, rec.Body.String())
}

// A held error is buffered: Flush must not leak the buffer, and finish
// converts the OpenAI body into the Anthropic error document.
func ancillaryEnvelopeFlushHold(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryHoldBody(q)
	rec := ancillaryServeEnvelope(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
		w.(http.Flusher).Flush()
	}, body)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), `"type":"invalid_request_error"`)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
}

// Flush on a passing-through stream reaches the client writer.
func ancillaryEnvelopeFlushPass(t *testing.T, _ string, _ *ancillaryUpstream, _ string, blob []byte) {
	t.Helper()
	body := string(blob)
	rec := ancillaryServeEnvelope(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
		w.(http.Flusher).Flush()
	}, body)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, body, rec.Body.String())
}

// A second header call after an error status is ignored: the first status
// wins.
func ancillaryEnvelopeDoubleHeader(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryHoldBody(q)
	rec := ancillaryServeEnvelope(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
		w.WriteHeader(http.StatusInternalServerError)
	}, body)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"error"`)
}

// A retryable status converts with x-should-retry: true replayed onto the
// client headers.
func ancillaryEnvelopeHeaderReplay(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryHoldBody(q)
	rec := ancillaryServeEnvelope(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(body))
	}, body)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Equal(t, "true", rec.Header().Get("X-Should-Retry"))
}

// A body already in the anthropic shape is relayed verbatim.
func ancillaryEnvelopePrefixed(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryPrefixedBody(q)
	rec := ancillaryServeEnvelope(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(body))
	}, body)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, body, rec.Body.String())
}

// --- writer unit contracts --------------------------------------------------

// The error writers, the header cutter and the estimator pin their wire
// contracts directly.
func ancillaryUnitWriters(t *testing.T, _ string, _ *ancillaryUpstream, _ string, _ []byte) {
	t.Helper()

	// writeResponsesError: zero status and empty type take the defaults.
	rec := httptest.NewRecorder()
	writeResponsesError(rec, 0, "", "", "boom")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "invalid_request_error")
	require.Contains(t, rec.Body.String(), "boom")

	// unsupportedHeader: under the limit verbatim, over the limit cut to
	// exactly the limit with the ellipsis suffix.
	require.Equal(t, "a,b", unsupportedHeader([]string{"a", "b"}))
	long := make([]string, 0, 128)
	for i := range 120 {
		long = append(long, fmt.Sprintf("field-%02d-aaaaaaaaaa", i))
	}
	got := unsupportedHeader(long)
	require.Len(t, got, 1024)
	require.True(t, strings.HasSuffix(got, ",…"))

	// writeAnthropicBody: non-empty header maps are replayed verbatim.
	hdr := http.Header{"X-Should-Retry": []string{"true"}}
	rec = httptest.NewRecorder()
	writeAnthropicBody(rec, http.StatusServiceUnavailable, hdr, []byte(`{"e":1}`))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, "true", rec.Header().Get("X-Should-Retry"))
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Equal(t, `{"e":1}`, rec.Body.String())

	// writeAnthropicFormat: the conversion error carries the code-prefixed
	// message in the anthropic document.
	rec = httptest.NewRecorder()
	writeAnthropicFormat(rec, http.StatusBadRequest, &apiformat.FormatError{
		Status: http.StatusBadRequest, Type: "invalid_request_error",
		Code: "invalid_json", Message: "request body must be a JSON object",
	})
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "[invalid_json] request body must be a JSON object")
	require.Contains(t, rec.Body.String(), `"type":"error"`)

	// writeAnthropicStatus: the plain invalid_request_error document.
	rec = httptest.NewRecorder()
	writeAnthropicStatus(rec, http.StatusBadRequest, "model is required")
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "model is required")
	require.Contains(t, rec.Body.String(), `"type":"invalid_request_error"`)

	// anthEnvelope.finish: a hold armed with a zero status takes the
	// defensive 400. Through the middleware hold implies a >=400
	// WriteHeader, so the zero arm is reachable only by direct in-package
	// construction; the buffered OpenAI body is still converted.
	rec = httptest.NewRecorder()
	ew := &anthEnvelope{ResponseWriter: rec, hold: true}
	ew.buf.WriteString(`{"error":{"message":"late failure","type":"api_error"}}`)
	ew.finish()
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), "late failure")
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	// estimateMessageTokens: torn JSON counts zero, an empty document counts
	// zero, and the flat estimate is one token per four raw characters.
	require.Equal(t, 0, estimateMessageTokens([]byte(`{"messages":[`)))
	require.Equal(t, 0, estimateMessageTokens([]byte(`{}`)))
	require.Equal(t, 4, estimateMessageTokens([]byte(`{"system":"abcd","messages":"ab","tools":"a"}`)))
}
