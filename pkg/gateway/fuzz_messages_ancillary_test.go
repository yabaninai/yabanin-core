package cli

// Bounded fuzz-seed contract over the messages ancillary surface
// (pkg/gateway/messages_count.go, messages_endpoint.go,
// responses_endpoint.go): named seeds drive the real handlers and route
// stack (auth middleware, admission, the anthropic error envelope) against
// loopback-only upstreams and assert the observable wire facts — statuses,
// Anthropic error shapes, the estimated / dropped / unsupported headers,
// the upstream credential choice, flush effects, session facts persisted
// through the gateway's invocation store, and the error-envelope state
// machine. Writer-level seeds pin contracts directly where the route stack
// cannot reach them (nil pool, zero-status envelope hold, writer outputs).
// No network beyond loopback dial-outs.
//
// Determinism: the fuzzed payload is embedded as ONE quoted JSON string
// into canonically rebuilt request bodies, and the loopback upstream
// dispatches on parsed JSON fields (never on raw substrings), so every
// execution — seed or fuzzer-mutated — follows the same control flow and
// every assertion runs. Scenarios are named functions dispatched through
// the ancillaryScenarios registry; an unknown or mutated scenario string
// drives the canonical fallback set.
//
// The ct-close-error seed observes the count passthrough's deferred
// resp.Body.Close failure: a loopback TLS upstream answering
// 101 Switching Protocols and then resetting its socket leaves net/http's
// protocol-switch body wrapping a tls.Conn whose close-notify write can
// fail. Its certificate is trusted through a deterministic fallback root
// installed once per process; certificate verification itself stays on.

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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

// ancillaryRelay is one request the loopback upstream observed, with the
// credential it presented.
type ancillaryRelay struct {
	path   string
	body   string
	apiKey string
}

// ancillaryUpstream is the shared loopback upstream recording every relayed
// request.
type ancillaryUpstream struct {
	mu     sync.Mutex
	relays []ancillaryRelay
}

func (u *ancillaryUpstream) record(path, body, apiKey string) {
	u.mu.Lock()
	u.relays = append(u.relays, ancillaryRelay{path: path, body: body, apiKey: apiKey})
	u.mu.Unlock()
}

func (u *ancillaryUpstream) relayed() []ancillaryRelay {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]ancillaryRelay, len(u.relays))
	copy(out, u.relays)
	return out
}

// ancillaryRelayAt asserts exactly one new upstream call and returns it.
func ancillaryRelayAt(t *testing.T, up *ancillaryUpstream, before int) ancillaryRelay {
	t.Helper()
	relays := up.relayed()
	require.Len(t, relays, before+1, "expected exactly one new upstream relay")
	return relays[before]
}

// ancillaryNoRelay asserts that no new upstream call arrived.
func ancillaryNoRelay(t *testing.T, up *ancillaryUpstream, before int) {
	t.Helper()
	require.Len(t, up.relayed(), before, "expected no new upstream relay")
}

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
		u.record(r.URL.Path, string(raw), r.Header.Get("X-Api-Key"))
		var wire ancillaryWire
		_ = json.Unmarshal(raw, &wire)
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
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(ancillaryFixtureRejectJSON))
	}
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

// ancillaryDeadUpstream owns a listener and closes it: dialing the freed
// port refuses without assuming any fixed port is unused.
func ancillaryDeadUpstream(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return "http://" + addr
}

var (
	ancillaryCloseCertOnce sync.Once
	ancillaryCloseCertVal  tls.Certificate
	ancillaryCloseCertErr  error
)

// ancillaryCloseCert returns the deterministic certificate of the
// protocol-switch upstream. The root is installed exactly once per
// process: a second x509.SetFallbackRoots call is a hard error, and fuzz
// replays re-enter this seed.
func ancillaryCloseCert(t *testing.T) tls.Certificate {
	t.Helper()
	ancillaryCloseCertOnce.Do(func() {
		ancillaryCloseCertVal, ancillaryCloseCertErr = ancillaryBuildCloseCert()
	})
	require.NoError(t, ancillaryCloseCertErr)
	return ancillaryCloseCertVal
}

// ancillaryCloseKeySeed fixes the upstream's private key; ed25519
// signatures are deterministic, so the certificate DER is stable across
// processes.
var ancillaryCloseKeySeed = [ed25519.SeedSize]byte{
	9, 11, 13, 15, 17, 19, 21, 23, 25, 27, 29, 31,
	33, 35, 37, 39, 41, 43, 45, 47, 49, 51, 53, 55,
	57, 59, 61, 63, 65, 67, 69, 71,
}

