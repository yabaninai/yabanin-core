package cli

// In the loopback JSON requests the fuzz payload rides as ONE quoted JSON
// string, so its bytes cannot select a fixture branch of the upstream.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/reireirei/yabanin/pkg/apiformat"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
	"github.com/stretchr/testify/require"
)

const fuzzAncillaryBodyLimit = 32 << 10

// Upstream fixtures, kept byte-stable because scenarios assert on the exact
// bodies relayed through the route stack. The two error payloads pin the
// native passthrough body and the fixture's fallback rejection.
const (
	ancillaryChatJSON = `{"id":"c1","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
	ancillaryChatSSE  = "data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"he\"},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c1\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n" +
		"data: [DONE]\n\n"
	ancillaryMessageJSON        = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-upstream","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`
	ancillaryCountJSON          = `{"input_tokens":17}`
	ancillaryResponsesJSON      = `{"id":"resp_1","output":[{"type":"message"}],"usage":{"input_tokens":1,"output_tokens":1}}`
	ancillaryAnthropicErrorJSON = `{"type":"error","error":{"type":"api_error","message":"upstream"}}`
	ancillaryFixtureRejectJSON  = `{"type":"error","error":{"type":"api_error","message":"fuzz fixture: unexpected upstream path"}}`
)

var (
	errAncillaryRegistryDown = errors.New("fuzz ancillary: model registry unavailable")
	errAncillaryBodyDown     = errors.New("fuzz ancillary: body read failure")
)

// fuzzAncillaryErrResolver is a modelResolver whose checked resolution
// fails: a registry outage is terminal — the admission path answers 503 and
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
// chosen upstream and its per-model key.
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

// ancillaryRelay is the loopback upstream's latest request, with every
// credential line it presented.
type ancillaryRelay struct {
	path    string
	body    string
	apiKeys []string
}

// ancillaryUpstream is the shared loopback upstream. It keeps a monotonic
// arrival count and the latest relay only: scenarios are synchronous, so a
// count delta against the pre-call value identifies the request made, and a
// fuzz worker's long run cannot accumulate request bodies.
type ancillaryUpstream struct {
	arrivals atomic.Int64
	mu       sync.Mutex
	last     ancillaryRelay
}

func (u *ancillaryUpstream) record(path, body string, apiKeys []string) {
	u.mu.Lock()
	u.last = ancillaryRelay{path: path, body: body, apiKeys: apiKeys}
	u.mu.Unlock()
	u.arrivals.Add(1)
}

func (u *ancillaryUpstream) count() int64 { return u.arrivals.Load() }

func (u *ancillaryUpstream) latest() ancillaryRelay {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.last
}

func ancillaryRelaySince(t *testing.T, up *ancillaryUpstream, before int64) ancillaryRelay {
	t.Helper()
	require.Equal(t, before+1, up.count(), "expected exactly one new upstream relay")
	return up.latest()
}

func ancillaryNoRelaySince(t *testing.T, up *ancillaryUpstream, before int64) {
	t.Helper()
	require.Equal(t, before, up.count(), "expected no new upstream relay")
}

// ancillaryWire is the loopback upstream's dispatch contract.
type ancillaryWire struct {
	Stream    bool `json:"stream"`
	FuzzError bool `json:"yb_fuzz_error"`
	FuzzNoCT  bool `json:"yb_fuzz_noct"`
}

// ancillaryDecodeWire accepts a relay only when it is a JSON object: JSON
// null decodes into a zero ancillaryWire without error, and a zero dispatch
// would be served as a legitimate request.
func ancillaryDecodeWire(raw []byte, wire *ancillaryWire) bool {
	var probe map[string]json.RawMessage
	if json.Unmarshal(raw, &probe) != nil || probe == nil {
		return false
	}
	return json.Unmarshal(raw, wire) == nil
}

