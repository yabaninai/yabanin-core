package cli

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/toolexec"
)

// fuzzSeedSmallResiduals pins residual gateway behaviors hermetically.
func fuzzSeedSmallResiduals(f *fuzzSeedRegistrar) {
	for sel := byte(0); sel <= 11; sel++ {
		f.Add(sel, []byte("frozen-seed"))
	}
	f.Fuzz(func(t *testing.T, sel byte, body []byte) {
		t.Helper()
		fuzzSmallResidualsScenario(t, sel, body)
	})
}

// fuzzSmallResidualsScenario dispatches one residual behavior by the
// selector modulo twelve; scenarios 3-8 also consume the fuzzed body.
func fuzzSmallResidualsScenario(t *testing.T, sel byte, body []byte) {
	t.Helper()
	switch scenario := sel % 12; scenario {
	case 0:
		fuzzSmallResidualsUpstreamFP(t)
	case 1:
		fuzzSmallResidualsIdleWatchdog(t)
	case 2:
		fuzzSmallResidualsRegistryMidQueryFailure(t)
	case 3:
		fuzzSmallResidualsEffortRawPreservation(t, fuzzSmallResidualsBadByte(sel), body)
	default:
		fuzzSmallResidualsBodyScenario(t, sel, scenario, body)
	}
}

// fuzzSmallResidualsBodyScenario runs the remaining scenarios (4-11); only
// the stream-usage and fail-open cases read the fuzzed body.
func fuzzSmallResidualsBodyScenario(t *testing.T, sel, scenario byte, body []byte) {
	t.Helper()
	switch scenario {
	case 4, 5, 6:
		fuzzSmallResidualsStreamUsageRawPreservation(t, scenario, fuzzSmallResidualsBadByte(sel), body)
	case 7:
		fuzzSmallResidualsAddArmFailOpen(t, body)
	case 8:
		fuzzSmallResidualsRootArmFailOpen(t, body)
	case 9:
		fuzzSmallResidualsForeignToolError(t)
	case 10:
		fuzzSmallResidualsDrainReadiness(t)
	case 11:
		fuzzSmallResidualsScopeDefaults(t)
	}
}

// fuzzStageShutdowner is a drain stage with a scripted Shutdown result.
type fuzzStageShutdowner struct{ err error }

func (s fuzzStageShutdowner) Shutdown(context.Context) error { return s.err }

// fuzzSmallResidualsDrainReadiness pins the nil-safe readiness gate: a nil
// gate ignores SetDraining and reports zero delay, and an invalid drain
// delay knob is a startup error rather than a silent default.
func fuzzSmallResidualsDrainReadiness(t *testing.T) {
	t.Helper()
	var gate *DrainReadiness
	gate.SetDraining()
	gate.WaitPropagation()
	if gate.Draining() || !gate.Ready() || gate.PropagationDelay() != 0 {
		t.Fatal("nil readiness gate must stay ready with zero propagation delay")
	}
	(&DrainReadiness{delay: time.Millisecond}).WaitPropagation()
	drainStage("nil", nil, time.Millisecond, fuzzDiscardLogger())
	drainStage("done", fuzzStageShutdowner{}, time.Millisecond, fuzzDiscardLogger())
	drainStage("hung", fuzzStageShutdowner{err: context.DeadlineExceeded}, time.Millisecond, fuzzDiscardLogger())

	t.Setenv("YABANIN_READINESS_DRAIN_DELAY", "not-a-duration")
	if got, err := NewDrainReadiness(); err == nil || got != nil {
		t.Fatalf("NewDrainReadiness with an invalid delay = (%v, %v), want (nil, error)", got, err)
	}
	t.Setenv("YABANIN_READINESS_DRAIN_DELAY", "3s")
	ready, err := NewDrainReadiness()
	if err != nil {
		t.Fatalf("NewDrainReadiness: %v", err)
	}
	if ready.PropagationDelay() != 3*time.Second {
		t.Fatalf("PropagationDelay = %s, want 3s", ready.PropagationDelay())
	}
	ready.SetDraining()
	ready.SetDraining()
	if ready.Ready() || !ready.Draining() {
		t.Fatal("SetDraining must flip readiness to not-ready")
	}
}

