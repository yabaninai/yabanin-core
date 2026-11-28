package cli

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/resolver"
)

// FuzzSmallResiduals pins residual gateway behaviors hermetically: the
// cache route fingerprint contract, the exactly-once idle watchdog, the
// /v1/models registry failure envelope, byte-accurate RawMessage
// preservation under the reasoning_effort and stream_options patches, and
// the two stream-usage fail-open contracts. Every selector folds into one
// of the nine scenarios below, so no input passes without an assertion.
func FuzzSmallResiduals(f *testing.F) {
	for sel := byte(0); sel <= 8; sel++ {
		f.Add(sel, []byte("frozen-seed"))
	}
	f.Fuzz(func(t *testing.T, sel byte, body []byte) {
		switch sel % 9 {
		case 0:
			fuzzSmallResidualsUpstreamFP(t)
		case 1:
			fuzzSmallResidualsIdleWatchdog(t)
		case 2:
			fuzzSmallResidualsRegistryMidQueryFailure(t)
		case 3:
			fuzzSmallResidualsEffortRawPreservation(t, sel, body)
		case 4, 5, 6:
			fuzzSmallResidualsStreamUsageRawPreservation(t, sel, body)
		case 7:
			fuzzSmallResidualsAddArmFailOpen(t, body)
		case 8:
			fuzzSmallResidualsRootArmFailOpen(t, body)
		}
	})
}

// fuzzSmallResidualsBadByte returns a lone continuation byte: invalid UTF-8
// in the fixtures' position (directly after the ASCII "x", with no start
// byte before it), varied by sel so fuzzed inputs keep the arms
// deterministic.
func fuzzSmallResidualsBadByte(sel byte) byte { return 0x80 + (sel % 0x20) }

// fuzzSmallResidualsModel collapses arbitrary fuzz input into a bounded
// ASCII model name for the JSON templates below.
func fuzzSmallResidualsModel(body []byte) string {
	const allowed = "abcdefghijklmnopqrstuvwxyz0123456789"
	var b []byte
	for _, c := range body {
		if len(b) >= 8 {
			break
		}
		if strings.IndexByte(allowed, c) >= 0 {
			b = append(b, c)
		}
	}
	if len(b) == 0 {
		return "m"
	}
	return string(b)
}

// fuzzSmallResidualsWantRaw asserts that the decoded JSON value at path
// equals want exactly (both nil, or the same raw bytes), so a value that
// moved to another field or changed encoding fails.
func fuzzSmallResidualsWantRaw(t *testing.T, path string, got, want []byte) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Fatalf("%s = %s, want %s", path, got, want)
	}
}

// fuzzSmallResidualsUpstreamFP pins the cache route fingerprint contract
// (cache_upstream.go): SHA-256 over provider, a newline and the literal
// effective base URL, first 16 bytes, "u1:"-prefixed. A re-pointed endpoint
// or a provider-bound base URL changes the route identity, so warm cache
// entries degrade to self-healing misses. The expected values are fixed
// vectors computed independently of the production digest helper.
func fuzzSmallResidualsUpstreamFP(t *testing.T) {
	t.Helper()
	gw := &gateway{cfg: config.Gateway{
		Provider:         "https://provider.example.com/v1",
		ZAICodingBaseURL: "https://zai.example.com",
	}}
	mi := resolver.ModelInfo{Provider: "openai-compat", UpstreamURL: "https://up1.example.com/v1"}
	if got := gw.cacheUpstreamFP(mi); got != "u1:25978a5a7e7ea1d2524f8aea4e4020e2" {
		t.Fatalf("cacheUpstreamFP = %q, want independent vector u1:25978a5a7e7ea1d2524f8aea4e4020e2", got)
	}
	repointed := mi
	repointed.UpstreamURL = "https://up2.example.com/v1"
	if got := gw.cacheUpstreamFP(repointed); got != "u1:b03f58f79ed9c2752298f49de115e094" {
		t.Fatalf("cacheUpstreamFP(re-pointed) = %q, want independent vector u1:b03f58f79ed9c2752298f49de115e094", got)
	}
	// zai-coding is provider-bound: the effective URL is the configured
	// Coding Plan base URL, not the model row's upstream.
	zai := resolver.ModelInfo{Provider: "zai-coding"}
	if got := gw.cacheUpstreamFP(zai); got != "u1:7b8c7a6a72a100ee5a9172f54fc8faf0" {
		t.Fatalf("cacheUpstreamFP(zai-coding) = %q, want independent vector u1:7b8c7a6a72a100ee5a9172f54fc8faf0", got)
	}
}