func ancillaryBuildCloseCert() (tls.Certificate, error) {
	priv := ed25519.NewKeyFromSeed(ancillaryCloseKeySeed[:])
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1), // nil would randomise the DER
		Subject:               pkix.Name{CommonName: "fuzz-ancillary-close"},
		NotBefore:             time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:              time.Date(2035, 1, 1, 0, 0, 0, 0, time.UTC),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.ParseIP("::1")},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, priv.Public(), priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, err
	}
	ancillaryInstallFallbackRoots(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: leaf}, nil
}

// ancillaryInstallFallbackRoots trusts the leaf for default verification.
// GODEBUG must read x509usefallbackroots=1 at SetFallbackRoots time — the
// captured flag is sticky afterwards — so the variable is restored after
// the call, and the once makes the single allowed call.
func ancillaryInstallFallbackRoots(leaf *x509.Certificate) {
	prev := os.Getenv("GODEBUG")
	os.Setenv("GODEBUG", ancillaryWithGodebugFlag(prev))
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	x509.SetFallbackRoots(pool)
	os.Setenv("GODEBUG", prev)
}

// ancillaryWithGodebugFlag appends the fallback-roots flag unless present.
func ancillaryWithGodebugFlag(prev string) string {
	const flag = "x509usefallbackroots=1"
	for _, part := range strings.Split(prev, ",") {
		if part == flag {
			return prev
		}
	}
	if strings.TrimSpace(prev) == "" {
		return flag
	}
	return prev + "," + flag
}

// ancillarySwitchUpstream is the loopback TLS upstream answering every
// request with 101 Switching Protocols and then aborting its socket.
func ancillarySwitchUpstream(t *testing.T, cert tls.Certificate) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go ancillarySwitchAccept(tls.NewListener(ln, &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"}, // the dialer offers h2; keep HTTP/1.1
	}))
	return "https://" + ln.Addr().String()
}

func ancillarySwitchAccept(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return // the listener closed with the test
		}
		go ancillarySwitchConn(conn)
	}
}

const ancillarySwitchReply = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: review\r\n\r\n"

// ancillarySwitchConn serves one connection: complete the handshake, read
// the request, answer 101 Switching Protocols, then hard-reset the raw TCP
// socket without a close-notify alert. The client's protocol-switch body
// read therefore fails with a connection error, and the deferred
// resp.Body.Close fails writing its own close-notify to the reset socket.
func ancillarySwitchConn(conn net.Conn) {
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		_ = conn.Close()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = tlsConn.Close()
		return
	}
	req, err := http.ReadRequest(bufio.NewReader(tlsConn))
	if err != nil {
		_ = tlsConn.Close()
		return
	}
	_, _ = io.Copy(io.Discard, req.Body)
	if _, err := io.WriteString(tlsConn, ancillarySwitchReply); err != nil {
		_ = tlsConn.Close()
		return
	}
	// Settle delay: the 101 headers must be consumed and the body read
	// parked before the reset, so the RST cannot race the delivery.
	time.Sleep(100 * time.Millisecond)
	if tcp, ok := tlsConn.NetConn().(*net.TCPConn); ok {
		_ = tcp.SetLinger(0) // Close sends RST instead of FIN
	}
	_ = tlsConn.NetConn().Close() // raw close: no TLS close-notify
}

// ancillaryLogSpy records the gateway logger's upstream-close failures: the
// route stack installs no context logger, so gw.log is the sink.
type ancillaryLogSpy struct {
	mu       sync.Mutex
	closings []error
}

func (h *ancillaryLogSpy) Enabled(context.Context, slog.Level) bool { return true }

func (h *ancillaryLogSpy) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "close upstream body" {
		return nil
	}
	h.mu.Lock()
	h.closings = append(h.closings, ancillaryErrorAttr(r))
	h.mu.Unlock()
	return nil
}

func (h *ancillaryLogSpy) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *ancillaryLogSpy) WithGroup(string) slog.Handler      { return h }

func (h *ancillaryLogSpy) closeFailures() []error {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]error, len(h.closings))
	copy(out, h.closings)
	return out
}