// fuzzSmallResidualsScopeDefaults pins scope defaults and the transport
// classification shared by every dispatch: an unrecorded invocation has the
// empty kind, each recorded kind is valid, and a client-visible transport
// break is the admitted ambiguity class.
func fuzzSmallResidualsScopeDefaults(t *testing.T) {
	t.Helper()
	fuzzSmallResidualsTokenBudgetDefaults(t)
	if validInvocationKind("unrecorded-kind") {
		t.Fatal("an unrecorded invocation kind must not be valid")
	}
	for _, kind := range []string{invocationKindChat, invocationKindStream, invocationKindJudge, invocationKindShadow} {
		if !validInvocationKind(kind) {
			t.Fatalf("dispatch kind %q must be valid", kind)
		}
	}
	var identity invocationIdentity
	if kind := identity.Kind(); kind != "" {
		t.Fatalf("Kind before admission = %q, want empty", kind)
	}
	if !isTransportAmbiguity(io.ErrUnexpectedEOF) {
		t.Fatal("an unexpected upstream EOF must be a transport ambiguity")
	}
	if isTransportAmbiguity(nil) {
		t.Fatal("a nil error is not a transport ambiguity")
	}
}

// fuzzSmallResidualsTokenBudgetDefaults pins the token-budget scope
// defaults: a non-positive ttl falls back to 24h, each scope resolves its
// own cap, and both scope tables start empty.
func fuzzSmallResidualsTokenBudgetDefaults(t *testing.T) {
	t.Helper()
	for _, ttl := range []time.Duration{0, -time.Second} {
		b := NewTokenBudget(11, 22, ttl)
		if b.ttl != 24*time.Hour {
			t.Fatalf("NewTokenBudget(ttl %s).ttl = %s, want the 24h default", ttl, b.ttl)
		}
		if got := b.capFor(TaskBudgetScope); got != 11 {
			t.Fatalf("task cap = %d, want 11", got)
		}
		if got := b.capFor(SessionBudgetScope); got != 22 {
			t.Fatalf("session cap = %d, want 22", got)
		}
		if len(b.table(TaskBudgetScope)) != 0 || len(b.table(SessionBudgetScope)) != 0 {
			t.Fatal("a fresh token budget must start with empty scope tables")
		}
	}
}

// fuzzSmallResidualsBadByte returns a lone continuation byte, invalid UTF-8
// directly after the fixtures' ASCII "x"; it stays bytes because
// string(byte) would UTF-8-encode it instead of preserving the raw byte.
func fuzzSmallResidualsBadByte(sel byte) []byte { return []byte{0x80 + (sel % 0x20)} }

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

// fuzzSmallResidualsUpstreamFP pins the cache route fingerprint
// (cache_upstream.go) against fixed vectors: SHA-256 over provider,
// newline and the literal effective URL, first 16 bytes.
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
	// zai-coding is provider-bound: the model row's URL must lose to the
	// configured Coding Plan base URL.
	zai := resolver.ModelInfo{Provider: "zai-coding", UpstreamURL: "https://ignored.example.com/v1"}
	if got := gw.cacheUpstreamFP(zai); got != "u1:7b8c7a6a72a100ee5a9172f54fc8faf0" {
		t.Fatalf("cacheUpstreamFP(zai-coding) = %q, want independent vector u1:7b8c7a6a72a100ee5a9172f54fc8faf0", got)
	}
}

