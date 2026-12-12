package cli

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/stretchr/testify/require"
)

// paidUnaryReply is the upstream body every relay seed returns; its usage
// block is the only token source the gateway may account.
const paidUnaryReply = `{"id":"uni-1","results":[],"usage":{"prompt_tokens":7,"total_tokens":7}}`

// paidUnaryRoute names one buffered OpenAI-compat unary route, the envelope
// that carries a fuzzed text through its local validation, and the wording
// of its unsupported-provider refusal.
type paidUnaryRoute struct {
	endpoint, model, prefix, suffix string
	unsupported                     string
}

// paidUnaryProbeBodies exercise each route's local validation in the
// arbitrary-body scenario: a shape another route accepts still has to earn
// its own way past this route's rules.
var paidUnaryProbeBodies = [...]string{
	`{"query":"q","input":"i","documents":["a"]}`,
	`{"model":"m","query":"q","input":"i"}`,
	`{"model":"m","query":"q","input":"i","documents":null}`,
	`{"model":"m","query":"q","input":"i","documents":[]}`,
	`{"model":"m","query":"q","input":"i","documents":"a"}`,
	`{"model":"m","query":"q","input":"i","documents":["a"`,
	`{"model":"m","input":7}`,
	`{"model":"m","input":"i","query":"q","documents":[` + strings.Repeat(`"d",`, rerankMaxDocuments) + `"d"]}`,
	`{"model":"m","query":"q","input":[` + strings.Repeat(`"i",`, moderationsMaxInputs) + `"i"]}`,
	`{"model":"m","query":"q","input":["i","j"],"documents":["a","b"]}`,
}

func paidUnaryRoutes() [3]paidUnaryRoute {
	return [3]paidUnaryRoute{
		{"rerank", "rerank-v1-canon", `{"model":"m","query":"`, `","documents":["a"]}`, "is"},
		{"embeddings", "text-embedding-canon", `{"model":"m","input":"`, `"}`, "are"},
		{"moderations", "omni-moderation-canon", `{"model":"m","input":"`, `"}`, "are"},
	}
}

// fuzzSeedPaidUnaryRouteWire pins the three buffered OpenAI-compat unary routes
// (rerank, embeddings, moderations) end to end: only a request that passes
// local validation reaches the upstream, the reply is relayed byte for byte
// with its usage accounted, and every refusal (upstream rate limit, dead or
// truncated upstream, unsupported provider, unwritten durable start,
// uncommitted usage record, unreadable body, missing credential) is answered
// with the gateway's own envelope.
func fuzzSeedPaidUnaryRouteWire(f *fuzzSeedRegistrar) {
	routes := paidUnaryRoutes()
	for route := range routes {
		for mode := range uint8(10) {
			f.Add(uint8(route), mode, []byte("fuzzed request text"))
		}
		for _, probe := range paidUnaryProbeBodies {
			f.Add(uint8(route), uint8(0), []byte(probe))
		}
	}
	f.Fuzz(func(t *testing.T, route, mode uint8, payload []byte) {
		t.Helper()
		fuzzPaidUnaryWire(t, routes[int(route)%len(routes)], mode, payload[:min(len(payload), 4096)])
	})
}

// paidUnaryUpstream is the stub upstream of one scenario: it counts its
// calls, records the last request and answers per the scenario.
type paidUnaryUpstream struct {
	url              string
	mode             uint8
	calls            atomic.Int64
	gotPath, gotBody atomic.Value
}

func newPaidUnaryUpstream(t *testing.T, mode uint8) *paidUnaryUpstream {
	t.Helper()
	up := &paidUnaryUpstream{mode: mode}
	live := httptest.NewServer(http.HandlerFunc(up.serve))
	t.Cleanup(live.Close)
	up.url = live.URL
	return up
}

// serve answers with one upstream behaviour: a rate limit, a body that
// drops midway (more bytes promised than written) or the relay reply.
func (up *paidUnaryUpstream) serve(w http.ResponseWriter, r *http.Request) {
	up.calls.Add(1)
	up.gotPath.Store(r.URL.Path)
	raw, _ := io.ReadAll(r.Body)
	up.gotBody.Store(string(raw))
	switch up.mode % 10 {
	case 2:
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down"}}`))
	case 8:
		w.Header().Set("Content-Length", "512")
		_, _ = w.Write([]byte(`{"id":"trunc`))
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(paidUnaryReply))
	}
}