// ancillaryErrorAttr extracts the record's error attribute.
func ancillaryErrorAttr(r slog.Record) error {
	var found error
	r.Attrs(func(a slog.Attr) bool {
		if err, ok := a.Value.Any().(error); ok && a.Key == "error" {
			found = err
			return false
		}
		return true
	})
	return found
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

// ancillaryQuote embeds the fuzzed payload as one JSON string value.
func ancillaryQuote(payload []byte) string {
	encoded, err := json.Marshal(string(payload)) // a string cannot fail to marshal
	if err != nil {
		panic(err)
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
	f.Add("ct-close-error", []byte(`{"model":"claude-3-5-sonnet"}`))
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
	"ct-close-error":            ancillaryCountCloseError,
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
// The credential reaches the upstream: the per-model key when set, the
// gateway key otherwise.
func ancillaryCountPassthrough(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	ancillaryCountRelay(t, upstreamURL, up, ancillaryCountBody(q), "upstream-key")
}

// Same relay with an empty per-model key: the gateway key is used instead.
func ancillaryCountNoUpstreamKey(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	ancillaryCountRelay(t, upstreamURL, up, ancillaryCountBody(q), "")
}

// ancillaryExpectedKey is the credential the relay must present: the
// per-model key, or the gateway key when the model row carries none.
func ancillaryExpectedKey(apiKey string) string {
	if apiKey == "" {
		return "test-key"
	}
	return apiKey
}

func ancillaryCountRelay(t *testing.T, upstreamURL string, up *ancillaryUpstream, body, apiKey string) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	gw.res = ancillaryAnthropicStub(upstreamURL, apiKey)
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Equal(t, ancillaryCountJSON, rec.Body.String())
	require.Empty(t, rec.Result().Header.Get("X-Yabanin-Estimated"))
	require.Equal(t, "application/json", rec.Result().Header.Get("Content-Type"))
	relay := ancillaryRelayAt(t, up, before)
	require.Equal(t, "/v1/messages/count_tokens", relay.path)
	require.Equal(t, ancillaryExpectedKey(apiKey), relay.apiKey)
	require.Contains(t, relay.body, `"model":"claude-upstream"`)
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
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Equal(t, "true", rec.Result().Header.Get("X-Yabanin-Estimated"))
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Equal(t, ancillaryQuarters(ancillaryEstimateFraming+len(q)), out.InputTokens)
	ancillaryNoRelay(t, up, before) // the estimate never leaves the process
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

// Malformed upstream URL: pool acquisition fails before any dial.
func ancillaryCountBadURL(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	gw.res = ancillaryAnthropicStub("ftp://127.0.0.1:1/nope", "upstream-key")
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), "failed to initialise upstream client")
	ancillaryNoRelay(t, up, before)
}

// Dead upstream: the dial to an owned freed port refuses at request time.
func ancillaryCountDeadUpstream(t *testing.T, _ string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	dead := ancillaryDeadUpstream(t)
	gw := responsesTestGateway(t, dead)
	gw.res = ancillaryAnthropicStub(dead, "upstream-key")
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), "upstream request failed")
	ancillaryNoRelay(t, up, before)
}

// Truncated upstream body: the read fails mid-body — the same body-read
// failure class the protocol-switch reset produces, without the close
// error.
func ancillaryCountTruncated(t *testing.T, _ string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	trunc := ancillaryTruncationUpstream(t)
	t.Cleanup(trunc.Close)
	gw := responsesTestGateway(t, trunc.URL)
	gw.res = ancillaryAnthropicStub(trunc.URL, "upstream-key")
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), "failed to read upstream response")
	ancillaryNoRelay(t, up, before)
}

// Protocol-switch close failure: the loopback TLS upstream answers 101
// Switching Protocols and resets its socket; the read fails with the
// body-read class, the deferred resp.Body.Close fails its close-notify
// write and is logged exactly once, and the client sees the explicit 502.
func ancillaryCountCloseError(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	cert := ancillaryCloseCert(t)
	switchURL := ancillarySwitchUpstream(t, cert)
	gw := responsesTestGateway(t, switchURL)
	gw.res = ancillaryAnthropicStub(switchURL, "upstream-key")
	spy := &ancillaryLogSpy{}
	gw.log = slog.New(spy)
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), "failed to read upstream response")
	closings := spy.closeFailures()
	require.Len(t, closings, 1, "exactly one upstream close failure expected")
	require.Error(t, closings[0])
	require.Contains(t, closings[0].Error(), "closeNotify")
}