// fuzzSmallResidualsIdleWatchdog pins the exactly-once contract of the
// idle watchdog (stream_idle.go): re-arming an already-fired timer with
// Reset re-arms the callback, and the CAS guard must keep onIdle to a
// single run. synctest makes the second expiry deterministic.
func fuzzSmallResidualsIdleWatchdog(t *testing.T) {
	t.Helper()
	var runs atomic.Int32
	synctest.Test(t, func(t *testing.T) {
		// fired lives inside the bubble: a channel created outside it
		// would not be a durable block, so the fake clock could never
		// advance past a receive on it.
		fired := make(chan struct{}, 4)
		ir := newIdleReader(strings.NewReader("x"), time.Hour, func() {
			runs.Add(1)
			fired <- struct{}{}
		})
		defer ir.Stop()
		select {
		case <-fired:
		case <-time.After(2 * time.Hour):
			t.Fatal("watchdog did not fire")
		}
		ir.timer.Reset(time.Hour)
		time.Sleep(2 * time.Hour)
		synctest.Wait()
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
	n := uint64(len(payload)) + 4
	if n > 1<<31-1 {
		panic("PostgreSQL fixture payload exceeds the wire length limit")
	}
	buf := make([]byte, 5+len(payload))
	buf[0] = tag
	binary.BigEndian.PutUint32(buf[1:5], uint32(n))
	copy(buf[5:], payload)
	return buf
}

// fuzzSmallResidualsPGRowDescription announces the enabledModelsSQL
// columns (all text-typed; no DataRow ever follows — the ErrorResponse
// precedes any Scan).
func fuzzSmallResidualsPGRowDescription() []byte {
	names := [...]string{"model_name", "display_name", "provider", "created_at"}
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

// fuzzSmallResidualsPGErrorMsg is the fixture's distinct error text: the
// boundary assertion matches it exactly, so no other failure (EOF,
// timeout, cancellation, a different server error) can satisfy the seed.
const fuzzSmallResidualsPGErrorMsg = "registry query failed mid-result-set"

// fuzzSmallResidualsWantModelsSQL is the fixture's own copy of the enabled
// models query in whitespace-normalized form; the observed wire query is
// normalized the same way, so a reformatted production constant does not
// break the oracle.
const fuzzSmallResidualsWantModelsSQL = `SELECT model_name, display_name, provider, created_at FROM models_registry WHERE enabled = true ORDER BY model_name`

// fuzzSmallResidualsPGError frames the ErrorResponse the registry fixture
// answers every query with (severity ERROR, SQLSTATE XX000).
func fuzzSmallResidualsPGError() []byte {
	var payload []byte
	payload = append(payload, 'S')
	payload = append(payload, "ERROR"...)
	payload = append(payload, 0)
	payload = append(payload, 'C')
	payload = append(payload, "XX000"...)
	payload = append(payload, 0)
	payload = append(payload, 'M')
	payload = append(payload, fuzzSmallResidualsPGErrorMsg...)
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
// message and completes the minimal authentication sequence. pgx requires
// these replies (AuthOk, the parameter statuses, ReadyForQuery) before it
// issues a query.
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
// description, ErrorResponse, ReadyForQuery.
func fuzzSmallResidualsPGQuery(conn net.Conn) bool {
	return fuzzSmallResidualsPGWriteAll(conn,
		fuzzSmallResidualsPGRowDescription(),
		fuzzSmallResidualsPGError(),
		fuzzSmallResidualsPGMsg('Z', []byte{'I'}))
}

// fuzzSmallResidualsPGServer is the minimal Postgres wire responder the
// registry case needs.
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
	defer func() { _ = conn.Close() }()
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

// fuzzSmallResidualsWireTap records the backend bytes the pool's
// connection actually read (the client's view of the exchange).
type fuzzSmallResidualsWireTap struct {
	mu  sync.Mutex
	raw []byte
}

func (t *fuzzSmallResidualsWireTap) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.raw = append(t.raw, p...)
	return len(p), nil
}

// frames returns the backend message type bytes in arrival order, walking
// the wire framing (one type byte, then an int32 length covering itself).
func (t *fuzzSmallResidualsWireTap) frames() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []byte
	for b := t.raw; len(b) >= 5; {
		n := uint64(binary.BigEndian.Uint32(b[1:5]))
		if n < 4 || uint64(len(b)) < 1+n {
			break
		}
		out = append(out, b[0])
		b = b[1+n:]
	}
	return string(out)
}

// fuzzSmallResidualsPGPool pins a one-connection simple-protocol pool at
// the loopback responder (every dial is redirected to redirect regardless
// of the address the pool asks for) and taps what its connection reads.
func fuzzSmallResidualsPGPool(ctx context.Context, redirect string) (*pgxpool.Pool, *fuzzSmallResidualsWireTap, error) {
	pc, err := pgxpool.ParseConfig("postgres://fuzz:fuzz@127.0.0.1/fuzzdb?sslmode=disable")
	if err != nil {
		return nil, nil, err
	}
	pc.ConnConfig.DialFunc = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, redirect)
	}
	pc.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	tap := &fuzzSmallResidualsWireTap{}
	pc.ConnConfig.BuildFrontend = func(r io.Reader, w io.Writer) *pgproto3.Frontend {
		return pgproto3.NewFrontend(io.TeeReader(r, tap), w)
	}
	pc.MaxConns = 1
	pc.MinConns = 0
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, nil, err
	}
	return pool, tap, nil
}

