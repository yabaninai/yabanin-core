package cli

// FuzzAuthContract is a bounded, seed-mode contract target for the gateway
// auth surface (auth.go + auth_jwt.go). Scenario selection is by mode token
// (the established bounded-fuzz idiom in this package): the seed corpus
// carries every token, so seed replay is fully hermetic and deterministic,
// and live fuzzing of an unknown token skips immediately so no scenario can
// fan out. The deterministic seed replay is the whole product of this
// target; it claims no generated behavioral variation.
//
// The scenarios pin the auth contract end to end: static-key modes
// (strict/header/default), resolver-driven identities (agent/user/session),
// org isolation, spoof hygiene, the key-expired wire envelope, the JWT
// fork (form/alg/claims/JWKS error mapping, label sources, metric
// emission), and the JWKS cache lifecycle (single-flight, TTL refresh,
// stale serve, fetch failure modes). Oracles state expected values as
// wire-contract literals (reason strings, metric series, envelope codes),
// not as the production constants under test, so a reason rename fails the
// contract instead of following it. No real credentials are used; fixtures
// are local to this file.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"

	"github.com/reireirei/yabanin/pkg/auth"
	"github.com/reireirei/yabanin/pkg/labels"
)

// authcModes is the bounded scenario registry (order = seed order).
var authcModes = []string{
	// auth.go ServeHTTP static-key arms.
	"strict-fallback",  // strict-mode fallbackKey match
	"header-static",    // header-mode apiKey match
	"header-fallback",  // header-mode fallbackKey match
	"default-fallback", // default-mode fallbackKey match
	// auth.go resolver-driven identity arms.
	"agent-identity",   // X-Agent-Id from resolved AgentID
	"user-identity",    // X-User-Id from resolved UserID
	"session-identity", // session principal exactness
	"resolve-fail",     // header/strict org-resolution-failed 401
	"org-isolation",    // per-key org identity + denied third key
	// auth.go adapter, lifecycle and boundary arms.
	"gw-adapter-func",      // gateway adapter installs gw.auth
	"last-used-tracker",    // SetLastUsedTracker + flush oracle
	"lowercase-bearer",     // lowercase bearer scheme fallback
	"default-static-key",   // default-mode primary key match
	"key-expired-code",     // key_expired 401 envelope
	"default-resolve-fail", // unknown-mode fail-closed 401
	// auth_jwt.go arms.
	"jwt-badsig-segment",        // ParseSigned failure after keys()
	"jwt-claimsstring",          // claimsString("") contract
	"jwt-unknownkid-fresh",      // fresh fetch without the kid
	"jwt-nextrefresh",           // nextRefresh fallback arms
	"jwt-stale-rotation-window", // stale-serve arms
	"jwt-singleflight",          // scheduleRefresh single-flight
	"jwt-bg-refresh-failure",    // failed background refresh keeps stale set
	"jwt-middleware-oracles",    // serveJWT fork + error mapping oracles
	// auth_jwt.go decode/contract arms.
	"jwt-error-contract",   // jwtAuthErr text + wiring defaults
	"jwt-header-form",      // form gate exactness
	"jwt-alg-reject",       // algorithm allow-list reject
	"jwt-jwks-unavailable", // dead-cache 503 path
	"jwt-keyalg-mismatch",  // alg-incompatible JWKS keys
	"jwt-claims-failures",  // claim rejection matrix
	"jwt-keymatchesalg",    // key-alg compatibility
	"jwt-claims-labels",    // key-label claim shapes
	// auth_jwt.go JWKS cache arms.
	"jwt-doublecheck-hit",   // fetchMu double-check hit
	"jwt-unknownkid-stale",  // ghost kid over live cache
	"jwt-fetch-errors",      // every fetch failure mode
	"jwt-scheduled-refresh", // TTL-due background refresh
}

// authcScenarios dispatches one mode token to its hermetic scenario body.
var authcScenarios = map[string]func(*testing.T){
	"strict-fallback":           authcScenarioStrictFallback,
	"header-static":             authcScenarioHeaderStatic,
	"header-fallback":           authcScenarioHeaderFallback,
	"default-fallback":          authcScenarioDefaultFallback,
	"agent-identity":            authcScenarioAgentIdentity,
	"user-identity":             authcScenarioUserIdentity,
	"session-identity":          authcScenarioSessionIdentity,
	"resolve-fail":              authcScenarioResolveFail,
	"org-isolation":             authcScenarioOrgIsolation,
	"gw-adapter-func":           authcScenarioGwAdapterFunc,
	"last-used-tracker":         authcScenarioLastUsedTracker,
	"lowercase-bearer":          authcScenarioLowercaseBearer,
	"default-static-key":        authcScenarioDefaultStaticKey,
	"key-expired-code":          authcScenarioKeyExpiredCode,
	"default-resolve-fail":      authcScenarioDefaultResolveFail,
	"jwt-badsig-segment":        authcScenarioJWTParseFailAfterKeys,
	"jwt-claimsstring":          authcScenarioClaimsString,
	"jwt-unknownkid-fresh":      authcScenarioJWKSUnknownKidFresh,
	"jwt-nextrefresh":           authcScenarioNextRefresh,
	"jwt-stale-rotation-window": authcScenarioStaleRotationWindow,
	"jwt-singleflight":          authcScenarioSingleFlight,
	"jwt-bg-refresh-failure":    authcScenarioBgRefreshFailure,
	"jwt-middleware-oracles":    authcScenarioJWTMiddlewareOracles,
	"jwt-error-contract":        authcScenarioJWTErrorContract,
	"jwt-header-form":           authcScenarioJWTHeaderForm,
	"jwt-alg-reject":            authcScenarioJWTAlgReject,
	"jwt-jwks-unavailable":      authcScenarioJWTJWKSUnavailable,
	"jwt-keyalg-mismatch":       authcScenarioJWTKeyAlgMismatch,
	"jwt-claims-failures":       authcScenarioJWTClaimsFailures,
	"jwt-keymatchesalg":         authcScenarioJWTKeyMatchesAlg,
	"jwt-claims-labels":         authcScenarioJWTClaimsLabels,
	"jwt-doublecheck-hit":       authcScenarioJWKSDoubleCheckHit,
	"jwt-unknownkid-stale":      authcScenarioJWKSUnknownKidStale,
	"jwt-fetch-errors":          authcScenarioJWKSFetchErrors,
	"jwt-scheduled-refresh":     authcScenarioScheduledRefresh,
}

// FuzzAuthContract replays the seed corpus; unknown fuzz-generated tokens
// skip immediately (bounded live fuzzing). The registry pre-check fails the
// run if a mode token loses its scenario or a scenario loses its mode
// token, so every seed always replays.
func FuzzAuthContract(f *testing.F) {
	if len(authcScenarios) != len(authcModes) {
		f.Fatalf("scenario registry drift: %d mode tokens vs %d scenario entries",
			len(authcModes), len(authcScenarios))
	}
	for _, mode := range authcModes {
		if _, ok := authcScenarios[mode]; !ok {
			f.Fatalf("registered mode %q has no scenario body", mode)
		}
	}
	for _, mode := range authcModes {
		f.Add(mode)
	}
	f.Fuzz(func(t *testing.T, mode string) {
		run, ok := authcScenarios[mode]
		if !ok {
			t.Skipf("auth contract: unknown scenario token %q", mode)
		}
		run(t)
	})
}

// --- ServeHTTP capture helpers ---------------------------------------------------

// authcSpoof plants client-supplied copies of every trusted header; the
// middleware must overwrite them with the resolved identity or remove them.
func authcSpoof(r *http.Request) {
	r.Header.Set("X-Org-Id", "spoof-org")
	r.Header.Set("X-API-Key-Id", "spoof-key")
	r.Header.Set("X-Team-Id", "spoof-team")
	r.Header.Set("X-Agent-Id", "spoof-agent")
	r.Header.Set("X-User-Id", "spoof-user")
	r.Header.Set("X-Session-Key-Id", "spoof-session")
}

// authcTrustedHeaders lists every identity header the auth middleware owns.
var authcTrustedHeaders = []string{
	"X-Org-Id", "X-API-Key-Id", "X-Team-Id", "X-Agent-Id", "X-User-Id", "X-Session-Key-Id",
}

// authcCapture records what the downstream handler observed.
type authcCapture struct {
	reached   bool
	header    http.Header
	principal principal
	hasP      bool
	sources   []labels.Source
	keyLabels []string
}

func authcNext() (*authcCapture, http.Handler) {
	c := &authcCapture{}
	return c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.reached = true
		c.header = r.Header.Clone()
		if p, ok := principalFrom(r.Context()); ok {
			c.principal = p
			c.hasP = true
		}
		c.sources = principalLabelSources(r.Context())
		c.keyLabels = principalKeyLabels(r.Context())
		w.WriteHeader(http.StatusOK)
	})
}

// authcReq builds a POST request, lets setup plant headers, runs it through
// the middleware and returns the downstream capture plus the recorder.
func authcReq(t *testing.T, mw *AuthMiddleware, setup func(*http.Request)) (*authcCapture, *httptest.ResponseRecorder) {
	t.Helper()
	cap, next := authcNext()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/chat/completions", nil)
	setup(req)
	rec := httptest.NewRecorder()
	mw.ServeHTTP(next).ServeHTTP(rec, req)
	return cap, rec
}