// Upstream reply without a wire Content-Type (an empty body — Go's server
// sniffs every non-empty body into one): the gateway defaults the client
// type to application/json.
func ancillaryCountNoContentType(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"model":"claude-3-5-sonnet","yb_fuzz_noct":true,"yb_fuzz":%s,"messages":[]}`, q)
	gw := responsesTestGateway(t, upstreamURL)
	gw.res = ancillaryAnthropicStub(upstreamURL, "upstream-key")
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Empty(t, rec.Body.String())
	require.Equal(t, "application/json", rec.Result().Header.Get("Content-Type"))
	relay := ancillaryRelayAt(t, up, before)
	require.Equal(t, "/v1/messages/count_tokens", relay.path)
}

// A body without a model fails before admission.
func ancillaryCountInvalidModel(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"yb_fuzz":%s}`, q)
	gw := responsesTestGateway(t, upstreamURL)
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", body, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), `"type":"invalid_request_error"`)
	ancillaryNoRelay(t, up, before)
}

// Admission refuses a malformed task tag before any upstream work.
func ancillaryCountBadTask(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q),
		map[string]string{"X-Yabanin-Task": "bad task!"})
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	ancillaryNoRelay(t, up, before)
}

// Registry outage: the terminal 503 rides the error envelope with
// x-should-retry set for the retryable status.
func ancillaryCountResolverError(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	gw.res = fuzzAncillaryErrResolver{}
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(q), nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Equal(t, "true", rec.Result().Header.Get("X-Should-Retry"))
	ancillaryNoRelay(t, up, before)
}

// A failing request-body reader fails the route body read.
func ancillaryCountReadError(t *testing.T, upstreamURL string, up *ancillaryUpstream, _ string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	before := len(up.relayed())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages/count_tokens", fuzzAncillaryErrReader{})
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	router := chi.NewRouter()
	gw.routes(router)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	ancillaryNoRelay(t, up, before)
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
	before := len(up.relayed())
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
	relay := ancillaryRelayAt(t, up, before)
	require.Equal(t, "/v1/chat/completions", relay.path)
	dropped := rec.Result().Header.Get("X-Yabanin-Dropped")
	require.Contains(t, dropped, "top_k")
	require.Contains(t, dropped, "yb_fuzz")
	require.Len(t, store.admitted, 1, "one admission expected")
	require.Len(t, store.facts, 1, "one terminal record expected")
	require.Equal(t, store.admitted[0].InvocationID, store.facts[0].InvocationID)
	require.Equal(t, "cc-sess-1", store.facts[0].Fields["session_id"])
}

// Native: the anthropic body is relayed untranslated with the model
// rewritten to the registry name and the per-model key presented as
// x-api-key.
func ancillaryMessagesNative(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryNativeBody(q, false)
	gw := nativeMessagesGateway(t, upstreamURL)
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Equal(t, ancillaryMessageJSON, rec.Body.String())
	relay := ancillaryRelayAt(t, up, before)
	require.Equal(t, "/v1/messages", relay.path)
	require.Equal(t, "upstream-key", relay.apiKey)
	require.Contains(t, relay.body, `"model":"claude-upstream"`)
}

// Native upstream failure: the upstream anthropic error body is relayed
// through the envelope verbatim (already in the anthropic shape).
func ancillaryMessagesNativeUpstreamError(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryNativeBody(q, true)
	gw := nativeMessagesGateway(t, upstreamURL)
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages", body, nil)
	require.Equal(t, http.StatusBadGateway, rec.Code, "body %s", rec.Body.String())
	require.Equal(t, ancillaryAnthropicErrorJSON, rec.Body.String())
	relay := ancillaryRelayAt(t, up, before)
	require.Equal(t, "/v1/messages", relay.path)
}