// fuzzSmallResidualsRegistryMidQueryFailure pins the /v1/models contract
// when the registry dies mid-result-set: 503 models_unavailable, no list
// shape, and the alias query never dispatched.
func fuzzSmallResidualsRegistryMidQueryFailure(t *testing.T) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("loopback listen: %v", err)
	}
	srv := &fuzzSmallResidualsPGServer{ln: ln}
	go srv.serve()
	defer func() { _ = ln.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool, tap, err := fuzzSmallResidualsPGPool(ctx, ln.Addr().String())
	if err != nil {
		t.Fatalf("open pool: %v", err)
	}
	defer pool.Close()

	// Observe the error the real query boundary returns. The production
	// query runs unchanged through the real pool; only its result is kept.
	lister := newPGModelLister(pool)
	var boundaryErr error
	query := lister.query
	lister.query = func(ctx context.Context) ([]modelEntry, error) {
		list, err := query(ctx)
		boundaryErr = err
		return list, err
	}
	gw := fuzzModelsGateway(lister, nil)
	w := httptest.NewRecorder()
	gw.listModels(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/models", nil))
	// listModels is synchronous: every query it would issue has hit the
	// wire before the response exists, so the recording needs no polling.
	fuzzSmallResidualsAssertRegistryFailure(t, w, srv.recordedQueries())
	fuzzSmallResidualsAssertRegistryBoundary(t, boundaryErr, tap.frames())
}

// fuzzSmallResidualsAssertRegistryFailure checks the 503 failure envelope
// (error.type models_unavailable, no list fields: modelsForRequest discards
// the model slice on error) and that only the enabled-models query ran.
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
	if len(queries) != 1 || strings.Join(strings.Fields(queries[0]), " ") != fuzzSmallResidualsWantModelsSQL {
		t.Fatalf("wire queries = %q, want exactly the fixture's enabled-models query", queries)
	}
}

// fuzzSmallResidualsAssertRegistryBoundary checks that the error behind the
// 503 is the fixture's own PgError — a transport failure, timeout or
// cancellation is not — and that it came after rows were obtained.
func fuzzSmallResidualsAssertRegistryBoundary(t *testing.T, boundaryErr error, clientFrames string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(boundaryErr, &pgErr) {
		t.Fatalf("query boundary error = %v (%T), want the fixture's PgError XX000: a transport or initial-query failure must not satisfy the mid-result-set contract", boundaryErr, boundaryErr)
	}
	if pgErr.Code != "XX000" || pgErr.Severity != "ERROR" || pgErr.Message != fuzzSmallResidualsPGErrorMsg {
		t.Fatalf("query boundary PgError = %s/%s %q, want ERROR/XX000 %q", pgErr.Severity, pgErr.Code, pgErr.Message, fuzzSmallResidualsPGErrorMsg)
	}
	// The query reply opens after the startup ReadyForQuery. An ErrorResponse
	// before any RowDescription fails pool.Query with an identical PgError
	// while pgx still drains later frames: only a RowDescription ahead of the
	// first ErrorResponse proves rows were obtained before the failure.
	if _, reply, ok := strings.Cut(clientFrames, "Z"); !ok || !strings.HasPrefix(reply, "TE") {
		t.Fatalf("client-received frames = %q, want the query reply to open with RowDescription then ErrorResponse (rows obtained, then the iterator failed)", clientFrames)
	}
}