// fuzzSmallResidualsIdleWatchdog pins the exactly-once contract of the
// idle watchdog (stream_idle.go) across a Timer.Reset re-arm of an
// already-fired timer (the Go timer contract that re-arms the callback):
// the CAS guard must keep onIdle to a single run. synctest makes the
// second expiry deterministic — virtual time advances past the re-armed
// deadline and quiescence is awaited before counting.
func fuzzSmallResidualsIdleWatchdog(t *testing.T) {
	t.Helper()
	var runs atomic.Int32
	synctest.Test(t, func(t *testing.T) {
		// fired lives inside the bubble: blocking on a channel created
		// outside it would not be a durable block, so the fake clock
		// could never advance.
		fired := make(chan struct{}, 4)
		ir := newIdleReader(strings.NewReader("x"), time.Hour, func() {
			runs.Add(1)
			fired <- struct{}{}
		})
		defer ir.Stop()
		// The first receive orders the first increment.
		select {
		case <-fired:
		case <-time.After(2 * time.Hour):
			t.Fatal("watchdog did not fire")
		}
		ir.timer.Reset(time.Hour) // re-arm after the fire: the second callback run must fail the CAS
		time.Sleep(2 * time.Hour) // advance fake time past the re-armed deadline
		synctest.Wait()           // quiescence: any pending callback has completed
		if got := runs.Load(); got != 1 {
			t.Fatalf("onIdle ran %d times after a post-fire re-arm, want exactly 1", got)
		}
		if !ir.Fired() {
			t.Fatal("Fired() lost the watchdog fire")
		}
	})
}

// fuzzSmallResidualsPGMsg frames one backend message (tag + BigEndian
// int32 length covering itself + payload).
func fuzzSmallResidualsPGMsg(tag byte, payload []byte) []byte {
	buf := make([]byte, 5+len(payload))
	buf[0] = tag
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(payload)+4))
	copy(buf[5:], payload)
	return buf
}

// fuzzSmallResidualsPGRowDescription announces the enabledModelsSQL
// columns (all text-typed; no DataRow ever follows — the ErrorResponse
// precedes any Scan).
func fuzzSmallResidualsPGRowDescription() []byte {
	names := []string{"model_name", "display_name", "provider", "created_at"}
	payload := make([]byte, 0, 4+16*len(names)+32)
	var n [2]byte
	binary.BigEndian.PutUint16(n[:], uint16(len(names)))
	payload = append(payload, n[:]...)
	for _, name := range names {
		payload = append(payload, name...)
		payload = append(payload, 0)                      // cstring terminator
		payload = append(payload, 0, 0, 0, 0)             // table OID
		payload = append(payload, 0, 0)                   // column attribute number
		payload = append(payload, 0, 0, 4, 0x13)          // type OID 1043 (varchar)
		payload = append(payload, 0xFF, 0xFF)             // typlen -1
		payload = append(payload, 0xFF, 0xFF, 0xFF, 0xFF) // typmod -1
		payload = append(payload, 0, 0)                   // text format
	}
	return fuzzSmallResidualsPGMsg('T', payload)
}

// fuzzSmallResidualsPGError frames the fatal ErrorResponse that pgconn
// surfaces through the rows reader as rows.Err.
func fuzzSmallResidualsPGError() []byte {
	var payload []byte
	payload = append(payload, 'S')
	payload = append(payload, "ERROR"...)
	payload = append(payload, 0)
	payload = append(payload, 'C')
	payload = append(payload, "XX000"...)
	payload = append(payload, 0)
	payload = append(payload, 'M')
	payload = append(payload, "registry query failed mid-result-set"...)
	payload = append(payload, 0)
	payload = append(payload, 0) // field terminator
	return fuzzSmallResidualsPGMsg('E', payload)
}

// fuzzSmallResidualsPGStatus frames one ParameterStatus message.
func fuzzSmallResidualsPGStatus(key, value string) []byte {
	var ps []byte
	ps = append(ps, key...)
	ps = append(ps, 0)
	ps = append(ps, value...)
	ps = append(ps, 0)
	return fuzzSmallResidualsPGMsg('S', ps)
}

// fuzzSmallResidualsPGWriteAll writes every framed message in order,
// stopping at the first error.
func fuzzSmallResidualsPGWriteAll(conn net.Conn, msgs ...[]byte) bool {
	for _, msg := range msgs {
		if _, err := conn.Write(msg); err != nil {
			return false
		}
	}
	return true
}