func (u *ancillaryUpstream) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		u.record(r.URL.Path, string(raw), r.Header.Values("X-Api-Key"))
		var wire ancillaryWire
		if err != nil || !ancillaryDecodeWire(raw, &wire) {
			ancillaryReject(w) // an unreadable or non-object relay is a fixture contract failure
			return
		}
		ancillaryServeUpstream(w, r.URL.Path, wire)
	})
}

// ancillaryServeUpstream answers the gateway's four relay paths; any other
// path is a fixture contract failure, not an upstream answer.
func ancillaryServeUpstream(w http.ResponseWriter, path string, wire ancillaryWire) {
	switch path {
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
			_, _ = w.Write([]byte(ancillaryAnthropicErrorJSON))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ancillaryMessageJSON))
	case "/v1/responses":
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ancillaryResponsesJSON))
	case "/v1/chat/completions":
		if wire.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(ancillaryChatSSE))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(ancillaryChatJSON))
	default:
		ancillaryReject(w)
	}
}

func ancillaryReject(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(ancillaryFixtureRejectJSON))
}

// ancillaryFault is a request-failure upstream with its own arrival count,
// so a scenario observes the fixture its gateway actually dials.
type ancillaryFault struct {
	url      string
	arrivals atomic.Int64
}

// ancillaryTruncationUpstream declares more body bytes than it sends, so
// the gateway's read of the upstream response always fails.
func ancillaryTruncationUpstream(t *testing.T) *ancillaryFault {
	t.Helper()
	fault := &ancillaryFault{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fault.arrivals.Add(1)
		w.Header().Set("Content-Length", "4096")
		_, _ = w.Write([]byte(`{"partial":`))
	}))
	t.Cleanup(server.Close)
	fault.url = server.URL
	return fault
}

// ancillaryDeadUpstream owns its listener and closes every connection
// without answering: the dial succeeds, the request fails for want of a
// response, and no freed port is left for another process to reuse.
func ancillaryDeadUpstream(t *testing.T) *ancillaryFault {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	fault := &ancillaryFault{url: "http://" + ln.Addr().String()}
	go ancillaryCloseEveryConn(ln, &fault.arrivals)
	return fault
}

func ancillaryCloseEveryConn(ln net.Listener, arrivals *atomic.Int64) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return // the listener closed with the test
		}
		arrivals.Add(1)
		_ = conn.Close()
	}
}

func ancillaryPost(t *testing.T, gw *gateway, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return ancillaryPostCtx(t, gw, t.Context(), path, body, headers)
}

func ancillaryPostCtx(t *testing.T, gw *gateway, ctx context.Context, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+ancillaryClientKey)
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

func ancillaryQuote(payload []byte) string {
	encoded, err := json.Marshal(string(payload)) // a string cannot fail to marshal
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// Canonical request bodies.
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

// fuzzSeedMessagesAncillaryContract drives one ancillaryScenarios entry; unknown
// scenario strings drive the canonical fallback set.
func fuzzSeedMessagesAncillaryContract(f *fuzzSeedRegistrar) {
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
		t.Helper()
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

// Passthrough: admitted, anthropic provider, relayed verbatim with the model
// rewritten to the registry name and the upstream content type preserved.
func ancillaryCountPassthrough(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	ancillaryCountRelay(t, upstreamURL, up, ancillaryCountBody(q), "model-key")
}

// Same relay with an empty per-model key.
func ancillaryCountNoUpstreamKey(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	ancillaryCountRelay(t, upstreamURL, up, ancillaryCountBody(q), "")
}

// The accepted bearer, the gateway's upstream key and the per-model key are
// three different values, so a relay of the caller's token, or of the wrong
// gateway key, cannot satisfy the credential assertion.
const (
	ancillaryGatewayKey = "gateway-key"
	ancillaryClientKey  = "test-key"
)

// ancillaryExpectedKey is the single credential the relay must present: the
// per-model key, or the gateway's upstream key when the model row carries none.
func ancillaryExpectedKey(modelKey string) string {
	if modelKey == "" {
		return ancillaryGatewayKey
	}
	return modelKey
}

func ancillaryCountRelay(t *testing.T, upstreamURL string, up *ancillaryUpstream, body, modelKey string) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	gw.cfg.APIKey = ancillaryGatewayKey // the auth middleware keeps its copy of the accepted bearer
	gw.res = ancillaryAnthropicStub(upstreamURL, modelKey)
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	seedRequireSameBytes(t, ancillaryCountJSON, rec.Body.String(), "count response must relay verbatim")
	require.Empty(t, rec.Result().Header.Get("X-Yabanin-Estimated"))
	require.Equal(t, "application/json", rec.Result().Header.Get("Content-Type"))
	relay := ancillaryRelaySince(t, up, before)
	require.Equal(t, "/v1/messages/count_tokens", relay.path)
	require.Equal(t, []string{ancillaryExpectedKey(modelKey)}, relay.apiKeys, "exactly one credential line is expected")
	ancillaryRequireRewritten(t, body, relay.body)
}

// ancillaryRelayObject decodes a JSON object body; anything else is a
// failure, never a zero value.
func ancillaryRelayObject(t *testing.T, body string) map[string]json.RawMessage {
	t.Helper()
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body), &doc), "the body must decode as a JSON object")
	require.NotNil(t, doc, "the body must be a JSON object, not null")
	return doc
}