// authcAssertIdentity pins the downstream identity exactly: every trusted
// header in want must carry exactly that single value; every trusted
// header absent from want must be gone entirely (not just different from
// the planted spoof — multi-value smuggling dies here too). The forwarded
// request must never carry the raw x-api-key credential.
// authcAssertIdentity pins the identity headers the downstream handler
// sees: each wanted header exactly once with the exact value; every other
// trusted header carries no identity — absent, or set to an empty value by
// the middleware (agent principals have no api key id) — and never a
// multi-value survivor of the spoof. x-api-key is always stripped.
func authcAssertIdentity(t *testing.T, h http.Header, want map[string]string) {
	t.Helper()
	for _, name := range authcTrustedHeaders {
		values := h.Values(name)
		exp, wanted := want[name]
		switch {
		case !wanted:
			if len(values) == 1 && values[0] == "" {
				continue // set-but-empty carries no identity either
			}
			if len(values) != 0 {
				t.Errorf("%s = %v, want the header to carry no identity", name, values)
			}
		case len(values) != 1:
			t.Errorf("%s = %v, want exactly one value %q", name, values, exp)
		case values[0] != exp:
			t.Errorf("%s = %q, want exactly %q", name, values[0], exp)
		}
	}
	if got := h.Get("x-api-key"); got != "" {
		t.Errorf("x-api-key must always be removed before forwarding, got %q", got)
	}
}

// authcAssertPass fails unless the middleware forwarded the request: HTTP
// 200 and the downstream handler reached.
func authcAssertPass(t *testing.T, tag string, cap *authcCapture, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK || !cap.reached {
		t.Fatalf("%s: status=%d reached=%v body=%s", tag, rec.Code, cap.reached, rec.Body.String())
	}
}

// authcAssertDeny fails unless the middleware failed closed: the wanted
// status, downstream never reached, body containing want.
func authcAssertDeny(t *testing.T, tag string, cap *authcCapture, rec *httptest.ResponseRecorder, status int, want string) {
	t.Helper()
	if rec.Code != status || cap.reached {
		t.Fatalf("%s: status=%d reached=%v body=%s", tag, rec.Code, cap.reached, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("%s body: %s", tag, rec.Body.String())
	}
}

// --- fake resolver plumbing (local to this file) ---------------------------------

// authcRow is a pgx.Row double with a declared destination shape: kinds
// lists one tag per SELECT column in the resolver's scan order
// (s *string, S **string, b *bool, B *[]byte, t *time.Time,
// T **time.Time, i **int64). Scan verifies the destination count and
// types against kinds before consuming the typed value slots, so a
// production scan-shape change fails the lookup instead of silently
// shifting fixture values into the wrong columns.
type authcRow struct {
	err                 error
	kinds               string
	strs                []string
	bytes               [][]byte
	bools               []bool
	times               []*time.Time
	ints                []*int64
	si, bi, byi, ti, ii int
}

func (r *authcRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != len(r.kinds) {
		return fmt.Errorf("authc: scan arity %d, fixture shape %q declares %d columns",
			len(dest), r.kinds, len(r.kinds))
	}
	for i, d := range dest {
		if !authcKindMatches(r.kinds[i], d) {
			return fmt.Errorf("authc: scan column %d destination %T, fixture shape %q wants %q",
				i, d, r.kinds, string(r.kinds[i]))
		}
	}
	for _, d := range dest {
		if err := r.scanOne(d); err != nil {
			return err
		}
	}
	return nil
}

// authcKindMatches reports whether dest's type matches one shape tag.
func authcKindMatches(kind byte, d any) bool {
	switch kind {
	case 's':
		_, ok := d.(*string)
		return ok
	case 'S':
		_, ok := d.(**string)
		return ok
	case 'b':
		_, ok := d.(*bool)
		return ok
	case 'B':
		_, ok := d.(*[]byte)
		return ok
	case 't':
		_, ok := d.(*time.Time)
		return ok
	case 'T':
		_, ok := d.(**time.Time)
		return ok
	case 'i':
		_, ok := d.(**int64)
		return ok
	default:
		return false
	}
}

// scanOne consumes one scan destination by type; each typed slot advances
// its own positional cursor, leaving the destination zero when the fixture
// supplies no value (NULL columns).
func (r *authcRow) scanOne(d any) error {
	switch p := d.(type) {
	case *string:
		r.scanString(p)
	case **string:
		r.scanStringRef(p)
	case *bool:
		r.scanBool(p)
	case *[]byte:
		r.scanBytes(p)
	case *time.Time:
		r.scanTime(p)
	case **time.Time:
		r.scanTimeRef(p)
	case **int64:
		r.scanIntRef(p)
	default:
		return fmt.Errorf("authc: unsupported scan destination %T", d)
	}
	return nil
}

func (r *authcRow) scanString(p *string) {
	if r.si < len(r.strs) {
		*p = r.strs[r.si]
	}
	r.si++
}

func (r *authcRow) scanStringRef(p **string) {
	if r.si < len(r.strs) {
		v := r.strs[r.si]
		*p = &v
	}
	r.si++
}

func (r *authcRow) scanBool(p *bool) {
	if r.bi < len(r.bools) {
		*p = r.bools[r.bi]
	}
	r.bi++
}

func (r *authcRow) scanBytes(p *[]byte) {
	if r.byi < len(r.bytes) {
		*p = append([]byte(nil), r.bytes[r.byi]...)
	}
	r.byi++
}

func (r *authcRow) scanTime(p *time.Time) {
	if r.ti < len(r.times) && r.times[r.ti] != nil {
		*p = *r.times[r.ti]
	}
	r.ti++
}

func (r *authcRow) scanTimeRef(p **time.Time) {
	if r.ti < len(r.times) {
		*p = r.times[r.ti]
	}
	r.ti++
}

func (r *authcRow) scanIntRef(p **int64) {
	if r.ii < len(r.ints) {
		*p = r.ints[r.ii]
	}
	r.ii++
}

// authcPool is an auth.DBPool dispatching on the query text (the resolver's
// three row shapes: api_keys / agent_keys / session_keys).
type authcPool struct {
	fn func(query string, args ...any) pgx.Row
}

func (p *authcPool) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	return p.fn(query, args...)
}

func authcInt64(v int64) *int64 { return &v }

// authcKeyHash mirrors the resolver's sha256 key-hash lookup key.
func authcKeyHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// authcAgentToken / authcUserToken / authcSessionToken are the fixed
// identities authcResolver serves; the scenarios authenticate with them.
var (
	authcAgentToken   = auth.AgentKeyPrefix + "c0ffee01c0ffee01c0ffee01c0ffee01"
	authcUserToken    = auth.PersonalKeyPrefix + "deadbeefdeadbeefdeadbeefdeadbeef"
	authcSessionToken = auth.SessionKeyPrefix + strings.Repeat("0123456789abcdef", 4) // len = auth.SessionKeyLen
)

// authcAPIKeyRow matches the api_keys scan shape:
// id, org, team, user, expires_at(NULL), labels, locked, can_mint, can_usage.
func authcAPIKeyRow(id, org, user string) *authcRow {
	return &authcRow{
		kinds: "ssssTBbbb",
		strs:  []string{id, org, "", user},
		bytes: [][]byte{[]byte(`{"env":"prod"}`)},
		bools: []bool{true, true, true},
	}
}

// authcAgentRow matches agent_keys: id, org, expires_at(NULL).
func authcAgentRow() *authcRow {
	return &authcRow{
		kinds: "ssT",
		strs:  []string{"agt-77", "org-agent-9"},
	}
}

// authcSessionRow matches the session_keys scan shape: s.id, s.org,
// s.parent, s.labels, s.locked, s.max_tokens, s.max_cost_usd::text,
// s.expires_at, k.team, k.labels, k.locked, k.user, k.expires_at(NULL).
// The session query also joins api_keys (session_keys must match first).
func authcSessionRow() *authcRow {
	exp := time.Now().Add(time.Hour)
	return &authcRow{
		kinds: "sssBbiStsBbsT",
		strs:  []string{"sess-9", "org-sess-3", "key-11", "2.5", "team-5", "usr-9001"},
		bytes: [][]byte{[]byte(`{"scope":"chat"}`), []byte(`{"tier":"gold"}`)},
		bools: []bool{true, true}, // sessionLocked, parentLocked (both sources locked)
		times: []*time.Time{&exp, nil},
		ints:  []*int64{authcInt64(1234)},
	}
}

func authcFailRow() *authcRow { return &authcRow{err: errors.New("authc: db unavailable")} }

// authcResolver resolves the three well-formed identities deterministically.
// Dispatch is by query text AND key hash, mirroring production tables: an
// agent key has no api_keys row (that miss falls through to agent_keys),
// an unknown hash fails closed. The session query text also contains
// "api_keys" (its JOIN), so session_keys must match first.
func authcResolver() *auth.Resolver {
	known := map[string]string{
		"agent":   authcKeyHash(authcAgentToken),
		"user":    authcKeyHash(authcUserToken),
		"session": authcKeyHash(authcSessionToken),
	}
	pool := &authcPool{fn: func(query string, args ...any) pgx.Row {
		hash, _ := args[0].(string)
		switch {
		case strings.Contains(query, "session_keys"):
			if hash == known["session"] {
				return authcSessionRow()
			}
		case strings.Contains(query, "agent_keys"):
			if hash == known["agent"] {
				return authcAgentRow()
			}
		case strings.Contains(query, "api_keys"):
			if hash == known["user"] {
				return authcAPIKeyRow("key-11", "org-user-7", "usr-9001")
			}
		}
		return authcFailRow()
	}}
	return auth.NewResolver(pool, &mockRedisForGateway{}, 300, nil)
}

// authcFailingResolver fails every lookup with a generic (non-expired,
// non-no-rows-typed) error.
func authcFailingResolver() *auth.Resolver {
	pool := &authcPool{fn: func(query string, args ...any) pgx.Row { return authcFailRow() }}
	return auth.NewResolver(pool, &mockRedisForGateway{}, 300, nil)
}

// authcExpiredResolver resolves the fixed personal key to an api_keys row
// whose expires_at is in the past → auth.ErrKeyExpired (never cached).
func authcExpiredResolver() *auth.Resolver {
	expired := time.Now().Add(-time.Hour)
	pool := &authcPool{fn: func(query string, args ...any) pgx.Row {
		hash, _ := args[0].(string)
		if strings.Contains(query, "api_keys") && !strings.Contains(query, "session_keys") &&
			hash == authcKeyHash(authcUserToken) {
			return &authcRow{
				kinds: "ssssTBbbb",
				strs:  []string{"key-exp-9", "org-expired-7", "", "usr-exp-9"},
				bytes: [][]byte{[]byte(`{}`)},
				bools: []bool{true, true, true},
				times: []*time.Time{&expired},
			}
		}
		return authcFailRow()
	}}
	return auth.NewResolver(pool, &mockRedisForGateway{}, 300, nil)
}