// fuzzSmallResidualsPGStartup reads and discards the client startup
// message and completes the minimal authentication sequence.
func fuzzSmallResidualsPGStartup(conn net.Conn) bool {
	head := make([]byte, 8)
	if _, err := io.ReadFull(conn, head); err != nil {
		return false
	}
	startupLen := binary.BigEndian.Uint32(head[0:4])
	if startupLen < 8 || startupLen > 65535 {
		return false
	}
	rest := make([]byte, startupLen-8)
	if _, err := io.ReadFull(conn, rest); err != nil {
		return false
	}
	return fuzzSmallResidualsPGWriteAll(conn,
		fuzzSmallResidualsPGMsg('R', []byte{0, 0, 0, 0}),
		fuzzSmallResidualsPGStatus("standard_conforming_strings", "on"),
		fuzzSmallResidualsPGStatus("client_encoding", "UTF8"),
		fuzzSmallResidualsPGMsg('Z', []byte{'I'}))
}

// fuzzSmallResidualsPGQuery answers one simple-protocol query: row
// description, fatal ErrorResponse, ReadyForQuery.
func fuzzSmallResidualsPGQuery(conn net.Conn) bool {
	return fuzzSmallResidualsPGWriteAll(conn,
		fuzzSmallResidualsPGRowDescription(),
		fuzzSmallResidualsPGError(),
		fuzzSmallResidualsPGMsg('Z', []byte{'I'}))
}

// fuzzSmallResidualsPGServer is the minimal Postgres wire responder the
// registry case needs. Protocol facts, stated once: pgx's simple protocol
// requires the startup statuses sent by fuzzSmallResidualsPGStartup (AuthOk,
// standard_conforming_strings and client_encoding parameter statuses,
// ReadyForQuery) before queries; a RowDescription must precede the
// ErrorResponse so rows begin and the failure surfaces as rows.Err (a
// pre-RowDescription error fails pool.Query instead); ReadyForQuery closes
// the failed query cycle. Each simple-protocol query is answered with a row
// description followed by a fatal ErrorResponse — a registry dying between
// the row description and the rows.
type fuzzSmallResidualsPGServer struct {
	ln net.Listener
	// queries holds the SQL text of every simple-protocol query that
	// reached the wire, in order (the Query payload with its trailing
	// NUL terminator stripped).
	mu      sync.Mutex
	queries []string
}

func (s *fuzzSmallResidualsPGServer) recordQuery(q string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, q)
}

func (s *fuzzSmallResidualsPGServer) recordedQueries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.queries...)
}

func (s *fuzzSmallResidualsPGServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *fuzzSmallResidualsPGServer) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if !fuzzSmallResidualsPGStartup(conn) {
		return
	}
	for {
		h := make([]byte, 5)
		if _, err := io.ReadFull(conn, h); err != nil {
			return
		}
		mlen := binary.BigEndian.Uint32(h[1:5])
		if mlen < 4 {
			return
		}
		payload := make([]byte, mlen-4)
		if _, err := io.ReadFull(conn, payload); err != nil {
			return
		}
		switch h[0] {
		case 'Q': // simple-protocol query: rows begin, then the registry dies
			s.recordQuery(strings.TrimSuffix(string(payload), "\x00"))
			if !fuzzSmallResidualsPGQuery(conn) {
				return
			}
		case 'X': // Terminate
			return
		}
	}
}

// fuzzSmallResidualsPGPool pins a one-connection simple-protocol pool at
// the loopback responder: every dial is redirected to redirect regardless
// of the address the pool asks for.
func fuzzSmallResidualsPGPool(ctx context.Context, redirect string) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig("postgres://fuzz:fuzz@127.0.0.1/fuzzdb?sslmode=disable")
	if err != nil {
		return nil, err
	}
	pc.ConnConfig.DialFunc = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, redirect)
	}
	pc.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	pc.MaxConns = 1
	pc.MinConns = 0
	return pgxpool.NewWithConfig(ctx, pc)
}