// ancillaryRequireRewritten pins the relay of request as relayed: the
// top-level model is the registry name, and no other field is added,
// dropped or changed.
func ancillaryRequireRewritten(t *testing.T, request, relayed string) {
	t.Helper()
	sent := ancillaryRelayObject(t, relayed)
	want := ancillaryRelayObject(t, request)
	require.JSONEq(t, `"claude-upstream"`, string(sent["model"]))
	require.Len(t, sent, len(want), "no request field may be added or dropped")
	for field, value := range want {
		if field == "model" {
			continue
		}
		require.JSONEq(t, string(value), string(sent[field]), "field %s must be relayed unchanged", field)
	}
}

// ancillaryEstimateFraming is the raw-JSON byte count of the estimate
// body's fixed template parts around the quoted payload: system "abcd" is
// 6 bytes, the message object framing is 28, tools [{"name":"a"}] is 14.
const ancillaryEstimateFraming = 6 + 28 + 14

// ancillaryQuarters counts whole four-byte groups of a byte total, rounding
// up — the estimator's flat four-bytes-per-token contract.
func ancillaryQuarters(total int) int {
	groups := 0
	for total > 0 {
		groups++
		total -= 4
	}
	return groups
}

// Estimate: a non-anthropic provider answers the local estimator contract.
// The expectation is derived from the constructed input — the template
// framing plus the quoted payload length, counted in whole groups — never
// from the production parse.
func ancillaryCountEstimate(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryCountEstimateBody(q)
	gw := responsesTestGateway(t, upstreamURL)
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Equal(t, "true", rec.Result().Header.Get("X-Yabanin-Estimated"))
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Equal(t, ancillaryQuarters(ancillaryEstimateFraming+len(q)), out.InputTokens)
	ancillaryNoRelaySince(t, up, before) // the estimate never leaves the process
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

// Malformed upstream URL: pool acquisition fails before any dial. The
// no-relay check observes the default fixture; the ftp origin cannot be
// dialed, so it has no observer.
func ancillaryCountBadURL(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	gw.res = ancillaryAnthropicStub("ftp://127.0.0.1:1/nope", "upstream-key")
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), "failed to initialise upstream client")
	ancillaryNoRelaySince(t, up, before)
}

// Dead upstream: the owned fixture accepts the dial and drops the
// connection without answering, so the request fails for want of a response.
func ancillaryCountDeadUpstream(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	dead := ancillaryDeadUpstream(t)
	gw := responsesTestGateway(t, dead.url)
	gw.res = ancillaryAnthropicStub(dead.url, "upstream-key")
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), "upstream request failed")
	require.Equal(t, int64(1), dead.arrivals.Load(), "exactly one dial reaches the fault fixture")
}