// paidUnaryRouteInfo is the registry entry of one scenario: the route's own
// model on the OpenAI-compat provider, the unsupported provider, or a dead
// upstream.
func paidUnaryRouteInfo(t *testing.T, route paidUnaryRoute, mode uint8, liveURL string) resolver.ModelInfo {
	t.Helper()
	info := resolver.ModelInfo{ModelName: route.model, Provider: "openai", UpstreamURL: liveURL, UpstreamAPIKey: "up", Enabled: true}
	switch mode % 10 {
	case 3:
		info.Provider = "anthropic"
	case 5:
		info.UpstreamURL = paidUnaryDeadUpstream(t)
	}
	return info
}

// fuzzPaidUnaryWire runs one wire scenario. The arbitrary-body scenario
// sends the fuzzed bytes as the request; every other scenario carries a hex
// transcription of them inside an otherwise valid request.
func fuzzPaidUnaryWire(t *testing.T, route paidUnaryRoute, mode uint8, payload []byte) {
	t.Helper()
	up := newPaidUnaryUpstream(t, mode)
	gw := r105TestGateway(t, paidUnaryRouteInfo(t, route, mode, up.url))
	switch mode % 10 {
	case 6:
		gw.invocations = &fakeInvocationStore{admitErr: errors.New("durable start unwritten")}
	case 9:
		gw.invocations = &fakeInvocationStore{factsErr: errors.New("facts store down")}
	}
	var ev *eventpub.Event
	gw.eventNote = func(e *eventpub.Event) { ev = e }

	// Hex keeps fuzzed bytes inside the JSON string; an empty payload
	// still has to carry a non-empty text past local validation.
	text := hex.EncodeToString(payload[:min(len(payload), 24)])
	if text == "" {
		text = "empty payload"
	}
	rec := postPaidUnary(t, gw, route, mode, payload, text)
	switch mode % 10 {
	case 0:
		fuzzPaidUnaryArbitraryBody(t, rec, route.endpoint, up.calls.Load())
	case 1:
		fuzzPaidUnaryRelay(t, rec, route, ev, up.gotPath, up.gotBody, text)
	default:
		fuzzPaidUnaryRefusal(t, rec, route, mode)
	}
}

// paidUnaryDeadUpstream listens on a private loopback port and drops every
// connection, so a dispatch fails deterministically (a merely closed port
// can be handed to the next listener).
func paidUnaryDeadUpstream(t *testing.T) string {
	t.Helper()
	var listen net.ListenConfig
	listener, err := listen.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return "http://" + listener.Addr().String()
}

// paidUnaryBrokenBody fails on the first read, like a client connection
// dropping midway through a request.
type paidUnaryBrokenBody struct{}

func (paidUnaryBrokenBody) Read([]byte) (int, error) { return 0, errors.New("request body dropped") }
func (paidUnaryBrokenBody) Close() error             { return nil }

// postPaidUnary posts one request through the full route table. Every
// scenario but the arbitrary-body one carries text inside a valid request;
// the unreadable-body scenario fails the read and the unauthenticated
// scenario drops the bearer credential.
func postPaidUnary(t *testing.T, gw *gateway, route paidUnaryRoute, mode uint8, payload []byte, text string) *httptest.ResponseRecorder {
	t.Helper()
	body := string(payload)
	if mode%10 != 0 {
		body = route.prefix + text + route.suffix
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/"+route.endpoint, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if mode%10 == 7 {
		req.Body = paidUnaryBrokenBody{}
	}
	if mode%10 != 4 {
		req.Header.Set("Authorization", "Bearer test-key")
	}
	rec := httptest.NewRecorder()
	router := chi.NewRouter()
	gw.routes(router)
	router.ServeHTTP(rec, req)
	return rec
}

// fuzzPaidUnaryArbitraryBody: only a request that passes local validation
// reaches the upstream, and it then receives the verbatim reply. Anything
// refused never leaves the gateway and gets a typed client-error envelope.
func fuzzPaidUnaryArbitraryBody(t *testing.T, rec *httptest.ResponseRecorder, endpoint string, calls int64) {
	t.Helper()
	if rec.Code == http.StatusOK {
		require.EqualValues(t, 1, calls)
		paidUnaryRelayedBytes(t, rec)
		return
	}
	require.Zero(t, calls, "a refused %s request reached the upstream", endpoint)
	require.GreaterOrEqual(t, rec.Code, http.StatusBadRequest, rec.Body.String())
	require.Less(t, rec.Code, http.StatusInternalServerError, rec.Body.String())
	require.NotEmpty(t, paidUnaryEnvelope(t, rec).Type)
}