// authcExecStore is a LastUsedStore double whose Exec parks on release
// until the test closes it: the request under test must complete while the
// UPDATE is still pending, proving usage tracking never blocks the request
// path. Every statement and its batched key ids are recorded verbatim.
type authcExecStore struct {
	mu      sync.Mutex
	sqls    []string
	ids     [][]string
	release chan struct{}
	written chan struct{}
}

func (s *authcExecStore) Exec(_ context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	<-s.release
	ids, _ := args[0].([]string)
	s.mu.Lock()
	s.sqls = append(s.sqls, sql)
	s.ids = append(s.ids, append([]string(nil), ids...))
	s.mu.Unlock()
	select {
	case s.written <- struct{}{}:
	default:
	}
	return pgconn.CommandTag{}, nil
}

func (s *authcExecStore) statements() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.sqls...)
}

func (s *authcExecStore) batches() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.ids))
	copy(out, s.ids)
	return out
}

// --- scripted JWKS double --------------------------------------------------------

// authcOnceGate returns a handler gate plus an idempotent close, safe to
// call inline and again from a test cleanup if the test fails before the
// release point.
func authcOnceGate() (chan struct{}, func()) {
	gate := make(chan struct{})
	var once sync.Once
	return gate, func() { once.Do(func() { close(gate) }) }
}

// authcFailingTransport fails every request at the transport level, so a
// client.Do failure path does not depend on a closed ephemeral port
// staying unused.
type authcFailingTransport struct{}

func (authcFailingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("authc: transport dead")
}

// authcJWKSOutcome scripts one JWKS response: HTTP status, body and an
// optional gate the handler parks on until the test closes it.
type authcJWKSOutcome struct {
	status int
	body   string
	gate   chan struct{}
}

// authcScriptedJWKS serves outcomes in order (the last one repeats), counts
// fetches and signals every handler entry so the test can pin interleavings.
type authcScriptedJWKS struct {
	srv      *httptest.Server
	mu       sync.Mutex
	outcomes []authcJWKSOutcome
	i        int
	fetches  int
	entered  chan struct{}
}

func authcNewScriptedJWKS(t *testing.T, outcomes ...authcJWKSOutcome) *authcScriptedJWKS {
	t.Helper()
	if len(outcomes) == 0 {
		t.Fatal("authcScriptedJWKS needs at least one outcome")
	}
	s := &authcScriptedJWKS{outcomes: outcomes, entered: make(chan struct{}, 8)}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		o := s.outcomes[len(s.outcomes)-1]
		if s.i < len(s.outcomes) {
			o = s.outcomes[s.i]
			s.i++
		}
		s.fetches++
		s.mu.Unlock()
		select {
		case s.entered <- struct{}{}:
		default:
		}
		if o.gate != nil {
			<-o.gate
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(o.status)
		_, _ = io.WriteString(w, o.body)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *authcScriptedJWKS) url() string { return s.srv.URL }
func (s *authcScriptedJWKS) count() int  { s.mu.Lock(); defer s.mu.Unlock(); return s.fetches }
func (s *authcScriptedJWKS) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-s.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("gated fetch never reached the scripted JWKS endpoint")
	}
}

func authcJWKSBody(t *testing.T, keys ...jose.JSONWebKey) string {
	t.Helper()
	b, err := json.Marshal(jose.JSONWebKeySet{Keys: keys})
	if err != nil {
		t.Fatalf("marshal jwks: %v", err)
	}
	return string(b)
}

// authcAlgToken builds a well-formed 3-segment compact token with the
// given alg + kid header and a bogus signature segment (recognition in the
// alg-reject path is by header form only — nothing is ever verified).
func authcAlgToken(t *testing.T, alg, kid string) string {
	t.Helper()
	hdr, err := json.Marshal(map[string]string{"alg": alg, "kid": kid})
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	return b64(hdr) + "." + b64([]byte(`{"sub":"svc"}`)) + "." + b64([]byte("sig"))
}

// authcUnsignedToken is authcAlgToken with the RS256 default.
func authcUnsignedToken(t *testing.T, kid string) string {
	t.Helper()
	return authcAlgToken(t, "RS256", kid)
}

// authcWaitRefreshDone waits for a scheduled background refresh to finish
// (refreshRunning flips back to false; the failure branch completes before
// the deferred store).
func authcWaitRefreshDone(t *testing.T, c *jwksCache) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !c.refreshRunning.Load() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("background refresh did not finish within the deadline")
}

// --- auth.go scenarios -----------------------------------------------------------

// authcScenarioStrictFallback: strict mode accepts the fallback key when
// the primary does not match; boundary oracles: primary key accepted, an
// unknown key rejected fail-closed with the exact body.
func authcScenarioStrictFallback(t *testing.T) {
	mw := newTestAuthMiddleware(newGatewayConfig("strict", "sk-live-1", "sk-live-2"), nil)

	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer sk-live-2")
		authcSpoof(r)
	})
	if rec.Code != http.StatusOK || !cap.reached {
		t.Fatalf("strict fallback key: status=%d reached=%v body=%s", rec.Code, cap.reached, rec.Body.String())
	}
	authcAssertIdentity(t, cap.header, nil)

	cap2, rec2 := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer sk-live-1")
	})
	if rec2.Code != http.StatusOK || !cap2.reached {
		t.Fatalf("strict primary key broken: status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	cap3, rec3 := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer sk-live-3")
	})
	if rec3.Code != http.StatusUnauthorized || cap3.reached {
		t.Fatalf("strict unknown key: status=%d reached=%v", rec3.Code, cap3.reached)
	}
	if !strings.Contains(rec3.Body.String(), "invalid API key") {
		t.Fatalf("strict unknown key body: %s", rec3.Body.String())
	}
}

// authcScenarioHeaderStatic: header mode accepts the static apiKey;
// oracle: x-api-key is converted to Authorization then removed.
func authcScenarioHeaderStatic(t *testing.T) {
	mw := newTestAuthMiddleware(newGatewayConfig("header", "sk-live-1", ""), nil)

	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer sk-live-1")
		authcSpoof(r)
	})
	if rec.Code != http.StatusOK || !cap.reached {
		t.Fatalf("header static key: status=%d reached=%v body=%s", rec.Code, cap.reached, rec.Body.String())
	}
	authcAssertIdentity(t, cap.header, nil)

	cap2, rec2 := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("x-api-key", "sk-live-1")
	})
	if rec2.Code != http.StatusOK || !cap2.reached {
		t.Fatalf("x-api-key conversion: status=%d reached=%v body=%s", rec2.Code, cap2.reached, rec2.Body.String())
	}
	if got := cap2.header.Get("Authorization"); got != "Bearer sk-live-1" {
		t.Errorf("Authorization after x-api-key conversion = %q", got)
	}
	if got := cap2.header.Get("x-api-key"); got != "" {
		t.Errorf("x-api-key leaked upstream: %q", got)
	}
}

// authcScenarioHeaderFallback: header mode accepts the fallback key when
// the static key does not match.
func authcScenarioHeaderFallback(t *testing.T) {
	mw := newTestAuthMiddleware(newGatewayConfig("header", "sk-live-1", "sk-live-2"), nil)
	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer sk-live-2")
		authcSpoof(r)
	})
	if rec.Code != http.StatusOK || !cap.reached {
		t.Fatalf("header fallback key: status=%d reached=%v body=%s", rec.Code, cap.reached, rec.Body.String())
	}
	authcAssertIdentity(t, cap.header, nil)
}

// authcScenarioDefaultFallback: an unknown mode takes the default branch
// and accepts the fallback key; oracle: unknown keys stay fail-closed 401
// under the same unknown mode.
func authcScenarioDefaultFallback(t *testing.T) {
	mw := newTestAuthMiddleware(newGatewayConfig("enterprise", "sk-live-1", "sk-live-2"), nil)
	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer sk-live-2")
		authcSpoof(r)
	})
	if rec.Code != http.StatusOK || !cap.reached {
		t.Fatalf("default-mode fallback key: status=%d reached=%v body=%s", rec.Code, cap.reached, rec.Body.String())
	}
	authcAssertIdentity(t, cap.header, nil)

	cap2, rec2 := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer sk-unknown")
	})
	if rec2.Code != http.StatusUnauthorized || cap2.reached {
		t.Fatalf("default-mode unknown key: status=%d reached=%v", rec2.Code, cap2.reached)
	}
}

// authcScenarioAgentIdentity: a resolved agent principal is propagated as
// X-Agent-Id with the org; every other trusted header is gone; the
// principal and its empty locked label set are exact.
func authcScenarioAgentIdentity(t *testing.T) {
	mw := newTestAuthMiddleware(newGatewayConfig("header", "", ""), authcResolver())
	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+authcAgentToken)
		authcSpoof(r)
	})
	authcAssertPass(t, "agent identity", cap, rec)
	authcAssertIdentity(t, cap.header, map[string]string{
		"X-Agent-Id": "agt-77",
		"X-Org-Id":   "org-agent-9",
	})
	if !cap.hasP || cap.principal.AgentID != "agt-77" || cap.principal.APIKeyID != "" {
		t.Fatalf("agent principal = %+v", cap.principal)
	}
	if len(cap.sources) != 1 || cap.sources[0].Name != "key" {
		t.Fatalf("key label sources = %+v", cap.sources)
	}
	// Agent keys carry no labels and no lock flag (agent_keys has no locked
	// column): the source must hold exactly the empty set (not nil), so
	// policy matching sees a defined label set.
	assert.Equal(t, labels.Set{}, cap.sources[0].Labels, "agent key label source must carry the empty set")
}