// Conversion failure: the translation error is converted into the Anthropic
// error document.
func ancillaryMessagesConversionError(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"max_tokens":1,"yb_fuzz":%s}`, q)
	gw := responsesTestGateway(t, upstreamURL)
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages", body, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	require.Contains(t, rec.Body.String(), `"type":"invalid_request_error"`)
	ancillaryNoRelay(t, up, before)
}

// A failing request-body reader fails the route body read.
func ancillaryMessagesReadError(t *testing.T, upstreamURL string, up *ancillaryUpstream, _ string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	before := len(up.relayed())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", fuzzAncillaryErrReader{})
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	router := chi.NewRouter()
	gw.routes(router)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `"type":"error"`)
	ancillaryNoRelay(t, up, before)
}

// An invalid claude-code session id must not be adopted: no header is set
// and the durable facts carry no session.
func ancillaryMessagesBadSessionID(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	store, ok := gw.invocations.(*fakeInvocationStore)
	require.True(t, ok, "the test gateway must carry the fake invocation store")
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/messages", ancillaryMessagesBody(q, false),
		map[string]string{"x-claude-code-session-id": "bad session id!"})
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Len(t, store.admitted, 1, "one admission expected")
	require.Len(t, store.facts, 1, "one terminal record expected")
	require.Equal(t, store.admitted[0].InvocationID, store.facts[0].InvocationID)
	require.Empty(t, store.facts[0].Fields["session_id"], "the invalid session id must not be adopted")
	require.NotEqual(t, "bad session id!", store.admitted[0].SessionID)
	ancillaryRelayAt(t, up, before)
}

// Adapted: unknown fields ride the unsupported header, prompt_cache_key
// seeds the session identity, and the answer is Responses-shaped.
func ancillaryResponsesAdapted(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryResponsesBody(q, "adapted")
	gw := responsesTestGateway(t, upstreamURL)
	store, ok := gw.invocations.(*fakeInvocationStore)
	require.True(t, ok, "the test gateway must carry the fake invocation store")
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/responses", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), `"id":"resp_`)
	require.Contains(t, rec.Result().Header.Get("X-Yabanin-Unsupported"), "zzz_unknown")
	relay := ancillaryRelayAt(t, up, before)
	require.Equal(t, "/v1/chat/completions", relay.path)
	require.Len(t, store.admitted, 1, "one admission expected")
	require.Len(t, store.facts, 1, "one terminal record expected")
	require.Equal(t, store.admitted[0].InvocationID, store.facts[0].InvocationID)
	require.Equal(t, "sess-cache-1", store.facts[0].Fields["session_id"])
}

// previous_response_id: refused with the stateless-Responses contract.
func ancillaryResponsesPreviousID(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryResponsesBody(q, "previous-id")
	gw := responsesTestGateway(t, upstreamURL)
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/responses", body, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "previous_response_not_supported")
	ancillaryNoRelay(t, up, before)
}

// A body without a model fails conversion with the Responses error shape.
func ancillaryResponsesConversionError(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"yb_fuzz":%s}`, q)
	gw := responsesTestGateway(t, upstreamURL)
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/responses", body, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, "body %s", rec.Body.String())
	require.Contains(t, rec.Body.String(), "model is required")
	ancillaryNoRelay(t, up, before)
}

// A failing request-body reader fails the route body read.
func ancillaryResponsesReadError(t *testing.T, upstreamURL string, up *ancillaryUpstream, _ string, _ []byte) {
	t.Helper()
	gw := responsesTestGateway(t, upstreamURL)
	before := len(up.relayed())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", fuzzAncillaryErrReader{})
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	router := chi.NewRouter()
	gw.routes(router)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "request body too large or malformed")
	ancillaryNoRelay(t, up, before)
}

// Native: a listed provider with a clean policy rides the passthrough.
func ancillaryResponsesNative(t *testing.T, upstreamURL string, up *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryResponsesBody(q, "native")
	gw := responsesTestGateway(t, upstreamURL)
	gw.cfg.ResponsesNativeProviders = []string{"openai"}
	gw.res = stubModelResolver{"m": {ModelName: "m", Provider: "openai", UpstreamURL: upstreamURL, Enabled: true}}
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/responses", body, nil)
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.Equal(t, ancillaryResponsesJSON, rec.Body.String())
	relay := ancillaryRelayAt(t, up, before)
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
	before := len(up.relayed())
	rec := ancillaryPost(t, gw, "/v1/responses", body, map[string]string{"X-Org-Id": "org-1"})
	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	relay := ancillaryRelayAt(t, up, before)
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

// ancillaryServeEnvelope drives the real error envelope with a synthetic
// downstream handler to pin the envelope state machine. rec accepts any
// ResponseRecorder-compatible writer, including the flush spy.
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

// A held error is buffered: no Flush may reach the underlying writer before
// finish converts the OpenAI body into the Anthropic error document.
func ancillaryEnvelopeFlushHold(t *testing.T, _ string, _ *ancillaryUpstream, q string, _ []byte) {
	t.Helper()
	body := ancillaryHoldBody(q)
	spy := &ancillaryFlushSpy{ResponseRecorder: httptest.NewRecorder()}
	ancillaryServeEnvelope(t, spy, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
		w.(http.Flusher).Flush()
	}, body)
	require.Equal(t, http.StatusBadRequest, spy.Code)
	require.Contains(t, spy.Body.String(), `"type":"error"`)
	require.Contains(t, spy.Body.String(), `"type":"invalid_request_error"`)
	require.Equal(t, "application/json", spy.Result().Header.Get("Content-Type"))
	require.False(t, spy.Flushed, "a held error must not flush to the client")
	require.Empty(t, spy.flushes, "no flush may reach the underlying writer during hold")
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
	require.NotEmpty(t, spy.flushes, "the flush must reach the underlying writer")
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