// fuzzSmallResidualsEffortRawPreservation pins the RawMessage idiom behind
// the reasoning_effort patch: an invalid-UTF-8 sibling survives verbatim
// (a map[string]interface{} round-trip would coerce it to U+FFFD).
func fuzzSmallResidualsEffortRawPreservation(t *testing.T, bad []byte, body []byte) {
	t.Helper()
	model := fuzzSmallResidualsModel(body)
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
// of the three reachable stream_options shapes (scenarios 4, 5 and 6).
func fuzzSmallResidualsStreamUsageFixture(scenario byte, model string, bad []byte) []byte {
	note := `"x` + string(bad) + `"`
	switch scenario {
	case 4:
		return []byte(`{"model":"` + model + `","note":` + note + `}`)
	case 5:
		return []byte(`{"model":"` + model + `","stream_options":{"note":` + note + `}}`)
	default:
		return []byte(`{"model":"` + model + `","stream_options":{"temperature":0},"note":` + note + `}`)
	}
}

// fuzzSmallResidualsAssertStreamUsage checks the patched streaming body at
// exact map keys for each of the three fixture shapes.
func fuzzSmallResidualsAssertStreamUsage(t *testing.T, out []byte, model string, bad []byte, scenario byte) {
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
	if scenario == 5 {
		rootNote, soNote = nil, note
	}
	fuzzSmallResidualsWantRaw(t, "note at root", root["note"], rootNote)
	fuzzSmallResidualsWantRaw(t, "note in stream_options", so["note"], soNote)
	if scenario == 6 {
		fuzzSmallResidualsWantRaw(t, "stream_options.temperature", so["temperature"], []byte(`0`))
	}
}

// fuzzSmallResidualsStreamUsageRawPreservation pins the RawMessage idiom
// behind the stream_options patch for all three reachable shapes. The
// patched body reports clientRequested=false — the usage-chunk suppression
// may legitimately engage because the opt-in was injected, not requested.
func fuzzSmallResidualsStreamUsageRawPreservation(t *testing.T, scenario byte, bad []byte, body []byte) {
	t.Helper()
	model := fuzzSmallResidualsModel(body)
	broken := fuzzSmallResidualsStreamUsageFixture(scenario, model, bad)
	out, clientRequested := ensureStreamUsage(broken, "openai", map[string]bool{"openai": true})
	if clientRequested {
		t.Fatal("clientRequested=true on a body the gateway successfully patched: usage-chunk suppression would never engage")
	}
	fuzzSmallResidualsAssertStreamUsage(t, out, model, bad, scenario)
}

// fuzzSmallResidualsTruncatedRoot is the outer map that defeats the root
// re-marshal: its tools sibling is syntactically invalid JSON. It is
// supplied directly because the HTTP decoder only ever produces roots from
// a successful Unmarshal.
func fuzzSmallResidualsTruncatedRoot() map[string]json.RawMessage {
	return map[string]json.RawMessage{
		"tools": json.RawMessage(`{"type":"function","function":{`),
	}
}

// fuzzSmallResidualsAddArmFailOpen pins the add arm's fail-open contract
// (stream_usage.go): a failed re-marshal returns the original body with
// clientRequested=true. The original is cloned first so an in-place
// mutation cannot pass as "unchanged".
func fuzzSmallResidualsAddArmFailOpen(t *testing.T, body []byte) {
	t.Helper()
	original := bytes.Clone(body)
	out, clientRequested := addStreamUsageOption(fuzzSmallResidualsTruncatedRoot(), body)
	if !clientRequested {
		t.Fatal("clientRequested=false after a failed add-arm patch: the injection was abandoned, so there is nothing to suppress — fail-open must read as requested=true")
	}
	if !bytes.Equal(out, original) {
		t.Fatalf("add-arm marshal failure returned %q, want the original body %q byte-for-byte", out, original)
	}
}

// fuzzSmallResidualsRootArmFailOpen pins the root arm's fail-open contract
// (stream_usage.go) with a VALID {} stream_options: the inner level
// marshals cleanly, so the failure lands exactly on the outer root
// re-marshal. Same contract as the add arm.
func fuzzSmallResidualsRootArmFailOpen(t *testing.T, body []byte) {
	t.Helper()
	original := bytes.Clone(body)
	soRaw := json.RawMessage(`{}`) // valid: drives the inner level to success
	out, clientRequested := setStreamUsageOption(fuzzSmallResidualsTruncatedRoot(), soRaw, body)
	if !clientRequested {
		t.Fatal("clientRequested=false after a failed root-arm patch: the injection was abandoned, so there is nothing to suppress — fail-open must read as requested=true")
	}
	if !bytes.Equal(out, original) {
		t.Fatalf("root-arm marshal failure returned %q, want the original body %q byte-for-byte", out, original)
	}
}

// fuzzSmallResidualsForeignExecutor stands in for the executor with a
// failure outside the typed ExecError (no shipped tool returns one).
type fuzzSmallResidualsForeignExecutor struct{}

func (fuzzSmallResidualsForeignExecutor) ExecuteGuarded(context.Context, string, string, string, json.RawMessage) (*toolexec.Result, error) {
	return nil, errors.New("fixture failure")
}

// fuzzSmallResidualsWantString decodes the JSON string at an exact map key
// and compares its value. Map keys match case-sensitively (struct fields
// do not), so the lowercase wire spelling is pinned as well.
func fuzzSmallResidualsWantString(t *testing.T, path string, raw json.RawMessage, want string) {
	t.Helper()
	var got string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("%s = %s, want the JSON string %q", path, raw, want)
	}
	if got != want {
		t.Fatalf("%s = %q, want %q", path, got, want)
	}
}