// authcScenarioUserIdentity: a resolved personal key propagates X-User-Id,
// X-Org-Id and X-API-Key-Id exactly; key labels ride the locked "key"
// source like production policy expects.
func authcScenarioUserIdentity(t *testing.T) {
	mw := newTestAuthMiddleware(newGatewayConfig("header", "", ""), authcResolver())
	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+authcUserToken)
		authcSpoof(r)
	})
	authcAssertPass(t, "user identity", cap, rec)
	authcAssertIdentity(t, cap.header, map[string]string{
		"X-Org-Id":     "org-user-7",
		"X-API-Key-Id": "key-11",
		"X-User-Id":    "usr-9001",
	})
	// UserID flows to handlers only via X-User-Id; the gateway principal
	// struct does not carry it.
	authcAssertUserPrincipal(t, cap)
	assert.Equal(t, labels.Set{"env": "prod"}, cap.sources[0].Labels, "resolved key labels must ride the locked source")
}

// authcAssertUserPrincipal pins the resolved personal-key principal: the
// key id, session mint/usage grants and the single locked "key" source.
func authcAssertUserPrincipal(t *testing.T, cap *authcCapture) {
	t.Helper()
	if !cap.hasP || cap.principal.APIKeyID != "key-11" ||
		!cap.principal.CanMintSessions || !cap.principal.CanReadUsage {
		t.Fatalf("personal principal = %+v", cap.principal)
	}
	if len(cap.sources) != 1 || cap.sources[0].Name != "key" || !cap.sources[0].Locked {
		t.Fatalf("key label source = %+v", cap.sources)
	}
}

// authcScenarioSessionIdentity: session keys carry the full principal
// (mint/cost caps, expiry, parent + session label sources) and the whole
// recipient identity (parent key, team, user, session key) from the
// resolver — never from the client.
func authcScenarioSessionIdentity(t *testing.T) {
	mw := newTestAuthMiddleware(newGatewayConfig("header", "", ""), authcResolver())
	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+authcSessionToken)
		authcSpoof(r)
	})
	authcAssertPass(t, "session identity", cap, rec)
	authcAssertIdentity(t, cap.header, map[string]string{
		"X-Org-Id":         "org-sess-3",
		"X-Session-Key-Id": "sess-9",
		"X-API-Key-Id":     "key-11",
		"X-Team-Id":        "team-5",
		"X-User-Id":        "usr-9001",
	})
	authcAssertSessionPrincipal(t, cap)
	authcAssertSessionCaps(t, cap)
	assert.Equal(t, labels.Set{"tier": "gold"}, cap.sources[0].Labels)
	assert.Equal(t, labels.Set{"scope": "chat"}, cap.sources[1].Labels)
}

// authcAssertSessionPrincipal pins the session principal shape: the session
// key id plus the locked parent "key" and "session" label sources.
func authcAssertSessionPrincipal(t *testing.T, cap *authcCapture) {
	t.Helper()
	if !cap.hasP || cap.principal.SessionKeyID != "sess-9" {
		t.Fatalf("session principal = %+v", cap.principal)
	}
	if len(cap.sources) != 2 {
		t.Fatalf("session label sources = %+v", cap.sources)
	}
	if cap.sources[0].Name != "key" || !cap.sources[0].Locked {
		t.Fatalf("parent key source = %+v", cap.sources[0])
	}
	if cap.sources[1].Name != "session" || !cap.sources[1].Locked {
		t.Fatalf("session source = %+v", cap.sources[1])
	}
}

// authcAssertSessionCaps pins the mint/cost caps, expiry and the zero
// (NULL) parent-key expiry.
func authcAssertSessionCaps(t *testing.T, cap *authcCapture) {
	t.Helper()
	if cap.principal.SessionMaxTokens == nil || *cap.principal.SessionMaxTokens != 1234 {
		t.Fatalf("SessionMaxTokens = %v", cap.principal.SessionMaxTokens)
	}
	if cap.principal.SessionMaxCostUSD == nil || *cap.principal.SessionMaxCostUSD != 2.5 {
		t.Fatalf("SessionMaxCostUSD = %v", cap.principal.SessionMaxCostUSD)
	}
	if cap.principal.SessionExpiresAt.Before(time.Now()) {
		t.Fatalf("SessionExpiresAt = %v", cap.principal.SessionExpiresAt)
	}
	if !cap.principal.KeyExpiresAt.IsZero() {
		t.Fatalf("KeyExpiresAt = %v, want zero (NULL parent expiry)", cap.principal.KeyExpiresAt)
	}
}

// authcScenarioResolveFail: a generic resolver failure in header mode (no
// static key) and in strict mode (valid static key) must 401 "org
// resolution failed" and never reach the downstream handler.
func authcScenarioResolveFail(t *testing.T) {
	headerMW := newTestAuthMiddleware(newGatewayConfig("header", "", ""), authcFailingResolver())
	cap, rec := authcReq(t, headerMW, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+auth.PersonalKeyPrefix+"00000000000000000000000000000000")
	})
	if rec.Code != http.StatusUnauthorized || cap.reached {
		t.Fatalf("header resolve-fail: status=%d reached=%v body=%s", rec.Code, cap.reached, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "org resolution failed") {
		t.Fatalf("header resolve-fail body: %s", rec.Body.String())
	}

	strictMW := newTestAuthMiddleware(newGatewayConfig("strict", "sk-live-1", ""), authcFailingResolver())
	cap2, rec2 := authcReq(t, strictMW, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer sk-live-1")
	})
	if rec2.Code != http.StatusUnauthorized || cap2.reached {
		t.Fatalf("strict resolve-fail: status=%d reached=%v body=%s", rec2.Code, cap2.reached, rec2.Body.String())
	}
	if !strings.Contains(rec2.Body.String(), "org resolution failed") {
		t.Fatalf("strict resolve-fail body: %s", rec2.Body.String())
	}
}

// authcScenarioOrgIsolation: two personal keys resolve to disjoint orgs on
// one middleware. The pool dispatches on the key hash — never on call
// order — so a revisit of key A must observe A's identity again; each
// request carries exactly its own identity and principal, and a third key
// fails closed.
func authcScenarioOrgIsolation(t *testing.T) {
	tokA := auth.PersonalKeyPrefix + "aaaa1111aaaa1111aaaa1111aaaa1111"
	tokB := auth.PersonalKeyPrefix + "bbbb2222bbbb2222bbbb2222bbbb2222"
	pool := &authcPool{fn: func(query string, args ...any) pgx.Row {
		hash, _ := args[0].(string)
		if strings.Contains(query, "api_keys") && !strings.Contains(query, "session_keys") {
			switch hash {
			case authcKeyHash(tokA):
				return authcAPIKeyRow("key-a1", "org-aaa", "usr-a")
			case authcKeyHash(tokB):
				return authcAPIKeyRow("key-b2", "org-bbb", "usr-b")
			}
		}
		return authcFailRow()
	}}
	resolver := auth.NewResolver(pool, &mockRedisForGateway{}, 300, nil)
	mw := newTestAuthMiddleware(newGatewayConfig("header", "", ""), resolver)

	steps := []struct {
		tag, tok, org, key, user string
	}{
		{"org aaa", tokA, "org-aaa", "key-a1", "usr-a"},
		{"org bbb", tokB, "org-bbb", "key-b2", "usr-b"},
		{"org aaa revisit", tokA, "org-aaa", "key-a1", "usr-a"},
	}
	for _, step := range steps {
		cap, rec := authcReq(t, mw, func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+step.tok)
			authcSpoof(r)
		})
		authcAssertPass(t, step.tag, cap, rec)
		authcAssertIdentity(t, cap.header, map[string]string{
			"X-Org-Id":     step.org,
			"X-API-Key-Id": step.key,
			"X-User-Id":    step.user,
		})
		if !cap.hasP || cap.principal.APIKeyID != step.key {
			t.Fatalf("%s: principal = %+v, want APIKeyID %s", step.tag, cap.principal, step.key)
		}
	}

	capC, recC := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+auth.PersonalKeyPrefix+"cccc3333cccc3333cccc3333cccc3333")
	})
	authcAssertDeny(t, "denied identity", capC, recC, http.StatusUnauthorized, "org resolution failed")
}

// authcScenarioGwAdapterFunc: the gateway adapter installs the shared
// middleware behind gw.auth; a resolved personal key flows through the
// adapter with the exact recipient identity, an unknown key fails closed
// before next.
func authcScenarioGwAdapterFunc(t *testing.T) {
	gw := &gateway{}
	gw.auth = newTestAuthMiddleware(newGatewayConfig("header", "", ""), authcResolver())

	cap, next := authcNext()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer "+authcUserToken)
	authcSpoof(req)
	rec := httptest.NewRecorder()
	gw.authMiddlewareFunc(next).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !cap.reached {
		t.Fatalf("adapter passthrough: status=%d reached=%v body=%s", rec.Code, cap.reached, rec.Body.String())
	}
	authcAssertIdentity(t, cap.header, map[string]string{
		"X-Org-Id":     "org-user-7",
		"X-API-Key-Id": "key-11",
		"X-User-Id":    "usr-9001",
	})

	cap2, next2 := authcNext()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req2.Header.Set("Authorization", "Bearer "+auth.PersonalKeyPrefix+"ffffffffffffffffffffffffffffffff")
	rec2 := httptest.NewRecorder()
	gw.authMiddlewareFunc(next2).ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized || cap2.reached {
		t.Fatalf("adapter deny: status=%d reached=%v", rec2.Code, cap2.reached)
	}
}