// Truncated upstream body: the read fails mid-body and the client sees the
// explicit 502.
func ancillaryCountTruncated(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	trunc := ancillaryTruncationUpstream(t)
	gw := responsesTestGateway(t, trunc.url)
	gw.res = ancillaryAnthropicStub(trunc.url, "upstream-key")
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), "failed to read upstream response")
	require.Equal(t, int64(1), trunc.arrivals.Load(), "exactly one relay reaches the fault fixture")
}

// Upstream reply without a wire Content-Type (an empty body — Go's server
// sniffs every non-empty body into one): the gateway defaults the client
// type to application/json.
func ancillaryCountNoContentType(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"model":"claude-3-5-sonnet","yb_fuzz_noct":true,"yb_fuzz":%s,"messages":[]}`, q)
	gw := responsesTestGateway(t, upstreamURL)
	gw.res = ancillaryAnthropicStub(upstreamURL, "upstream-key")
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Empty(t, rec.Body.String())
	require.Equal(t, "application/json", rec.Result().Header.Get("Content-Type"))
	relay := ancillaryRelaySince(t, up, before)
	require.Equal(t, "/v1/messages/count_tokens", relay.path)
}

// A body without a model fails before admission.
func ancillaryCountInvalidModel(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"yb_fuzz":%s}`, q)
	gw := responsesTestGateway(t, upstreamURL)
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", body, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), `"type":"invalid_request_error"`)
	ancillaryNoRelaySince(t, up, before)
}

// Admission refuses a malformed task tag before any upstream work.
func ancillaryCountBadTask(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q),
		map[string]string{"X-Yabanin-Task": "bad task!"})
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	ancillaryNoRelaySince(t, up, before)
}

// Registry outage: the terminal 503 rides the error envelope with
// x-should-retry set for the retryable status.
func ancillaryCountResolverError(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	gw.res = fuzzAncillaryErrResolver{}
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Equal(t, "true", rec.Result().Header.Get("X-Should-Retry"))
	ancillaryNoRelaySince(t, up, before)
}

// A failing request-body reader fails the route body read.
func ancillaryCountReadError(t *testing.T, upstreamURL string, up *ancillaryUpstream, _ string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	before := up.count()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages/count_tokens", fuzzAncillaryErrReader{})
	req.Header.Set("Authorization", "Bearer "+ancillaryClientKey)
	rec := httptest.NewRecorder()
	router := chi.NewRouter()
	gw.routes(router)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	ancillaryNoRelaySince(t, up, before)
}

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
	store, ok := gw.invocations.(*fakeInvocationStore)
	require.True(t, ok, "the test gateway must carry the fake invocation store")
	before := up.count()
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
	relay := ancillaryRelaySince(t, up, before)
	require.Equal(t, "/v1/chat/completions", relay.path)
	require.Equal(t, []string{"top_k", "yb_fuzz"},
		ancillaryHeaderNames(t, rec.Result().Header, "X-Yabanin-Dropped"))
	require.Len(t, store.admitted, 1, "one admission expected")
	require.Len(t, store.facts, 1, "one terminal record expected")
	require.NotEmpty(t, store.admitted[0].InvocationID, "the admission must carry an invocation id")
	require.Equal(t, store.admitted[0].InvocationID, store.facts[0].InvocationID)
	require.Equal(t, "cc-sess-1", store.admitted[0].SessionID)
	require.Equal(t, "cc-sess-1", store.facts[0].Fields["session_id"])
	require.Equal(t, "messages", store.facts[0].Fields["endpoint"])
}

// ancillaryHeaderNames returns the names in key's single header line as a
// sorted set: a lookalike token or a second line cannot satisfy a comparison.
func ancillaryHeaderNames(t *testing.T, h http.Header, key string) []string {
	t.Helper()
	values := h.Values(key)
	require.Len(t, values, 1, "exactly one %s header line expected", key)
	names := strings.Split(values[0], ",")
	sort.Strings(names)
	return names
}