// fuzzPaidUnaryRelay: the fuzzed text crosses to the upstream unchanged
// inside the canonical-model body, the reply is relayed byte for byte, and
// the upstream usage block is the accounted token source.
func fuzzPaidUnaryRelay(t *testing.T, rec *httptest.ResponseRecorder, route paidUnaryRoute, ev *eventpub.Event, gotPath, gotBody atomic.Value, text string) {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	paidUnaryRelayedBytes(t, rec)
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	require.Equal(t, "/v1/"+route.endpoint, gotPath.Load())
	body, _ := gotBody.Load().(string)
	require.Contains(t, body, `"model":"`+route.model+`"`)
	require.Contains(t, body, text)
	require.NotNil(t, ev, "a relayed request must complete one event")
	require.Equal(t, route.endpoint, ev.Endpoint)
	require.EqualValues(t, http.StatusOK, ev.StatusCode)
	require.EqualValues(t, 7, ev.TokensIn, "the upstream usage block is the only token source")
	require.Equal(t, "provider", ev.UsageSource)
}

// fuzzPaidUnaryRefusal: every refusal is the gateway's own envelope. An
// upstream rate limit and a dead upstream never surface the upstream's
// wording, as is an upstream that drops midway; an unsupported provider, an
// unwritten durable start, an uncommitted usage record, an unreadable body
// and a missing credential are each refused with their documented status.
func fuzzPaidUnaryRefusal(t *testing.T, rec *httptest.ResponseRecorder, route paidUnaryRoute, mode uint8) {
	t.Helper()
	want := map[uint8]struct {
		status int
		kind   string
	}{
		2: {http.StatusTooManyRequests, "rate_limit_exceeded"},
		3: {http.StatusBadRequest, "invalid_request_error"},
		4: {http.StatusUnauthorized, "authentication_error"},
		5: {http.StatusBadGateway, "api_error"},
		6: {http.StatusServiceUnavailable, "service_unavailable_error"},
		7: {http.StatusBadRequest, "invalid_request_error"},
		8: {http.StatusBadGateway, "api_error"},
		9: {http.StatusInternalServerError, "api_error"},
	}[mode%10]
	envelope := paidUnaryEnvelope(t, rec)
	require.Equal(t, want.status, rec.Code, rec.Body.String())
	require.Equal(t, want.kind, envelope.Type)
	switch mode % 10 {
	case 2:
		require.Equal(t, "upstream request failed", envelope.Message)
	case 3:
		require.Equal(t, fmt.Sprintf("%s %s not supported for this provider", route.endpoint, route.unsupported), envelope.Message)
		require.Equal(t, route.endpoint+"_not_supported_for_provider", envelope.Code)
	case 5:
		require.Equal(t, "upstream request failed", envelope.Message)
	case 6:
		require.Equal(t, "history_unavailable", envelope.Code)
		require.Equal(t, "durable request accounting temporarily unavailable: the paid call was not sent because its start could not be confirmed", envelope.Message)
	case 7:
		require.Equal(t, "request body too large or malformed", envelope.Message)
	case 8:
		require.Equal(t, "failed to read upstream response", envelope.Message)
		require.Equal(t, "false", rec.Header().Get("X-Should-Retry"))
	case 9:
		require.Equal(t, "accounting_commit_failed", envelope.Code)
	}
}

// paidUnaryRelayedBytes asserts the relay is byte for byte the upstream
// reply: JSON equivalence would hide a re-serialization of the wire bytes.
func paidUnaryRelayedBytes(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := strings.TrimSpace(rec.Body.String()); got != paidUnaryReply {
		t.Fatalf("relayed bytes %q, want the upstream reply %q verbatim", got, paidUnaryReply)
	}
}

// paidUnaryEnvelope decodes the OpenAI-style error envelope of a refusal.
func paidUnaryEnvelope(t *testing.T, rec *httptest.ResponseRecorder) struct{ Type, Message, Code string } {
	t.Helper()
	var env struct {
		Error struct{ Type, Message, Code string }
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), rec.Body.String())
	return env.Error
}