// authcScenarioLastUsedTracker: a resolved personal key records
// api_keys.last_used_at off the request path. The worker's UPDATE is gated
// at the store: the request must answer 200 while the write is still
// pending, and after release exactly one flush lands carrying the
// resolved key id and the api_keys.last_used_at UPDATE statement.
func authcScenarioLastUsedTracker(t *testing.T) {
	store := &authcExecStore{
		release: make(chan struct{}),
		written: make(chan struct{}, 4),
	}
	closeRelease := sync.OnceFunc(func() { close(store.release) })

	// Defer order matters — release runs before tracker.Close (LIFO), so a
	// failure between request and release cannot hang the worker drain.
	tracker := auth.NewLastUsedTracker(context.Background(), store, 128, 1, time.Minute)
	defer tracker.Close()
	defer closeRelease()
	mw := newTestAuthMiddleware(newGatewayConfig("header", "", ""), authcResolver())
	mw.SetLastUsedTracker(tracker)

	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+authcUserToken)
		authcSpoof(r)
	})
	authcAssertPass(t, "last-used request", cap, rec)
	authcAssertIdentity(t, cap.header, map[string]string{
		"X-Org-Id":     "org-user-7",
		"X-API-Key-Id": "key-11",
		"X-User-Id":    "usr-9001",
	})
	// Gated write (or not yet dequeued) while the request already answered:
	// usage tracking never blocks the request path.
	if n := len(store.statements()); n != 0 {
		t.Fatalf("statements recorded before release = %d, want 0", n)
	}

	closeRelease() // let the worker's UPDATE complete
	select {
	case <-store.written:
	case <-time.After(5 * time.Second):
		t.Fatal("last_used_at write never flushed after release")
	}
	assert.Equal(t, []string{"UPDATE api_keys SET last_used_at = now() WHERE id = ANY($1)"},
		store.statements(), "the tracker must write the api_keys.last_used_at UPDATE")
	assert.Equal(t, [][]string{{"key-11"}}, store.batches(),
		"the resolved key id must flush exactly once, in one batch")
}

// authcScenarioLowercaseBearer: a lowercase bearer scheme is accepted
// after the canonical prefix misses; boundary oracle: a non-Bearer scheme
// (Basic) never matches a static key and fails closed.
func authcScenarioLowercaseBearer(t *testing.T) {
	mw := newTestAuthMiddleware(newGatewayConfig("header", "sk-live-1", ""), nil)
	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "bearer sk-live-1")
		authcSpoof(r)
	})
	if rec.Code != http.StatusOK || !cap.reached {
		t.Fatalf("lowercase bearer: status=%d reached=%v body=%s", rec.Code, cap.reached, rec.Body.String())
	}
	authcAssertIdentity(t, cap.header, nil)

	cap2, rec2 := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
	})
	if rec2.Code != http.StatusUnauthorized || cap2.reached {
		t.Fatalf("basic scheme: status=%d reached=%v", rec2.Code, cap2.reached)
	}
	if !strings.Contains(rec2.Body.String(), "invalid API key") {
		t.Fatalf("basic scheme body: %s", rec2.Body.String())
	}
}

// authcScenarioDefaultStaticKey: the default (unknown) mode accepts the
// primary static key with the same spoof hygiene as the named modes.
func authcScenarioDefaultStaticKey(t *testing.T) {
	mw := newTestAuthMiddleware(newGatewayConfig("enterprise", "sk-live-1", "sk-live-2"), nil)
	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer sk-live-1")
		authcSpoof(r)
	})
	if rec.Code != http.StatusOK || !cap.reached {
		t.Fatalf("default-mode primary key: status=%d reached=%v body=%s", rec.Code, cap.reached, rec.Body.String())
	}
	authcAssertIdentity(t, cap.header, nil)
}

// authcScenarioKeyExpiredCode: an expired api key resolves to
// auth.ErrKeyExpired and the middleware answers 401 with the stable
// key_expired code (machine-readable), never reaching next. The envelope
// literals are pinned (not read from the production error package) so a
// rename fails this contract instead of following it.
func authcScenarioKeyExpiredCode(t *testing.T) {
	mw := newTestAuthMiddleware(newGatewayConfig("header", "", ""), authcExpiredResolver())
	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+authcUserToken)
	})
	if rec.Code != http.StatusUnauthorized || cap.reached {
		t.Fatalf("expired key: status=%d reached=%v", rec.Code, cap.reached)
	}
	var doc struct {
		Error struct {
			Type    string  `json:"type"`
			Code    *string `json:"code"`
			Message string  `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("expired key body is not the error envelope: %v (body=%s)", err, rec.Body.String())
	}
	if doc.Error.Type != "authentication_error" {
		t.Fatalf("expired key type = %q, want the literal \"authentication_error\"", doc.Error.Type)
	}
	if doc.Error.Code == nil || *doc.Error.Code != "key_expired" {
		t.Fatalf("expired key code = %v, want \"key_expired\"", doc.Error.Code)
	}
	if !strings.Contains(strings.ToLower(doc.Error.Message), "expire") {
		t.Fatalf("expired key message = %q", doc.Error.Message)
	}
}

// authcScenarioDefaultResolveFail: an unknown auth mode treats a resolver
// failure as fail-closed "org resolution failed" (the same wire contract
// as header/strict), never reaching next.
func authcScenarioDefaultResolveFail(t *testing.T) {
	mw := newTestAuthMiddleware(newGatewayConfig("enterprise", "", ""), authcFailingResolver())
	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+authcUserToken)
	})
	if rec.Code != http.StatusUnauthorized || cap.reached {
		t.Fatalf("default-mode resolve-fail: status=%d reached=%v", rec.Code, cap.reached)
	}
	if !strings.Contains(rec.Body.String(), "org resolution failed") {
		t.Fatalf("default-mode resolve-fail body: %s", rec.Body.String())
	}
}

// --- auth_jwt.go scenarios -------------------------------------------------------

// authcScenarioJWTParseFailAfterKeys: with the key set cached (keys()
// succeeds), a compact token whose signature segment is not base64url
// fails inside ParseSigned → 401 signature + metric emission.
func authcScenarioJWTParseFailAfterKeys(t *testing.T) {
	k := mustRSAJWK(t, "k1")
	srv := newJWKSServer(t, k)
	a := newTestJWTAuth(t, srv, nil)
	if err := a.cache.refreshSync(context.Background()); err != nil {
		t.Fatalf("prime cache: %v", err)
	}

	hdr, err := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1"})
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	tok := base64.RawURLEncoding.EncodeToString(hdr) +
		"." + base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://idp.example"}`)) +
		"." + "!!not-base64url!!"

	before := jwtErrors("signature")
	_, err = a.Authenticate(context.Background(), tok)
	ae, ok := err.(*jwtAuthError)
	if !ok {
		t.Fatalf("want *jwtAuthError, got %v", err)
	}
	if ae.status != http.StatusUnauthorized || ae.reason != "signature" {
		t.Fatalf("badsig-segment error = %d/%q", ae.status, ae.reason)
	}
	if n := jwtErrors("signature"); n != before+1 {
		t.Fatalf("gateway_jwt_errors_total{signature} = %v, want exactly %v", n, before+1)
	}
}

// authcScenarioClaimsString: the empty-name contract plus trim/non-string/
// missing exactness of claimsString.
func authcScenarioClaimsString(t *testing.T) {
	if got := claimsString(nil, ""); got != "" {
		t.Fatalf(`claimsString(nil, "") = %q, want ""`, got)
	}
	assert.Equal(t, "x", claimsString(map[string]any{"org": "  x  "}, "org"), "values must trim")
	assert.Equal(t, "", claimsString(map[string]any{"n": 42}, "n"), "non-string claims read as empty")
	assert.Equal(t, "", claimsString(map[string]any{}, "missing"), "missing claims read as empty")
}

// authcScenarioJWKSUnknownKidFresh: an empty cache, a fresh fetch that
// succeeds, and a kid the fetched set does not carry → exactly one fetch,
// 401 unknown_kid.
func authcScenarioJWKSUnknownKidFresh(t *testing.T) {
	k := mustRSAJWK(t, "k1")
	srv := newJWKSServer(t, k)
	a := newTestJWTAuth(t, srv, nil)

	_, err := a.Authenticate(context.Background(), authcUnsignedToken(t, "ghost-9"))
	ae, ok := err.(*jwtAuthError)
	if !ok {
		t.Fatalf("want *jwtAuthError, got %v", err)
	}
	if ae.status != http.StatusUnauthorized || ae.reason != "unknown_kid" {
		t.Fatalf("unknown-kid error = %d/%q", ae.status, ae.reason)
	}
	if got := srv.fetchCount(); got != 1 {
		t.Fatalf("fetches = %d, want exactly 1 inline rotation fetch", got)
	}
}

// authcScenarioNextRefresh: nil jitter or a non-positive TTL falls back to
// the bare TTL; a TTL whose jitter budget floors to zero does the same; a
// positive budget adds the jitter term.
func authcScenarioNextRefresh(t *testing.T) {
	c := newJWKSCache("https://authc.invalid/jwks", fuzzDiscardLogger())
	t0 := time.Unix(1700000000, 0).UTC()

	c.jitter = nil
	assert.Equal(t, t0.Add(jwtJWKSTTL), c.nextRefresh(t0), "nil jitter must fall back to the bare TTL")

	c.jitter = func(int) int { return 7 }
	c.ttl = 0
	assert.Equal(t, t0, c.nextRefresh(t0), "non-positive TTL must fall back to the bare TTL")

	c.ttl = 9 * time.Nanosecond // int(0.9) floors to 0 → no jitter budget
	assert.Equal(t, t0.Add(9*time.Nanosecond), c.nextRefresh(t0), "floor-zero jitter budget must fall back to the bare TTL")

	// The stub pins the budget it is given (10% of the 100ns TTL) before
	// injecting the fixed 7ns term, so a budget regression fails here.
	c.jitter = func(n int) int {
		if n != 10 {
			t.Fatalf("jitter budget n = %d, want 10 (10%% of the 100ns TTL)", n)
		}
		return 7
	}
	c.ttl = 100 * time.Nanosecond
	assert.Equal(t, t0.Add(107*time.Nanosecond), c.nextRefresh(t0), "positive budget must add the injected jitter")
}