// Native: the anthropic body is relayed untranslated with the model
// rewritten to the registry name and the per-model key presented as
// x-api-key.
func ancillaryMessagesNative(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryNativeBody(q, false)
	gw := nativeMessagesGateway(t, upstreamURL)
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/messages", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	seedRequireSameBytes(t, ancillaryMessageJSON, rec.Body.String(), "messages response must relay verbatim")
	relay := ancillaryRelaySince(t, up, before)
	require.Equal(t, "/v1/messages", relay.path)
	require.Equal(t, []string{"upstream-key"}, relay.apiKeys)
	ancillaryRequireRewritten(t, body, relay.body)
}

// Native upstream failure: the upstream anthropic error body is relayed
// through the envelope verbatim (already in the anthropic shape).
func ancillaryMessagesNativeUpstreamError(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryNativeBody(q, true)
	gw := nativeMessagesGateway(t, upstreamURL)
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/messages", body, nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	seedRequireSameBytes(t, ancillaryAnthropicErrorJSON, rec.Body.String(), "upstream error must relay verbatim")
	relay := ancillaryRelaySince(t, up, before)
	require.Equal(t, "/v1/messages", relay.path)
}

// Conversion failure: the translation error is converted into the Anthropic
// error document.
func ancillaryMessagesConversionError(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"max_tokens":1,"yb_fuzz":%s}`, q)
	gw := responsesTestGateway(t, upstreamURL)
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/messages", body, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), `"type":"invalid_request_error"`)
	ancillaryNoRelaySince(t, up, before)
}

// A failing request-body reader fails the route body read.
func ancillaryMessagesReadError(t *testing.T, upstreamURL string, up *ancillaryUpstream, _ string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	before := up.count()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", fuzzAncillaryErrReader{})
	req.Header.Set("Authorization", "Bearer "+ancillaryClientKey)
	rec := httptest.NewRecorder()
	router := chi.NewRouter()
	gw.routes(router)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	ancillaryNoRelaySince(t, up, before)
}

// An invalid claude-code session id must not be adopted: the admission
// carries no session and the durable facts project an empty one.
func ancillaryMessagesBadSessionID(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	store, ok := gw.invocations.(*fakeInvocationStore)
	require.True(t, ok, "the test gateway must carry the fake invocation store")
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/messages", ancillaryMessagesBody(q, false),
		map[string]string{"x-claude-code-session-id": "bad session id!"})
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Len(t, store.admitted, 1, "one admission expected")
	require.Len(t, store.facts, 1, "one terminal record expected")
	require.NotEmpty(t, store.admitted[0].InvocationID, "the admission must carry an invocation id")
	require.Equal(t, store.admitted[0].InvocationID, store.facts[0].InvocationID)
	require.Empty(t, store.admitted[0].SessionID, "the invalid session id must not be admitted")
	sessionID, present := store.facts[0].Fields["session_id"]
	require.True(t, present, "the terminal projection always carries the session_id key")
	require.Empty(t, sessionID, "the invalid session id must not be adopted")
	require.Equal(t, "messages", store.facts[0].Fields["endpoint"])
	ancillaryRelaySince(t, up, before)
}

// Adapted: unknown fields ride the unsupported header, prompt_cache_key
// seeds the session identity, and the answer is Responses-shaped.
func ancillaryResponsesAdapted(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryResponsesBody(q, "adapted")
	gw := responsesTestGateway(t, upstreamURL)
	store, ok := gw.invocations.(*fakeInvocationStore)
	require.True(t, ok, "the test gateway must carry the fake invocation store")
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/responses", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"id":"resp_`)
	require.Equal(t, []string{"zzz_unknown"},
		ancillaryHeaderNames(t, rec.Result().Header, "X-Yabanin-Unsupported"))
	relay := ancillaryRelaySince(t, up, before)
	require.Equal(t, "/v1/chat/completions", relay.path)
	require.Len(t, store.admitted, 1, "one admission expected")
	require.Len(t, store.facts, 1, "one terminal record expected")
	require.NotEmpty(t, store.admitted[0].InvocationID, "the admission must carry an invocation id")
	require.Equal(t, store.admitted[0].InvocationID, store.facts[0].InvocationID)
	require.Equal(t, "sess-cache-1", store.admitted[0].SessionID)
	require.Equal(t, "sess-cache-1", store.facts[0].Fields["session_id"])
	require.Equal(t, "responses", store.facts[0].Fields["endpoint"])
}