// fuzzSmallResidualsAssertBuiltinError checks status and the exact
// error.type / error.message wire paths.
func fuzzSmallResidualsAssertBuiltinError(t *testing.T, w *httptest.ResponseRecorder, status int, errType, message string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("builtin invoke: status %d body %q, want %d", w.Code, w.Body.String(), status)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("builtin invoke body is not JSON: %q", w.Body.String())
	}
	var errObj map[string]json.RawMessage
	if err := json.Unmarshal(body["error"], &errObj); err != nil {
		t.Fatalf("builtin invoke body has no lowercase \"error\" object: %q", w.Body.String())
	}
	fuzzSmallResidualsWantString(t, "error.type", errObj["type"], errType)
	fuzzSmallResidualsWantString(t, "error.message", errObj["message"], message)
}

// fuzzSmallResidualsForeignToolError pins the invoke contract at the
// executor boundary: nil answers unconfigured; a non-ExecError dispatch
// error is answered as upstream with the error's own text.
func fuzzSmallResidualsForeignToolError(t *testing.T) {
	t.Helper()
	gw := &gateway{log: fuzzDiscardLogger()}
	fuzzSmallResidualsAssertBuiltinError(t, fuzzBuiltinCall(t, gw, "org1", "time_now", `{}`),
		http.StatusServiceUnavailable, "unavailable", "built-in tools are not configured")
	// The wire type is spelled literally on purpose: an expectation that
	// shares the production constant cannot detect that constant changing.
	gw.toolExec = fuzzSmallResidualsForeignExecutor{}
	fuzzSmallResidualsAssertBuiltinError(t, fuzzBuiltinCall(t, gw, "org1", "time_now", `{}`),
		http.StatusBadGateway, "upstream", "fixture failure")
}