// authcScenarioStaleRotationWindow: pins the concurrent-rotation window the
// stale-serve arms exist for. scheduleRefresh releases fetchMu BEFORE
// c.store (the store needs only c.mu), so a freshly fetched set can land
// while another fetcher still holds fetchMu; that fetcher's inline fetch
// fails and its post-failure peek sees the live rotated set — serving
// stale instead of failing closed. The scripted gate makes the
// interleaving deterministic.
func authcScenarioStaleRotationWindow(t *testing.T) {
	kx := mustRSAJWK(t, "kx")
	gate, closeGate := authcOnceGate()
	t.Cleanup(closeGate)
	out := authcJWKSOutcome{status: http.StatusInternalServerError, body: "{}", gate: gate}
	srv := authcNewScriptedJWKS(t, out)
	c := newJWKSCache(srv.url(), fuzzDiscardLogger())

	type keysResult struct {
		ks  []jose.JSONWebKey
		err error
	}
	ch := make(chan keysResult, 1)
	go func() {
		ks, err := c.keys(context.Background(), "kx")
		ch <- keysResult{ks: ks, err: err}
	}()

	srv.waitEntered(t)                                            // fetcher parked inside the gated fetch, holding fetchMu
	c.store(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{kx.pub}}) // the rotation lands
	closeGate()                                                   // the inline fetch now fails with 500

	var res keysResult
	select {
	case res = <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("stale-serve lookup never finished")
	}
	if res.err != nil {
		t.Fatalf("stale serve after concurrent rotation: %v", res.err)
	}
	if len(res.ks) != 1 || res.ks[0].KeyID != "kx" {
		t.Fatalf("stale serve keys = %+v, want exactly the rotated-in kx", res.ks)
	}
	if got := srv.count(); got != 1 {
		t.Fatalf("fetches = %d, want exactly the one (failed) inline fetch", got)
	}
}

// authcScenarioSingleFlight: scheduleRefresh is single-flight. With a real
// background refresh parked at the transport (fetchMu held,
// refreshRunning set), a due cached lookup still serves the old key
// before the refresh lands, a duplicate schedule attempt is a no-op, and
// after release exactly one refresh happened and the distinct rotated
// key is installed in place of the old one.
func authcScenarioSingleFlight(t *testing.T) {
	kold := mustRSAJWK(t, "kold")
	krot := mustRSAJWK(t, "krot")
	gate, closeGate := authcOnceGate()
	t.Cleanup(closeGate)
	srv := authcNewScriptedJWKS(t,
		authcJWKSOutcome{status: http.StatusOK, body: authcJWKSBody(t, kold.pub)},             // prime
		authcJWKSOutcome{status: http.StatusOK, body: authcJWKSBody(t, krot.pub), gate: gate}, // the gated refresh
	)
	c := newJWKSCache(srv.url(), fuzzDiscardLogger())
	ctx := context.Background()

	if err := c.refreshSync(ctx); err != nil {
		t.Fatalf("prime cache: %v", err)
	}
	// Age the refresh deadline into the past while keeping the set live.
	c.mu.Lock()
	c.refreshDue = time.Now().Add(-time.Minute)
	c.mu.Unlock()

	// The due lookup must return the cached key immediately, before the
	// background refresh it schedules finishes (that refresh is parked at
	// the server).
	ks, err := c.keys(ctx, "kold")
	if err != nil {
		t.Fatalf("cached lookup during refresh: %v", err)
	}
	if len(ks) != 1 || ks[0].KeyID != "kold" {
		t.Fatalf("cached keys during refresh = %+v, want exactly the stale kold", ks)
	}
	srv.waitEntered(t) // the scheduled refresh is genuinely parked in-flight
	if !c.refreshRunning.Load() {
		t.Fatal("gated refresh must hold refreshRunning while parked")
	}

	// A duplicate schedule attempt races the real in-flight refresh: the
	// CAS must fail, spawning no second fetch and touching no flag.
	c.scheduleRefresh(ctx)

	closeGate() // release: exactly one refresh completes
	authcWaitRefreshDone(t, c)
	if got := srv.count(); got != 2 {
		t.Fatalf("fetches = %d, want prime + exactly one background refresh", got)
	}
	c.mu.RLock()
	haveRot := len(c.set.Key("krot"))
	haveOld := len(c.set.Key("kold"))
	c.mu.RUnlock()
	if haveRot != 1 || haveOld != 0 {
		t.Fatalf("installed set after refresh: krot=%d kold=%d, want the distinct rotated key only", haveRot, haveOld)
	}
}

// authcScenarioBgRefreshFailure: a failing background refresh logs (non-nil
// logger), keeps the stale set serving without any further fetch, and
// resets the running flag.
func authcScenarioBgRefreshFailure(t *testing.T) {
	kold := mustRSAJWK(t, "kold")
	srv := authcNewScriptedJWKS(t,
		authcJWKSOutcome{status: http.StatusOK, body: authcJWKSBody(t, kold.pub)},
		authcJWKSOutcome{status: http.StatusInternalServerError, body: "{}"},
	)
	c := newJWKSCache(srv.url(), fuzzDiscardLogger())
	ctx := context.Background()

	if err := c.refreshSync(ctx); err != nil {
		t.Fatalf("prime cache: %v", err)
	}
	c.scheduleRefresh(ctx) // goroutine consumes the 500 outcome
	authcWaitRefreshDone(t, c)
	if got := srv.count(); got != 2 {
		t.Fatalf("fetches = %d, want prime + one failed background refresh", got)
	}

	// The stale cache is still the source of truth: kold serves without any
	// extra fetch.
	ks, err := c.keys(ctx, "kold")
	if err != nil {
		t.Fatalf("stale serve after failed refresh: %v", err)
	}
	if len(ks) != 1 || ks[0].KeyID != "kold" {
		t.Fatalf("stale keys = %+v", ks)
	}
	if got := srv.count(); got != 2 {
		t.Fatalf("stale serve fetched: %d", got)
	}
}

// authcScenarioJWTMiddlewareOracles: serveJWT fork oracles — a verified
// token reaches next with the exact org header and the locked key label
// source (labels + policy key list exact); the exported Authenticate
// returns the exact principal; the same token arrives via x-api-key
// conversion; expired and missing credentials fail closed at the fork
// with the exact wire body and error-reason emission.
func authcScenarioJWTMiddlewareOracles(t *testing.T) {
	k := mustRSAJWK(t, "kmw")
	srv := newJWKSServer(t, k)
	a := newTestJWTAuth(t, srv, nil)
	mw := jwtMiddleware(a)

	claims := baseClaims()
	claims["key_labels"] = map[string]any{"env": "prod"}
	happy := signToken(t, k, claims)

	p, err := a.Authenticate(context.Background(), happy)
	if err != nil {
		t.Fatalf("Authenticate(happy) = %v, want success", err)
	}
	if p == nil || p.OrgID != "org-42" || p.Subject != "svc-account-1" {
		t.Fatalf("Authenticate principal = %+v, want org-42/svc-account-1", p)
	}
	assert.Equal(t, labels.Set{"env": "prod"}, p.KeyLabels, "Authenticate must surface the key_labels claim")

	cap, rec := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+happy)
		authcSpoof(r)
	})
	authcAssertPass(t, "jwt happy", cap, rec)
	authcAssertIdentity(t, cap.header, map[string]string{"X-Org-Id": "org-42"})
	// Policy matching sees key and value when they differ: env=prod.
	authcAssertJWTLabelSource(t, cap, labels.Set{"env": "prod"}, []string{"env", "prod"})

	capX, recX := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("x-api-key", happy)
		authcSpoof(r)
	})
	authcAssertPass(t, "jwt via x-api-key", capX, recX)
	authcAssertIdentity(t, capX.header, map[string]string{"X-Org-Id": "org-42"})
	authcAssertJWTLabelSource(t, capX, labels.Set{"env": "prod"}, []string{"env", "prod"})

	expired := baseClaims()
	expired["exp"] = time.Now().Add(-2 * time.Minute).Unix()
	before := jwtErrors("expired")
	capE, recE := authcReq(t, mw, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+signToken(t, k, expired))
	})
	authcAssertDeny(t, "jwt expired", capE, recE, http.StatusUnauthorized, "invalid bearer token")
	if n := jwtErrors("expired"); n != before+1 {
		t.Fatalf("gateway_jwt_errors_total{expired} = %v, want exactly %v", n, before+1)
	}

	capM, recM := authcReq(t, mw, func(r *http.Request) {})
	authcAssertDeny(t, "jwt missing", capM, recM, http.StatusUnauthorized, "missing or invalid Authorization header")
}

// authcAssertJWTLabelSource pins the locked "key" label source and the
// principal key labels attached from the verified token: exactly one
// source, carrying exactly want, with exactly the wantKeys policy list.
func authcAssertJWTLabelSource(t *testing.T, cap *authcCapture, want labels.Set, wantKeys []string) {
	t.Helper()
	foundKey := false
	for _, src := range cap.sources {
		if src.Name == "key" {
			if foundKey {
				t.Fatalf("multiple key label sources attached: %+v", cap.sources)
			}
			foundKey = true
			if !src.Locked {
				t.Error("jwt key label source must be locked")
			}
			assert.Equal(t, want, src.Labels, "key label source must carry the token's key_labels claim")
		}
	}
	if !foundKey {
		t.Fatalf("no key label source attached: %+v", cap.sources)
	}
	assert.Equal(t, wantKeys, cap.keyLabels, "principalKeyLabels must expose exactly the claim keys")
}