// previous_response_id: refused with the stateless-Responses contract.
func ancillaryResponsesPreviousID(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryResponsesBody(q, "previous-id")
	gw := responsesTestGateway(t, upstreamURL)
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/responses", body, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "previous_response_not_supported")
	ancillaryNoRelaySince(t, up, before)
}

// A body without a model fails conversion with the Responses error shape.
func ancillaryResponsesConversionError(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"yb_fuzz":%s}`, q)
	gw := responsesTestGateway(t, upstreamURL)
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/responses", body, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "model is required")
	ancillaryNoRelaySince(t, up, before)
}

// A failing request-body reader fails the route body read.
func ancillaryResponsesReadError(t *testing.T, upstreamURL string, up *ancillaryUpstream, _ string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	before := up.count()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", fuzzAncillaryErrReader{})
	req.Header.Set("Authorization", "Bearer "+ancillaryClientKey)
	rec := httptest.NewRecorder()
	router := chi.NewRouter()
	gw.routes(router)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "request body too large or malformed")
	ancillaryNoRelaySince(t, up, before)
}

// Native: a listed provider with a clean policy rides the passthrough.
func ancillaryResponsesNative(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryResponsesBody(q, "native")
	gw := responsesTestGateway(t, upstreamURL)
	gw.cfg.ResponsesNativeProviders = []string{"openai"}
	gw.res = stubModelResolver{"m": {ModelName: "m", Provider: "openai", UpstreamURL: upstreamURL, Enabled: true}}
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/responses", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	seedRequireSameBytes(t, ancillaryResponsesJSON, rec.Body.String(), "responses response must relay verbatim")
	relay := ancillaryRelaySince(t, up, before)
	require.Equal(t, "/v1/responses", relay.path)
}

// Native with a deny policy: the request must fall back to translation.
func ancillaryResponsesNativeDeny(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryResponsesBody(q, "native")
	gw := responsesTestGateway(t, upstreamURL)
	gw.cfg.ResponsesNativeProviders = []string{"openai"}
	gw.res = stubModelResolver{"m": {ModelName: "m", Provider: "openai", UpstreamURL: upstreamURL, Enabled: true}}
	gw.toolPolicies = toolpolicy.NewEngine(&memLoader{policies: []toolpolicy.Policy{denyTool("shell")}}, time.Minute)
	before := up.count()
	rec := ancillaryPost(t, gw, "/v1/responses", body, map[string]string{"X-Org-Id": "org-1"})
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	relay := ancillaryRelaySince(t, up, before)
	require.Equal(t, "/v1/chat/completions", relay.path)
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

// ancillaryServeEnvelope runs the real error envelope around a synthetic
// downstream handler.
func ancillaryServeEnvelope(t *testing.T, rec http.ResponseWriter, next http.HandlerFunc, body string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(body))
	anthropicErrorEnvelope(next).ServeHTTP(rec, req)
}

// ancillaryFlushSpy snapshots the writer body at every forwarded Flush, so
// a held error leaking buffered bytes through a Flush is visible before
// finish converts them.
type ancillaryFlushSpy struct {
	*httptest.ResponseRecorder
	flushes []string
}

func (s *ancillaryFlushSpy) Flush() {
	s.flushes = append(s.flushes, s.Body.String())
	s.ResponseRecorder.Flush()
}

// A handler that writes without a header gets the implicit 200 passthrough.
func ancillaryEnvelopeAuto200(t *testing.T, _ string, _ *ancillaryUpstream, _ string, blob []byte) {
	t.Helper()
	body := string(blob)
	rec := httptest.NewRecorder()
	ancillaryServeEnvelope(t, rec, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}, body)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, body, rec.Body.String())
}

// A success status passes through untouched.
func ancillaryEnvelopeCreated(t *testing.T, _ string, _ *ancillaryUpstream, _ string, blob []byte) {
	t.Helper()
	body := string(blob)
	rec := httptest.NewRecorder()
	ancillaryServeEnvelope(t, rec, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(body))
	}, body)
	require.Equal(t, http.StatusCreated, rec.Code)
	require.Equal(t, body, rec.Body.String())
}

// ancillaryConvertedError is the Anthropic error document a held 400
// converts to: the message is relayed and the type is remapped.
func ancillaryConvertedError(encodedMessage string) string {
	return `{"type":"error","error":{"type":"invalid_request_error","message":` + encodedMessage + `}}`
}

// A held error is buffered: no Flush may reach the underlying writer before
// finish converts the OpenAI body into the Anthropic error document.
func ancillaryEnvelopeFlushHold(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryHoldBody(q)
	spy := &ancillaryFlushSpy{ResponseRecorder: httptest.NewRecorder()}
	var rawBytesDuringHold int
	ancillaryServeEnvelope(t, spy, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
		w.(http.Flusher).Flush()
		rawBytesDuringHold = spy.Body.Len()
	}, body)
	require.Zero(t, rawBytesDuringHold, "no raw byte may reach the underlying writer while the error is held")
	require.Equal(t, http.StatusBadRequest, spy.Code)
	require.Contains(t, spy.Body.String(), `"type":"error"`)
	require.Contains(t, spy.Body.String(), `"type":"invalid_request_error"`)
	require.Equal(t, "application/json", spy.Result().Header.Get("Content-Type"))
	require.False(t, spy.Flushed, "a held error must not flush to the client")
	require.Empty(t, spy.flushes, "no flush may reach the underlying writer during hold")
	require.Equal(t, ancillaryConvertedError(q), spy.Body.String(), "exactly one complete converted document is written")
}

// Flush on a passing-through stream reaches the client writer.
func ancillaryEnvelopeFlushPass(t *testing.T, _ string, _ *ancillaryUpstream, _ string, blob []byte) {
	t.Helper()
	body := string(blob)
	spy := &ancillaryFlushSpy{ResponseRecorder: httptest.NewRecorder()}
	ancillaryServeEnvelope(t, spy, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
		w.(http.Flusher).Flush()
	}, body)
	require.Equal(t, http.StatusOK, spy.Code)
	require.Equal(t, body, spy.Body.String())
	require.True(t, spy.Flushed, "a passing stream must flush the client writer")
	require.Equal(t, []string{body}, spy.flushes, "the flush must carry the written body to the underlying writer")
}

// A second header call after an error status is ignored: the first status
// wins.
func ancillaryEnvelopeDoubleHeader(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryHoldBody(q)
	rec := httptest.NewRecorder()
	ancillaryServeEnvelope(t, rec, func(w http.ResponseWriter, _ *http.Request) {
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
	rec := httptest.NewRecorder()
	ancillaryServeEnvelope(t, rec, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(body))
	}, body)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Equal(t, "true", rec.Result().Header.Get("X-Should-Retry"))
}

// A body already in the anthropic shape is relayed verbatim.
func ancillaryEnvelopePrefixed(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryPrefixedBody(q)
	rec := httptest.NewRecorder()
	ancillaryServeEnvelope(t, rec, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(body))
	}, body)
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, body, rec.Body.String())
}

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
	// zero, and the flat estimate is one token per four raw bytes; 4 and 5
	// pin the round-up boundary.
	require.Equal(t, 0, estimateMessageTokens([]byte(`{"messages":[`)))
	require.Equal(t, 0, estimateMessageTokens([]byte(`{}`)))
	require.Equal(t, 4, estimateMessageTokens([]byte(`{"system":"abcd","messages":"ab","tools":"a"}`)))
	require.Equal(t, 1, estimateMessageTokens([]byte(`{"system":"ab"}`)))
	require.Equal(t, 2, estimateMessageTokens([]byte(`{"system":"abc"}`)))
}