// fuzzSmallResidualsRegistryMidQueryFailure pins the /v1/models contract
// when the registry dies mid-result-set (rows.Err != nil): 503
// models_unavailable, no list shape, and the alias query never dispatched.
// The responder is a loopback listener pinned by the pool's DialFunc —
// hermetic, no external service.
func fuzzSmallResidualsRegistryMidQueryFailure(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("loopback listen: %v", err)
	}
	srv := &fuzzSmallResidualsPGServer{ln: ln}
	go srv.serve()
	defer func() { _ = ln.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool, err := fuzzSmallResidualsPGPool(ctx, ln.Addr().String())
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	defer pool.Close()

	gw := fuzzModelsGateway(newPGModelLister(pool), nil)
	w := httptest.NewRecorder()
	gw.listModels(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/models", nil))
	// listModels is synchronous: every query it would issue has hit the
	// wire before the response exists, so the recording needs no polling.
	fuzzSmallResidualsAssertRegistryFailure(t, w, srv.recordedQueries())
}

// fuzzSmallResidualsAssertRegistryFailure checks the registry failure
// contract on the wire: the whole body is the 503 failure envelope — the
// error object with type models_unavailable, and no list fields at all
// (modelsForRequest discards the model slice on error, so not even an
// empty list may reach the client) — and exactly the registry query ran:
// the alias query never dispatched, and the 503 arose from the terminal
// ErrorResponse behind the registry query rather than a transport failure
// before it.
func fuzzSmallResidualsAssertRegistryFailure(t *testing.T, w *httptest.ResponseRecorder, queries []string) {
	t.Helper()
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("mid-query registry failure: status %d body %q, want 503", w.Code, w.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("registry failure body is not JSON: %q", w.Body.String())
	}
	var errObj map[string]json.RawMessage
	if err := json.Unmarshal(body["error"], &errObj); err != nil {
		t.Fatalf("registry failure body carries no error object: %q", w.Body.String())
	}
	fuzzSmallResidualsWantRaw(t, "error.type", errObj["type"], []byte(`"models_unavailable"`))
	fuzzSmallResidualsWantRaw(t, "object at root", body["object"], nil)
	fuzzSmallResidualsWantRaw(t, "data at root", body["data"], nil)
	if len(queries) != 1 || queries[0] != enabledModelsSQL {
		t.Fatalf("wire queries = %q, want exactly [enabledModelsSQL]", queries)
	}
}

// fuzzSmallResidualsEffortRawPreservation pins the RawMessage idiom behind
// the reasoning_effort patch: the injected value is exactly "high" at the
// root, the model field is unchanged, and an invalid-UTF-8 sibling value
// survives verbatim at its own key (a map[string]interface{} round-trip
// would coerce it to U+FFFD and corrupt the extension bytes). Decoding the
// output into map[string]json.RawMessage doubles as the validity check.
func fuzzSmallResidualsEffortRawPreservation(t *testing.T, sel byte, body []byte) {
	t.Helper()
	model := fuzzSmallResidualsModel(body)
	bad := []byte{fuzzSmallResidualsBadByte(sel)}
	broken := []byte(`{"model":"` + model + `","note":"x` + string(bad) + `"}`)
	out := injectReasoningEffort(broken, "high")
	var root map[string]json.RawMessage
	if err := json.Unmarshal(out, &root); err != nil {
		t.Fatalf("patched output is not valid JSON: %q -> %q", broken, out)
	}
	fuzzSmallResidualsWantRaw(t, "reasoning_effort", root["reasoning_effort"], []byte(`"high"`))
	fuzzSmallResidualsWantRaw(t, "model", root["model"], []byte(`"`+model+`"`))
	fuzzSmallResidualsWantRaw(t, "note", root["note"], []byte(`"x`+string(bad)+`"`))
}

// fuzzSmallResidualsStreamUsageFixture builds the streaming body for each
// reachable stream_options shape: none (add arm, sel 4), an invalid-UTF-8
// member inside stream_options (so arm, sel 5), a valid stream_options
// without include_usage plus a root sibling (root arm, sel 6).
func fuzzSmallResidualsStreamUsageFixture(sel byte, model string, bad byte) []byte {
	note := `"x` + string([]byte{bad}) + `"`
	switch sel {
	case 4:
		return []byte(`{"model":"` + model + `","note":` + note + `}`)
	case 5:
		return []byte(`{"model":"` + model + `","stream_options":{"note":` + note + `}}`)
	default:
		return []byte(`{"model":"` + model + `","stream_options":{"temperature":0},"note":` + note + `}`)
	}
}

// fuzzSmallResidualsAssertStreamUsage checks the patched streaming body:
// include_usage lands inside stream_options as the exact literal true (and
// nowhere else), the model field is unchanged, the invalid-UTF-8 value
// survives verbatim at its fixture-defined level instead of moving between
// root and options, and the pre-existing stream_options keys survive
// alongside the flag.
func fuzzSmallResidualsAssertStreamUsage(t *testing.T, out []byte, model string, bad []byte, sel byte) {
	t.Helper()
	var root map[string]json.RawMessage
	if err := json.Unmarshal(out, &root); err != nil {
		t.Fatalf("patched output is not valid JSON: %q", out)
	}
	var so map[string]json.RawMessage
	if err := json.Unmarshal(root["stream_options"], &so); err != nil {
		t.Fatalf("stream_options = %s, want a decodable object: %q", root["stream_options"], out)
	}
	fuzzSmallResidualsWantRaw(t, "model", root["model"], []byte(`"`+model+`"`))
	fuzzSmallResidualsWantRaw(t, "stream_options.include_usage", so["include_usage"], []byte(`true`))
	fuzzSmallResidualsWantRaw(t, "include_usage at root", root["include_usage"], nil)
	note := []byte(`"x` + string(bad) + `"`)
	rootNote, soNote := note, []byte(nil)
	if sel == 5 {
		rootNote, soNote = nil, note
	}
	fuzzSmallResidualsWantRaw(t, "note at root", root["note"], rootNote)
	fuzzSmallResidualsWantRaw(t, "note in stream_options", so["note"], soNote)
	if sel == 6 {
		fuzzSmallResidualsWantRaw(t, "stream_options.temperature", so["temperature"], []byte(`0`))
	}
}

// fuzzSmallResidualsStreamUsageRawPreservation pins the RawMessage idiom
// behind the stream_options patch for all three reachable shapes. The
// patched body reports clientRequested=false — the usage-chunk suppression
// may legitimately engage because the opt-in was injected, not requested.
func fuzzSmallResidualsStreamUsageRawPreservation(t *testing.T, sel byte, body []byte) {
	t.Helper()
	model := fuzzSmallResidualsModel(body)
	bad := []byte{fuzzSmallResidualsBadByte(sel)}
	broken := fuzzSmallResidualsStreamUsageFixture(sel, model, bad[0])
	out, clientRequested := ensureStreamUsage(broken, "openai", map[string]bool{"openai": true})
	if clientRequested {
		t.Fatal("clientRequested=true on a body the gateway successfully patched: usage-chunk suppression would never engage")
	}
	fuzzSmallResidualsAssertStreamUsage(t, out, model, bad, sel)
}

// fuzzSmallResidualsAddArmFailOpen pins the add arm's fail-open contract
// (stream_usage.go). addStreamUsageOption accepts any caller-supplied
// root — that is why the malformed outer map is supplied directly rather
// than through the HTTP decoder, whose roots always come from a successful
// Unmarshal — so a root carrying a syntactically invalid json.RawMessage
// sibling must abandon the injection and return the ORIGINAL body
// byte-for-byte with clientRequested=true: a half-patched document must
// never reach the upstream hop.
func fuzzSmallResidualsAddArmFailOpen(t *testing.T, body []byte) {
	t.Helper()
	root := map[string]json.RawMessage{
		"tools": json.RawMessage(`{"type":"function","function":{`), // truncated: invalid JSON
	}
	out, clientRequested := addStreamUsageOption(root, body)
	if !clientRequested {
		t.Fatal("clientRequested=false after a failed add-arm patch: the injection was abandoned, so there is nothing to suppress — fail-open must read as requested=true")
	}
	if !bytes.Equal(out, body) {
		t.Fatalf("add-arm marshal failure returned %q, want the original body %q byte-for-byte", out, body)
	}
}

// fuzzSmallResidualsRootArmFailOpen pins the root arm's fail-open contract
// (stream_usage.go) with a VALID {} stream_options: the inner so level
// marshals cleanly and the failure lands exactly on the outer root
// re-marshal. Same contract as the add arm: original body,
// clientRequested=true.
func fuzzSmallResidualsRootArmFailOpen(t *testing.T, body []byte) {
	t.Helper()
	root := map[string]json.RawMessage{
		"tools": json.RawMessage(`{"type":"function","function":{`), // truncated: invalid JSON
	}
	soRaw := json.RawMessage(`{}`) // valid: drives the inner level to success
	out, clientRequested := setStreamUsageOption(root, soRaw, body)
	if !clientRequested {
		t.Fatal("clientRequested=false after a failed root-arm patch: the injection was abandoned, so there is nothing to suppress — fail-open must read as requested=true")
	}
	if !bytes.Equal(out, body) {
		t.Fatalf("root-arm marshal failure returned %q, want the original body %q byte-for-byte", out, body)
	}
}