// authcScenarioJWTErrorContract: jwtAuthErr.Error() is the client-safe
// message; a disabled wiring builds a nil authenticator; an empty OrgClaim
// defaults to org_id.
func authcScenarioJWTErrorContract(t *testing.T) {
	e := jwtAuthErr(http.StatusServiceUnavailable, "jwks_unavailable", "authentication temporarily unavailable")
	if got := e.Error(); got != "authentication temporarily unavailable" {
		t.Fatalf("jwtAuthErr.Error() = %q", got)
	}
	if NewJWTAuthenticator(JWTWiring{}, fuzzDiscardLogger()) != nil {
		t.Fatal("disabled wiring must build a nil authenticator")
	}
	a := NewJWTAuthenticator(JWTWiring{
		JWKSURL:       "http://127.0.0.1:9/jwks",
		Issuer:        "https://idp.example",
		Audience:      "yabanin-gateway",
		KeyLabelClaim: "key_labels",
	}, nil)
	if a == nil {
		t.Fatal("enabled wiring must build an authenticator")
	}
	if got := a.wiring.OrgClaim; got != "org_id" {
		t.Fatalf("default OrgClaim = %q, want org_id", got)
	}
}

// authcScenarioJWTHeaderForm: every malformed compact form fails closed
// before any JWKS traffic; a well-formed header decodes exactly.
func authcScenarioJWTHeaderForm(t *testing.T) {
	b64 := base64.RawURLEncoding.EncodeToString
	notJSON := b64([]byte("not-json"))
	noKid := b64([]byte(`{"alg":"RS256"}`))
	authcAssertBadHeaderForms(t,
		"a.b",          // not three segments
		"a..c",         // empty segment
		"!!.Y.Y",       // header not base64url
		notJSON+".Y.Y", // header not JSON
		noKid+".Y.Y",   // header without kid
	)
	h, ok := decodeJWTHeader(b64([]byte(`{"alg":"ES256","kid":"k9"}`)) + ".Y.Y")
	if !ok || h.Alg != "ES256" || h.Kid != "k9" {
		t.Fatalf("decodeJWTHeader good form = %+v ok=%v", h, ok)
	}

	srv := newJWKSServer(t, mustRSAJWK(t, "k1"))
	a := newTestJWTAuth(t, srv, nil)
	before := jwtErrors("form")
	_, err := a.Authenticate(context.Background(), "not-a-token")
	authcAssertJWTError(t, err, http.StatusUnauthorized, "form")
	if n := jwtErrors("form"); n != before+1 {
		t.Fatalf("gateway_jwt_errors_total{form} = %v, want exactly %v", n, before+1)
	}
	if got := srv.fetchCount(); got != 0 {
		t.Fatalf("form failures must not touch JWKS, fetches = %d", got)
	}
}

// authcAssertBadHeaderForms fails when decodeJWTHeader accepts any token
// shape it must reject.
func authcAssertBadHeaderForms(t *testing.T, toks ...string) {
	t.Helper()
	for _, tok := range toks {
		if _, ok := decodeJWTHeader(tok); ok {
			t.Fatalf("decodeJWTHeader(%q) accepted a malformed form", tok)
		}
	}
}

// authcAssertJWTError pins a Authenticate failure: *jwtAuthError with the
// exact status and reason.
func authcAssertJWTError(t *testing.T, err error, wantStatus int, wantReason string) {
	t.Helper()
	ae, ok := err.(*jwtAuthError)
	if !ok {
		t.Fatalf("want *jwtAuthError, got %v", err)
	}
	if ae.status != wantStatus || ae.reason != wantReason {
		t.Fatalf("jwt error = %d/%q, want %d/%q", ae.status, ae.reason, wantStatus, wantReason)
	}
}

// authcScenarioJWTAlgReject: only RS256/ES256 are allowed; anything else
// (HS256, none) is rejected before any JWKS traffic.
func authcScenarioJWTAlgReject(t *testing.T) {
	srv := newJWKSServer(t, mustRSAJWK(t, "k1"))
	a := newTestJWTAuth(t, srv, nil)
	for _, alg := range []string{"HS256", "none"} {
		before := jwtErrors("alg")
		_, err := a.Authenticate(context.Background(), authcAlgToken(t, alg, "k1"))
		ae, ok := err.(*jwtAuthError)
		if !ok {
			t.Fatalf("alg %s: want *jwtAuthError, got %v", alg, err)
		}
		if ae.status != http.StatusUnauthorized || ae.reason != "alg" {
			t.Fatalf("alg %s error = %d/%q", alg, ae.status, ae.reason)
		}
		if n := jwtErrors("alg"); n != before+1 {
			t.Fatalf("gateway_jwt_errors_total{alg} = %v, want exactly %v", n, before+1)
		}
	}
	if got := srv.fetchCount(); got != 0 {
		t.Fatalf("alg rejects must not touch JWKS, fetches = %d", got)
	}
}

// authcScenarioJWTJWKSUnavailable: with an empty (dead) cache and a failing
// fetch, keys() returns errJWKSUnavailable (logging the failure) and
// Authenticate maps it to 503 jwks_unavailable so clients retry instead of
// re-sending secrets.
func authcScenarioJWTJWKSUnavailable(t *testing.T) {
	srv := authcNewScriptedJWKS(t, authcJWKSOutcome{status: http.StatusInternalServerError, body: "{}"})
	a := NewJWTAuthenticator(JWTWiring{
		JWKSURL:  srv.url(),
		Issuer:   "https://idp.example",
		Audience: "yabanin-gateway",
		OrgClaim: "org_id",
	}, fuzzDiscardLogger())
	if a == nil {
		t.Fatal("authenticator nil")
	}
	a.cache.jitter = func(int) int { return 0 }

	before := jwtErrors("jwks_unavailable")
	_, err := a.Authenticate(context.Background(), authcUnsignedToken(t, "k1"))
	ae, ok := err.(*jwtAuthError)
	if !ok {
		t.Fatalf("want *jwtAuthError, got %v", err)
	}
	if ae.status != http.StatusServiceUnavailable || ae.reason != "jwks_unavailable" {
		t.Fatalf("jwks-unavailable error = %d/%q", ae.status, ae.reason)
	}
	if n := jwtErrors("jwks_unavailable"); n != before+1 {
		t.Fatalf("gateway_jwt_errors_total{jwks_unavailable} = %v, want exactly %v", n, before+1)
	}
	if got := srv.count(); got != 1 {
		t.Fatalf("fetches = %d, want exactly one inline attempt", got)
	}
}

// authcScenarioJWTKeyAlgMismatch: an alg-incompatible JWKS key is skipped
// (alg confusion: an ES256 key never verifies an RS256 token), and
// right-alg wrong-material also fails — both fail closed as signature
// errors.
func authcScenarioJWTKeyAlgMismatch(t *testing.T) {
	served := mustESJWK(t, "kalg")
	srv := newJWKSServer(t, served)
	a := newTestJWTAuth(t, srv, nil)

	rsaTok := signToken(t, mustRSAJWK(t, "kalg"), baseClaims())
	wrongMaterial := mustESJWK(t, "kalg")
	esTok := signToken(t, wrongMaterial, baseClaims())

	for _, tok := range []string{rsaTok, esTok} {
		before := jwtErrors("signature")
		_, err := a.Authenticate(context.Background(), tok)
		ae, ok := err.(*jwtAuthError)
		if !ok {
			t.Fatalf("want *jwtAuthError, got %v", err)
		}
		if ae.status != http.StatusUnauthorized || ae.reason != "signature" {
			t.Fatalf("key/alg mismatch error = %d/%q", ae.status, ae.reason)
		}
		if n := jwtErrors("signature"); n != before+1 {
			t.Fatalf("gateway_jwt_errors_total{signature} = %v, want exactly %v", n, before+1)
		}
	}
	if got := srv.fetchCount(); got != 1 {
		t.Fatalf("fetches = %d, want exactly one (kid cached afterwards)", got)
	}
}

// authcScenarioJWTClaimsFailures: every claim-rejection arm maps to 401
// with its exact reason (pinned as the wire/metric contract) and exactly
// one metric emission.
func authcScenarioJWTClaimsFailures(t *testing.T) {
	k := mustRSAJWK(t, "k1")
	srv := newJWKSServer(t, k)
	a := newTestJWTAuth(t, srv, nil)

	future := time.Now().Add(10 * time.Minute).Unix()
	cases := []struct {
		name   string
		mutate func(map[string]any)
		reason string
	}{
		{"missing org claim", func(c map[string]any) { delete(c, "org_id") }, "org_claim"},
		{"missing exp", func(c map[string]any) { delete(c, "exp") }, "missing_exp"},
		{"wrong issuer", func(c map[string]any) { c["iss"] = "https://evil.example" }, "issuer"},
		{"wrong audience", func(c map[string]any) { c["aud"] = "someone-else" }, "audience"},
		{"not yet valid nbf", func(c map[string]any) { c["nbf"] = future }, "not_yet_valid"},
		{"issued in the future", func(c map[string]any) { c["iat"] = future }, "not_yet_valid"},
	}
	for _, tc := range cases {
		claims := baseClaims()
		tc.mutate(claims)
		before := jwtErrors(tc.reason)
		_, err := a.Authenticate(context.Background(), signToken(t, k, claims))
		ae, ok := err.(*jwtAuthError)
		if !ok {
			t.Fatalf("%s: want *jwtAuthError, got %v", tc.name, err)
		}
		if ae.status != http.StatusUnauthorized || ae.reason != tc.reason {
			t.Fatalf("%s: error = %d/%q, want 401/%q", tc.name, ae.status, ae.reason, tc.reason)
		}
		if n := jwtErrors(tc.reason); n != before+1 {
			t.Fatalf("%s: gateway_jwt_errors_total{%s} = %v, want exactly %v", tc.name, tc.reason, n, before+1)
		}
	}
	if got := srv.fetchCount(); got != 1 {
		t.Fatalf("fetches = %d, want exactly one (kid stays cached)", got)
	}
}

// authcScenarioJWTKeyMatchesAlg: with no explicit key alg the material
// decides (RSA→RS256, EC P-256→ES256, anything else never matches); an
// enc-use key is rejected outright.
func authcScenarioJWTKeyMatchesAlg(t *testing.T) {
	rsaNoAlg := mustRSAJWK(t, "kr").pub
	rsaNoAlg.Algorithm = ""
	esNoAlg := mustESJWK(t, "ke").pub
	esNoAlg.Algorithm = ""
	encKey := mustRSAJWK(t, "kenc").pub
	encKey.Use = "enc"
	octKey := jose.JSONWebKey{Key: []byte("0123456789abcdef0123456789abcdef"), KeyID: "koct", Use: "sig"}

	if keyMatchesAlg(&encKey, "RS256") {
		t.Fatal("enc-use key must never match")
	}
	assert.True(t, keyMatchesAlg(&rsaNoAlg, "RS256"))
	assert.False(t, keyMatchesAlg(&rsaNoAlg, "ES256"))
	assert.True(t, keyMatchesAlg(&esNoAlg, "ES256"))
	assert.False(t, keyMatchesAlg(&esNoAlg, "RS256"))
	assert.False(t, keyMatchesAlg(&octKey, "RS256"))
}

// authcScenarioJWTClaimsLabels: the key-label claim accepts string / []any
// shapes, trims, drops non-strings and empties, and yields nil when
// nothing usable remains (a malformed claim narrows nothing and fails
// nothing).
func authcScenarioJWTClaimsLabels(t *testing.T) {
	extra := map[string]any{
		"blank": "   ",
		"prod":  "  prod  ",
		"arr":   []any{" team-a ", "", 42, "prod"},
	}
	if got := claimsLabels(extra, ""); got != nil {
		t.Fatalf("claimsLabels(empty name) = %v, want nil", got)
	}
	if got := claimsLabels(extra, "missing"); got != nil {
		t.Fatalf("claimsLabels(absent claim) = %v, want nil", got)
	}
	assert.Equal(t, labels.Set{"prod": "prod"}, claimsLabels(extra, "prod"), "string labels must trim")
	assert.Equal(t, labels.Set{"team-a": "team-a", "prod": "prod"}, claimsLabels(extra, "arr"),
		"array labels must trim and drop non-strings")
	if got := claimsLabels(extra, "blank"); got != nil {
		t.Fatalf("claimsLabels(whitespace-only) = %v, want nil", got)
	}
}

// authcScenarioJWKSDoubleCheckHit: a miss parks on fetchMu; while parked, a
// concurrent rotation stores the requested kid and the
// double-check peek after acquiring fetchMu serves it with zero fetches.
// Determinism: the goroutine's first peek runs under a clock pinned past
// max-stale (any set reads aged-out), so it always misses regardless of
// when the rotation lands; fetchMu is held until the rotation is in.
func authcScenarioJWKSDoubleCheckHit(t *testing.T) {
	srv := newJWKSServer(t, mustRSAJWK(t, "krot")) // must never be fetched
	c := newJWKSCache(srv.srv.URL, fuzzDiscardLogger())
	c.jitter = func(int) int { return 0 }

	peeked := make(chan struct{})
	var clockMu sync.Mutex
	calls := 0
	c.now = func() time.Time {
		clockMu.Lock()
		calls++
		n := calls
		clockMu.Unlock()
		if n == 1 {
			close(peeked)
			return time.Now().Add(10 * jwtJWKSMaxStale) // aged-out → first peek misses
		}
		return time.Now()
	}

	live := mustRSAJWK(t, "kdc")
	c.fetchMu.Lock()
	type keysResult struct {
		ks  []jose.JSONWebKey
		err error
	}
	ch := make(chan keysResult, 1)
	go func() {
		ks, err := c.keys(context.Background(), "kdc")
		ch <- keysResult{ks: ks, err: err}
	}()
	select {
	case <-peeked: // the goroutine's first (aged-out) peek has run
	case <-time.After(5 * time.Second):
		t.Fatal("first peek never ran — keys() no longer consults the clock")
	}

	c.store(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{live.pub}}) // rotation lands
	c.fetchMu.Unlock()

	var res keysResult
	select {
	case res = <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("double-check lookup never finished")
	}
	if res.err != nil {
		t.Fatalf("double-check serve: %v", res.err)
	}
	if len(res.ks) != 1 || res.ks[0].KeyID != "kdc" {
		t.Fatalf("double-check keys = %+v, want exactly kdc", res.ks)
	}
	if got := srv.fetchCount(); got != 0 {
		t.Fatalf("fetches = %d, want zero (double-check served the rotated set)", got)
	}
}

// authcScenarioJWKSUnknownKidStale: a live cache without the requested kid,
// plus a failing inline fetch, fails closed as unknown_kid (not
// unavailable): the kid is genuinely unknown to the live set.
func authcScenarioJWKSUnknownKidStale(t *testing.T) {
	live := mustRSAJWK(t, "klive")
	srv := authcNewScriptedJWKS(t, authcJWKSOutcome{status: http.StatusInternalServerError, body: "{}"})
	c := newJWKSCache(srv.url(), fuzzDiscardLogger())
	c.jitter = func(int) int { return 0 }
	c.store(&jose.JSONWebKeySet{Keys: []jose.JSONWebKey{live.pub}})

	_, err := c.keys(context.Background(), "ghost-9")
	if !errors.Is(err, errJWKSUnknownKey) {
		t.Fatalf("ghost kid over live cache: %v, want errJWKSUnknownKey", err)
	}
	if got := srv.count(); got != 1 {
		t.Fatalf("fetches = %d, want exactly one failed inline fetch", got)
	}
}

// authcScenarioJWKSFetchErrors: every fetch failure mode, each with its
// wrapped reason (refreshSync surfaces the raw error).
func authcScenarioJWKSFetchErrors(t *testing.T) {
	ctx := context.Background()

	// Invalid URL: the request build fails before any transport.
	cReq := newJWKSCache("http://in valid/jwks", fuzzDiscardLogger())
	authcAssertRefreshErr(t, cReq.refreshSync(ctx), "jwks request")

	// Dead transport: client.Do itself fails, with no dependency on a
	// closed ephemeral port staying unused.
	cDo := newJWKSCache("http://authc.invalid/jwks", fuzzDiscardLogger())
	cDo.client = &http.Client{Transport: authcFailingTransport{}}
	err := cDo.refreshSync(ctx)
	authcAssertRefreshErr(t, err, "jwks fetch")
	if strings.Contains(err.Error(), "status") {
		t.Fatalf("dead transport error must not be a status failure: %v", err)
	}

	// Short body: Content-Length promises 64 bytes, one is written — the
	// client read fails mid-body.
	shortSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "64")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "a")
	}))
	t.Cleanup(shortSrv.Close)
	cRead := newJWKSCache(shortSrv.URL, fuzzDiscardLogger())
	authcAssertRefreshErr(t, cRead.refreshSync(ctx), "jwks read")

	// Status-200 bodies: too large / unparseable / empty key set, consumed
	// from one scripted server in slice order (deterministic).
	srv := authcNewScriptedJWKS(t,
		// The body limit is a wire contract: 1 MiB exactly, so 1 MiB + 2
		// bytes must be rejected.
		authcJWKSOutcome{status: http.StatusOK, body: strings.Repeat("x", (1<<20)+2)},
		authcJWKSOutcome{status: http.StatusOK, body: "not-json"},
		authcJWKSOutcome{status: http.StatusOK, body: `{"keys":[]}`},
	)
	want := []string{"jwks response too large", "jwks parse", "jwks has no keys"}
	for _, reason := range want {
		c := newJWKSCache(srv.url(), fuzzDiscardLogger())
		authcAssertRefreshErr(t, c.refreshSync(ctx), reason)
	}
	if got := srv.count(); got != len(want) {
		t.Fatalf("scripted fetches = %d, want %d", got, len(want))
	}
}

// authcAssertRefreshErr pins a refresh failure: non-nil error whose wrapped
// chain carries the exact fetch reason.
func authcAssertRefreshErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("refresh error = %v, want %q", err, want)
	}
}

// authcScenarioScheduledRefresh: a due live lookup serves the cached key
// synchronously AND schedules exactly one background refresh. The refresh
// is parked at the transport (gate open) while the lookup already answered
// with the old key — proving the serve is not blocked by the refresh — and
// after release exactly one fetch happened and the distinct rotated key is
// installed in place of the old one.
func authcScenarioScheduledRefresh(t *testing.T) {
	ksched := mustRSAJWK(t, "ksched")
	krot := mustRSAJWK(t, "krot")
	gate, closeGate := authcOnceGate()
	t.Cleanup(closeGate)
	srv := authcNewScriptedJWKS(t,
		authcJWKSOutcome{status: http.StatusOK, body: authcJWKSBody(t, ksched.pub)},           // prime
		authcJWKSOutcome{status: http.StatusOK, body: authcJWKSBody(t, krot.pub), gate: gate}, // gated refresh
	)
	c := newJWKSCache(srv.url(), fuzzDiscardLogger())
	c.jitter = func(int) int { return 0 } // deterministic due date
	ctx := context.Background()

	if err := c.refreshSync(ctx); err != nil {
		t.Fatalf("prime cache: %v", err)
	}
	c.mu.Lock()
	c.refreshDue = time.Now().Add(-time.Minute) // due while the set stays live
	c.mu.Unlock()

	ks, err := c.keys(ctx, "ksched")
	if err != nil {
		t.Fatalf("due-refresh lookup: %v", err)
	}
	if len(ks) != 1 || ks[0].KeyID != "ksched" {
		t.Fatalf("due-refresh keys = %+v", ks)
	}
	srv.waitEntered(t) // the scheduled refresh is genuinely parked in-flight
	if !c.refreshRunning.Load() {
		t.Fatal("scheduled refresh must hold refreshRunning while parked")
	}

	closeGate() // release: exactly one refresh completes
	authcWaitRefreshDone(t, c)
	if got := srv.count(); got != 2 {
		t.Fatalf("fetches = %d, want prime + one background refresh", got)
	}
	c.mu.RLock()
	haveRot := len(c.set.Key("krot"))
	haveSched := len(c.set.Key("ksched"))
	c.mu.RUnlock()
	if haveRot != 1 || haveSched != 0 {
		t.Fatalf("installed set after refresh: krot=%d ksched=%d, want the distinct rotated key only", haveRot, haveSched)
	}
}
