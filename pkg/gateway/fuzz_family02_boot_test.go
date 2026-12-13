package cli

// Fuzz seeds for gateway FAMILY-02 boot lifecycle: RunGatewayServerWithJWT
// (gateway.go:106) and newGatewayHTTPRouter (gateway.go:147) — task
// gateway-corpus-fam02, head 0e32ff48b1f67e9dfc548c5f3b77e30f7a7eb86d. The
// auth/session cases (F02-01..18) live in fuzz_family02_test.go; this file
// drives the REAL production server lifecycle: a real loopback listener per
// boot, real cancellation/shutdown, and response oracles against the booted
// process — never a hand-mounted router.
//
// Frozen case table (same convention as the A2A/toolgate seeds):
//
//	F02-19 BOOT-LIFECYCLE strict static-key boot on a free loopback port;
//	                        /healthz 200 {"status":"ok","redis":"skipped"} +
//	                        X-Yabanin-Build; HEAD /api/hello 200 unauth;
//	                        chat without/with wrong key -> 401; cancel ->
//	                        nil error; listener closed after shutdown
//	F02-20 BOOT-AUTHORIZED authorized chat through the booted server:
//	                        200 parseable JSON; upstream hit EXACTLY once
//	                        (zero unintended upstream effects incl. a later
//	                        denied request); exact X-Request-ID receipt
//	                        upstream; spoofed X-Org-Id stripped upstream;
//	                        upstream credential = exact cfg.APIKey fallback
//	                        (documented chain, gateway.go wiring); degraded
//	                       health visible (503 redis down) while serving;
//	                       served request durably admitted with bound terminal facts
//	                       (0028); the duplicate-correlation repeat admits and
//	                       dispatches again (client_request_id is correlation-only)
//	F02-21 BOOT-NEGATIVE  Validate wrap ("invalid gateway config" +
//	                        auth_mode / event_stream texts); buildGateway
//	                        passthrough (invalid encryption_key, NOT the
//	                        Validate wrap); occupied listen port ->
//	                        "gateway listen failed"; every negative errors
//	                        (no silent skip)
//	F02-22 BOOT-ADMIN     admin listener + metrics + CORS + shadow + tracing
//	                        + pprof boot: /debug/vars 200 (localhost Bearer
//	                        cfg.APIKey, config echo), /metrics 200, CORS
//	                        preflight echoes AllowedOrigins, denied request
//	                        through the traced router, upstream hits 0
//	                        (no completion -> no shadow mirror, no publish)
//	F02-23 BOOT-JWT       JWTWiring boot against a loopback JWKS: valid
//	                        RS256 -> 200, upstream org identity hop exactly
//	                        absent, outbound credential exactly the fixture
//	                        fallback (never the presented token), token org
//	                        durably admitted (0028); static gateway key
//	                        still accepted (dual mode); expired/garbage
//	                        tokens -> 401
//
// Controls: the corpus runs the same frozen seeds under the original,
// fixed, and isolated populations with the installed 300s shared budget;
// per-execution cost is one boot (<100ms ready) plus <=4 requests.
//
// Fixture rules (verified against head):
//   - Validate() REQUIRES non-empty EventStream and PGURI, so every
//     successful boot has a live publisher (NewRedisPublisher is
//     unconditionally non-nil, gateway.go:349).
//   - A nil *redis.Client cannot serve XAdd: Client embeds cmdable BY
//     VALUE (go-redis v9.23), so any completed request would panic the
//     async publish goroutine (events.go:105 has no recover). Boots that
//     complete requests therefore pass a real client pointed at dead
//     loopback 127.0.0.1:1 — XAdd fails fast, errors are swallowed by the
//     bounded retry loop, health reports degraded. F02-19 (no completed
//     inference) is the one nil-redis boot and asserts the skipped shape.
//   - Positive paid-chat boots (F02-20, F02-23, generated static/JWT
//     modes) run against one real disposable Postgres per target, migrated
//     with the production migrations (existing testcontainers wiring): the
//     durable-admission seam is production code with no injection seam, so a
//     nil pool fails closed (503 history_unavailable, zero upstream calls —
//     pinned by TestFamily02BootRefusesPaidCallsWithoutAccounting). The
//     strict-mode org resolver consults api_keys for any presented bearer
//     (unknown key 401s before admission), so the static gateway keys are
//     seeded as real api_keys rows of a real org; JWT claims carry that org
//     uuid because the org-scoped BYOK registry path needs a real uuid.
//     Outage and negative-config postures stay pool-less.
//   - readiness requires a matching gateway health response, either
//     200 ok or 503 degraded with Redis down. Startup failures are fatal.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/pricing"
)

// --- shared boot fixtures -----------------------------------------------------------

// f02BootEnv pins the drain knob to zero so shutdown after cancel is
// immediate (invalid values would fail startup — fail-closed knob).
func f02BootEnv(t *testing.T) {
	t.Helper()
	t.Setenv("YABANIN_READINESS_DRAIN_DELAY", "0")
}

// f02DeadRedis returns a real client for a dead loopback port: dial errors
// are immediate, surfaced as ordinary command errors, and never panic.
func f02DeadRedis() *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:         "127.0.0.1:1",
		DialTimeout:  100 * time.Millisecond,
		ReadTimeout:  100 * time.Millisecond,
		WriteTimeout: 100 * time.Millisecond,
		MaxRetries:   -1,
		PoolSize:     2,
	})
}

func f02ProbeListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("F02 boot: free-address probe failed: %v", err)
	}
	return ln
}

func f02ReleaseProbe(t *testing.T, ln net.Listener) {
	t.Helper()
	if err := ln.Close(); err != nil {
		t.Fatalf("F02 boot: free-address probe close failed: %v", err)
	}
}

func f02FreeAddr(t *testing.T) string {
	t.Helper()
	ln := f02ProbeListener(t)
	defer f02ReleaseProbe(t, ln)
	return ln.Addr().String()
}

func f02ListenerConfig(t *testing.T, provider, key string, admin bool) config.Gateway {
	t.Helper()
	// Keep the public port bound until the kernel has chosen the admin port.
	public := f02ProbeListener(t)
	defer f02ReleaseProbe(t, public)
	cfg := f02BootConfig(public.Addr().String(), provider, key)
	if admin {
		cfg.AdminListen = f02FreeAddr(t)
		if cfg.AdminListen == cfg.ListenAddr {
			t.Fatalf("F02 boot: both listeners allocated %s", cfg.ListenAddr)
		}
	}
	return cfg
}

// f02Upstream is a recording OpenAI-compatible upstream: it counts requests,
// keeps the last received header set, and answers a fixed chat completion.
type f02Upstream struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits int
	hdr  http.Header
	body string
}

const f02UpstreamChatBody = `{"id":"chatcmpl-f02-boot","object":"chat.completion","created":1,` +
	`"model":"smart","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},` +
	`"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`

func f02UpstreamRecorder(t *testing.T) *f02Upstream {
	t.Helper()
	u := &f02Upstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.hits++
		u.hdr = r.Header.Clone()
		u.body = string(body)
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(f02UpstreamChatBody))
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *f02Upstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits
}

func (u *f02Upstream) lastHeader() http.Header {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hdr
}

func (u *f02Upstream) lastBody() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.body
}

// f02BootConfig builds the minimal VALID production config: strict static
// key, required EventStream/PGURI strings (PGURI stays a dead-loopback
// target — the server receives its pool as a parameter, never from
// config), no RedisAddr (so no cache_hmac_secret requirement).
func f02BootConfig(listen, provider, apiKey string) config.Gateway {
	return config.Gateway{
		GatewayServer: config.GatewayServer{
			ListenAddr:  listen,
			AuthMode:    "strict",
			APIKey:      apiKey,
			EventStream: "yabanin-f02-boot",
			PGURI:       f02DeadPGURI(),
		},
		GatewayEgress: config.GatewayEgress{
			Provider: provider,
		},
		GatewayRouting: config.GatewayRouting{
			FallbackModel: "smart",
		},
	}
}

func f02DeadPGURI() string {
	return (&url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword("f02", "f02"),
		Host:     "127.0.0.1:1",
		Path:     "/f02",
		RawQuery: "sslmode=disable",
	}).String()
}

// f02BootDB is the disposable real database behind the pool-backed boot
// postures. The durable-admission path is production code with no injection
// seam: a nil pool fails closed (503 history_unavailable before any
// provider call), so positive paid-chat boots need the 0028 accounting
// tables from the production migrations. The strict-mode org resolver also
// consults api_keys for every presented bearer (an unknown key 401s with
// "org resolution failed" before admission is ever reached), so the static
// gateway keys are seeded as real api_keys rows of one real org. JWT claims
// carry that same org uuid: the org-scoped BYOK registry path runs real
// uuid-keyed org isolation, so a non-uuid claim org 503s the model registry.
// A live pool also activates the real prepaid credit gate (CreditGuard
// checks org_credits and 402s an unfunded org) and the team budget enforcer
// (403 budget_not_configured), so the org is funded and its team has a
// budget. Outage postures stay pool-less and assert the fail-closed
// envelope instead.
type f02BootDB struct {
	pool     *pgxpool.Pool
	loginOrg string
}

// Static gateway keys of the family; seeded as real api_keys rows when a
// boot carries a live pool (see f02BootDB).
const (
	f02BootStaticKey = "f02-boot-key"
	f02GenStaticKey  = "f02-gen-key"
)

// startF02BootDB boots one disposable Postgres per fuzz target (existing
// testcontainers wiring: production migrations, bounded startup) and seeds
// the org/team/api_keys rows the strict-mode resolver consults.
func startF02BootDB(tb testing.TB) *f02BootDB {
	tb.Helper()
	// Container startup fails the target on unavailable Docker (no skip);
	// the helper's cleanup terminates with a detached, bounded context so
	// pool lifetime stays bound to this target's context.
	dsn := startPolicyAvailabilityPostgres(tb, tb.Context())
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		tb.Fatalf("F02 boot db: parse DSN: %v", err)
	}
	pc.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(tb.Context(), pc)
	if err != nil {
		tb.Fatalf("F02 boot db: create pool: %v", err)
	}
	tb.Cleanup(pool.Close)
	ctx := tb.Context()
	var orgID, teamID string
	if err := pool.QueryRow(ctx,
		`INSERT INTO organizations (name, slug) VALUES ('f02-boot', 'f02-boot') RETURNING id::text`,
	).Scan(&orgID); err != nil {
		tb.Fatalf("F02 boot db: seed organization: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO organizations_teams (org_id, name, slug) VALUES ($1::uuid, 'core', 'core') RETURNING id::text`,
		orgID,
	).Scan(&teamID); err != nil {
		tb.Fatalf("F02 boot db: seed team: %v", err)
	}
	for _, key := range []string{f02BootStaticKey, f02GenStaticKey} {
		sum := sha256.Sum256([]byte(key))
		if _, err := pool.Exec(ctx,
			`INSERT INTO api_keys (key_hash, org_id, team_id, name, active, can_mint_sessions, labels)
			 VALUES ($1, $2::uuid, $3::uuid, $4, true, false, '{"team":"core"}'::jsonb)`,
			hex.EncodeToString(sum[:]), orgID, teamID, key,
		); err != nil {
			tb.Fatalf("F02 boot db: seed api key %s: %v", key, err)
		}
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO org_credits (org_id, balance_cents, updated_at) VALUES ($1, 100000, now())`,
		orgID,
	); err != nil {
		tb.Fatalf("F02 boot db: seed org credits: %v", err)
	}
	// Static keys carry team 'core'; the budget enforcer denies teams
	// without a configured budget (403 budget_not_configured).
	if _, err := pool.Exec(ctx,
		`INSERT INTO team_budgets (team_id, monthly_limit_usd, hard_limit) VALUES ($1::uuid, 1000.00, true)`,
		teamID,
	); err != nil {
		tb.Fatalf("F02 boot db: seed team budget: %v", err)
	}
	return &f02BootDB{pool: pool, loginOrg: orgID}
}

// f02BootServer is a live RunGatewayServerWithJWT boot.
type f02BootServer struct {
	baseURL  string
	cancel   context.CancelFunc
	done     <-chan error
	stopOnce sync.Once
	stopErr  error
	stopped  chan struct{}
}

// errF02BootStopTimeout marks a boot that ignored cancellation; stop is
// idempotent so the explicit shutdown assert and the t.Cleanup join can
// both observe the single join result.
var errF02BootStopTimeout = errors.New("F02 boot: server did not stop within 10s of cancel")

func (bs *f02BootServer) stop() error {
	bs.cancel()
	bs.stopOnce.Do(func() {
		select {
		case bs.stopErr = <-bs.done:
		case <-time.After(10 * time.Second):
			bs.stopErr = errF02BootStopTimeout
		}
		close(bs.stopped)
	})
	<-bs.stopped
	return bs.stopErr
}

// f02BootGateway boots the real server and checks the gateway health contract.
func f02BootGateway(t *testing.T, cfg config.Gateway, rdb *redis.Client, jwtw JWTWiring, pool *pgxpool.Pool) *f02BootServer {
	t.Helper()
	f02BootEnv(t)
	if pool != nil {
		// buildGateway installs the pool-backed pricer as the process-global
		// default at boot (gateway.go:125). Restore the TestMain baseline so
		// sibling tests keep the file-backed chain regardless of shuffle
		// order (main_test.go shuffle-safety contract).
		t.Cleanup(func() { pricing.SetDefaultPricer(pricing.StaticPricer()) })
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	l := slog.New(slog.DiscardHandler)
	go func() {
		done <- RunGatewayServerWithJWT(cfg, rdb, pool, nil, l, ctx, jwtw, CircuitScopeWiring{})
	}()
	bs := &f02BootServer{
		baseURL: "http://" + cfg.ListenAddr,
		cancel:  cancel,
		done:    done,
		stopped: make(chan struct{}),
	}
	if rdb != nil {
		r := rdb
		t.Cleanup(func() { _ = r.Close() })
	}

	f02WaitBootReadiness(t, bs, done)
	t.Cleanup(func() {
		if err := bs.stop(); err != nil {
			t.Errorf("F02 boot: shutdown error: %v", err)
		}
	})
	return bs
}

func f02WaitBootReadiness(t *testing.T, bs *f02BootServer, done <-chan error) {
	t.Helper()
	client := &http.Client{
		Timeout:       200 * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		f02CheckBootServerPending(t, done)
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodGet, bs.baseURL+"/healthz", nil)
		if reqErr != nil {
			t.Fatalf("F02 boot: readiness request: %v", reqErr)
		}
		resp, err := client.Do(req)
		if err == nil {
			body, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil || !f02BootHealth(resp.StatusCode, resp.Header.Get("X-Yabanin-Build"), body) {
				bs.cancel()
				t.Fatalf("F02 boot: unexpected health response from %s: HTTP %d, read error %v", bs.baseURL, resp.StatusCode, readErr)
			}
			return
		}
		if time.Now().After(deadline) {
			bs.cancel()
			t.Fatalf("F02 boot: %s never became ready: %v", bs.baseURL, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func f02BootHealth(code int, build string, body []byte) bool {
	var m map[string]string
	if build == "" || json.Unmarshal(body, &m) != nil || m["build"] != build {
		return false
	}
	if code == http.StatusOK {
		return m["status"] == "ok" && (m["redis"] == "up" || m["redis"] == "skipped")
	}
	return code == http.StatusServiceUnavailable && m["status"] == "degraded" && m["redis"] == "down"
}

func TestFamily02BootHealth(t *testing.T) {
	const ok = `{"status":"ok","build":"dev","redis":"skipped"}`
	const degraded = `{"status":"degraded","build":"dev","redis":"down"}`
	for _, tc := range []struct {
		code        int
		build, body string
		want        bool
	}{
		{200, "dev", ok, true},
		{200, "dev", `{"status":"ok","build":"dev","redis":"up"}`, true},
		{200, "dev", `{"status":"ok","build":"dev","redis":"down"}`, false},
		{503, "dev", degraded, true},
		{404, "dev", ok, false},
		{200, "dev", degraded, false},
		{503, "dev", ok, false},
		{200, "dev", `{"status":"ok"}`, false},
		{200, "other", ok, false},
		{200, "", ok, false},
	} {
		if got := f02BootHealth(tc.code, tc.build, []byte(tc.body)); got != tc.want {
			t.Errorf("health HTTP %d build %q body %s: got %t, want %t", tc.code, tc.build, tc.body, got, tc.want)
		}
	}
}

func f02CheckBootServerPending(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("F02 boot: server exited before readiness: %v", err)
		}
		t.Fatal("F02 boot: server returned nil before readiness")
	default:
	}
}

// f02HealthJSON fetches and decodes /healthz.
func f02HealthJSON(t *testing.T, baseURL string) (int, map[string]string, http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/healthz", nil)
	if err != nil {
		t.Fatalf("F02 boot: healthz request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("F02 boot: healthz: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var m map[string]string
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("F02 boot: healthz body %q: %v", string(body), err)
	}
	return resp.StatusCode, m, resp.Header
}

// f02Chat fires one chat completion through the booted server.
type f02ChatResponse struct {
	StatusCode int
	Header     http.Header
}

func f02Chat(t *testing.T, baseURL, auth, requestID, orgSpoof string) (f02ChatResponse, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/v1/chat/completions",
		strings.NewReader(`{"model":"smart","messages":[{"role":"user","content":"f02 boot"}]}`))
	if err != nil {
		t.Fatalf("F02 boot: chat request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if requestID != "" {
		req.Header.Set("X-Request-ID", requestID)
	}
	if orgSpoof != "" {
		req.Header.Set("X-Org-Id", orgSpoof)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("F02 boot: chat do: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return f02ChatResponse{StatusCode: resp.StatusCode, Header: resp.Header.Clone()}, string(body)
}

// --- generated-input behavior --------------------------------------------------------

func f02BootGenFixture(tb testing.TB, org string) (string, JWTWiring) {
	tb.Helper()
	k := mustRSAJWK(tb, "boot-gen-kid")
	srv := newJWKSServer(tb, k)
	w := JWTWiring{
		JWKSURL:       srv.srv.URL,
		Issuer:        "https://idp.example",
		Audience:      "yabanin-gateway",
		OrgClaim:      "org_id",
		KeyLabelClaim: "key_labels",
	}
	claims := f02OrgClaims(w.Issuer, w.Audience, org)
	return signToken(tb, k, claims), w
}

// f02BootGenerated derives the expected outcome independently and drives one
// full boot per execution: mode 0 static key, 1 valid JWT, 2 unauthenticated.
func f02BootGenerated(t *testing.T, data []byte, token string, wiring JWTWiring, db *f02BootDB) {
	t.Helper()
	p := data
	if len(p) < 6 {
		p = append(append([]byte{}, p...), 0, 1, 2, 3, 4, 5)
	}
	mode, adminOn := int(p[0])%3, int(p[1])%2 == 1
	spoof, rid, traceOn := int(p[2])%2 == 1, int(p[3])%2 == 1, int(p[4])%2 == 1

	up := f02UpstreamRecorder(t)
	cfg := f02GeneratedConfig(t, p, up, adminOn, traceOn)
	jwtw, auth := f02GeneratedAuth(mode, token, wiring)
	bs := f02BootGateway(t, cfg, f02DeadRedis(), jwtw, db.pool)

	ridVal := ""
	if rid {
		ridVal = "f02-gen-rid"
	}
	spoofVal := ""
	if spoof {
		spoofVal = "org-spoof"
	}
	resp, _ := f02Chat(t, bs.baseURL, auth, ridVal, spoofVal)
	f02CheckGeneratedFirstResponse(t, resp, up, mode, adminOn, spoof, rid)
	if mode != 2 {
		f02CheckGeneratedIdentityAndReplay(t, bs, up, auth, ridVal, spoofVal, mode, rid)
	}
}

func f02GeneratedConfig(t *testing.T, p []byte, up *f02Upstream, adminOn, traceOn bool) config.Gateway {
	t.Helper()
	cfg := f02ListenerConfig(t, up.srv.URL, f02GenStaticKey, adminOn)
	if adminOn {
		cfg.MetricsEnabled = int(p[5])%2 == 1
	}
	if traceOn {
		cfg.OTELTracingEndpoint = "http://127.0.0.1:4317"
	}
	return cfg
}

func f02GeneratedAuth(mode int, token string, wiring JWTWiring) (JWTWiring, string) {
	jwtw := JWTWiring{}
	auth := ""
	switch mode {
	case 0:
		auth = "Bearer f02-gen-key"
	case 1:
		jwtw, auth = wiring, "Bearer "+token
	}
	return jwtw, auth
}

func f02CheckGeneratedFirstResponse(t *testing.T, resp f02ChatResponse, up *f02Upstream, mode int, adminOn, spoof, rid bool) {
	t.Helper()
	wantStatus := http.StatusOK
	if mode == 2 {
		wantStatus = http.StatusUnauthorized
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("F02 gen boot: mode=%d admin=%v spoof=%v: want %d got %d",
			mode, adminOn, spoof, wantStatus, resp.StatusCode)
	}
	wantHits := 0
	if wantStatus == http.StatusOK {
		wantHits = 1
	}
	if got := up.count(); got != wantHits {
		t.Fatalf("F02 gen boot: mode=%d: upstream hits %d, want exactly %d", mode, got, wantHits)
	}
	if wantHits == 1 && rid && up.lastHeader().Get("X-Request-ID") != "f02-gen-rid" {
		t.Fatalf("F02 gen boot: upstream X-Request-ID %q, want exact f02-gen-rid",
			up.lastHeader().Get("X-Request-ID"))
	}
}

func f02CheckGeneratedIdentityAndReplay(t *testing.T, bs *f02BootServer, up *f02Upstream, auth, ridVal, spoofVal string, mode int, rid bool) {
	t.Helper()
	// Successful requests keep org identity off egress and remain replayable.
	if got := up.lastHeader().Get("X-Org-Id"); got != "" {
		t.Fatalf("F02 gen boot: unexpected upstream org identity hop (len %d), want none", len(got))
	}
	resp2, _ := f02Chat(t, bs.baseURL, auth, ridVal, spoofVal)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("F02 gen boot: mode=%d repeat = %d, want 200", mode, resp2.StatusCode)
	}
	if got := up.count(); got != 2 {
		t.Fatalf("F02 gen boot: mode=%d repeat: upstream hits %d, want exactly 2", mode, got)
	}
	f02CheckGeneratedReplayHeaders(t, up, mode, rid)
}

func f02CheckGeneratedReplayHeaders(t *testing.T, up *f02Upstream, mode int, rid bool) {
	t.Helper()
	if rid && up.lastHeader().Get("X-Request-ID") != "f02-gen-rid" {
		t.Fatalf("F02 gen boot: mode=%d repeat: upstream X-Request-ID %q, want exact f02-gen-rid",
			mode, up.lastHeader().Get("X-Request-ID"))
	}
	if got := up.lastHeader().Get("X-Org-Id"); got != "" {
		t.Fatalf("F02 gen boot: mode=%d repeat: unexpected upstream org identity hop (len %d), want none",
			mode, len(got))
	}
}

// --- frozen cases --------------------------------------------------------------------

// F02-19 lifecycle: boot, health, unauthenticated denial, clean shutdown,
// closed listener. The one nil-redis boot (no completed inference -> no
// publish, so the nil client is never dereferenced).
func fuzzF0219(t *testing.T, _ *f02BootDB) {
	t.Helper()
	up := f02UpstreamRecorder(t)
	cfg := f02BootConfig(f02FreeAddr(t), up.srv.URL, f02BootStaticKey)
	bs := f02BootGateway(t, cfg, nil, JWTWiring{}, nil)
	f02CheckBootHealthOK(t, bs)
	f02CheckBootPublicHello(t, bs)
	f02CheckBootDeniedCredentials(t, bs, up)
	f02CheckBootShutdown(t, bs)
}

func f02CheckBootHealthOK(t *testing.T, bs *f02BootServer) {
	t.Helper()
	code, m, hdr := f02HealthJSON(t, bs.baseURL)
	if code != http.StatusOK || m["status"] != "ok" || m["redis"] != "skipped" {
		t.Fatalf("F02-19: healthz %d %v, want 200 ok/skipped", code, m)
	}
	if hdr.Get("X-Yabanin-Build") == "" {
		t.Fatal("F02-19: missing X-Yabanin-Build header")
	}
}

func f02CheckBootPublicHello(t *testing.T, bs *f02BootServer) {
	t.Helper()
	// The unauthenticated public hello route remains available.
	helloReq, err := http.NewRequestWithContext(t.Context(), http.MethodHead, bs.baseURL+"/api/hello", nil)
	if err != nil {
		t.Fatalf("F02-19: /api/hello request: %v", err)
	}
	hello, err := http.DefaultClient.Do(helloReq)
	if err != nil {
		t.Fatalf("F02-19: /api/hello: %v", err)
	}
	_, _ = io.Copy(io.Discard, hello.Body)
	_ = hello.Body.Close()
	if hello.StatusCode != http.StatusOK {
		t.Fatalf("F02-19: HEAD /api/hello = %d, want 200", hello.StatusCode)
	}
}

func f02CheckBootDeniedCredentials(t *testing.T, bs *f02BootServer, up *f02Upstream) {
	t.Helper()
	for _, auth := range []string{"", "Bearer wrong-key"} {
		resp, _ := f02Chat(t, bs.baseURL, auth, "", "")
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("F02-19: chat auth %q = %d, want 401", auth, resp.StatusCode)
		}
	}
	if got := up.count(); got != 0 {
		t.Fatalf("F02-19: denied requests reached upstream %d times", got)
	}
}

func f02CheckBootShutdown(t *testing.T, bs *f02BootServer) {
	t.Helper()
	if err := bs.stop(); err != nil {
		t.Fatalf("F02-19: shutdown error: %v", err)
	}
	stoppedReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, bs.baseURL+"/healthz", nil)
	if err != nil {
		t.Fatalf("F02-19: stopped health request: %v", err)
	}
	stoppedResp, err := http.DefaultClient.Do(stoppedReq)
	if err == nil {
		_ = stoppedResp.Body.Close()
		t.Fatal("F02-19: listener still serving after shutdown")
	}
}

// F02-20 authorized chain through the booted server, with exact request-ID
// receipt, identity hygiene, and the zero-side-effect upstream oracle.
func fuzzF0220(t *testing.T, db *f02BootDB) {
	t.Helper()
	// The set's one database outlives every posture and any posture may run
	// after any other, so the exact admission and terminal-fact counts below
	// hold only for a client request ID no earlier execution used.
	requestID := fmt.Sprintf("f02-boot-req-42-%d", f02BootRequestSeq.Add(1))
	up := f02UpstreamRecorder(t)
	cfg := f02BootConfig(f02FreeAddr(t), up.srv.URL, f02BootStaticKey)
	bs := f02BootGateway(t, cfg, f02DeadRedis(), JWTWiring{}, db.pool)
	f02CheckBootHealthDegraded(t, bs)
	f02CheckBootAuthorizedResponse(t, bs, requestID)
	f02CheckBootDeniedNoSideEffect(t, bs, up)
	f02CheckBootOutboundRequest(t, up, requestID)
	f02CheckBootAdmission(t, db, requestID)
	f02CheckBootDuplicateCorrelation(t, bs, db, up, requestID)
}

// f02BootRequestSeq numbers the client request ID of each F02-20 execution.
var f02BootRequestSeq atomic.Uint64

func f02CheckBootHealthDegraded(t *testing.T, bs *f02BootServer) {
	t.Helper()
	code, m, _ := f02HealthJSON(t, bs.baseURL)
	if code != http.StatusServiceUnavailable || m["status"] != "degraded" || m["redis"] != "down" {
		t.Fatalf("F02-20: healthz %d %v, want 503 degraded/down", code, m)
	}
}

func f02CheckBootAuthorizedResponse(t *testing.T, bs *f02BootServer, requestID string) {
	t.Helper()
	resp, body := f02Chat(t, bs.baseURL, "Bearer f02-boot-key", requestID, "org-hacker")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("F02-20: authorized chat = %d body %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "json") {
		t.Fatalf("F02-20: response Content-Type %q", ct)
	}
	// The mounted gateway echoes the client request ID verbatim.
	if got := resp.Header.Get("X-Request-ID"); got != requestID {
		t.Fatalf("F02-20: response X-Request-ID %q, want verbatim %q", got, requestID)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("F02-20: response not JSON: %v body %s", err, body)
	}
}

func f02CheckBootDeniedNoSideEffect(t *testing.T, bs *f02BootServer, up *f02Upstream) {
	t.Helper()
	denied, _ := f02Chat(t, bs.baseURL, "", "", "")
	if denied.StatusCode != http.StatusUnauthorized {
		t.Fatalf("F02-20: denied chat = %d, want 401", denied.StatusCode)
	}
	if got := up.count(); got != 1 {
		t.Fatalf("F02-20: upstream hits = %d, want exactly 1 (zero unintended upstream effects)", got)
	}
}

func f02CheckBootOutboundRequest(t *testing.T, up *f02Upstream, requestID string) {
	t.Helper()
	h := up.lastHeader()
	if got := h.Get("X-Request-ID"); got != requestID {
		t.Fatalf("F02-20: upstream X-Request-ID %q, want exact %q", got, requestID)
	}
	if got := h.Get("X-Org-Id"); got == "org-hacker" {
		t.Fatal("F02-20: spoofed X-Org-Id reached the upstream")
	}
	// With encryption disabled, the configured API key is the exact fallback.
	if auth := h.Get("Authorization"); auth != "Bearer "+f02BootStaticKey {
		t.Fatal("F02-20: upstream credential is not the exact documented cfg.APIKey fallback credential")
	}
	if b := up.lastBody(); !strings.Contains(b, "f02 boot") {
		t.Fatalf("F02-20: upstream body %q missing request content", b)
	}
}

func f02CheckBootAdmission(t *testing.T, db *f02BootDB, requestID string) {
	t.Helper()
	// The admitted start and terminal facts bind to the same invocation/org.
	var state, kind, org string
	err := db.pool.QueryRow(t.Context(),
		`SELECT state, kind, org_id FROM request_admissions WHERE client_request_id = $1`,
		requestID,
	).Scan(&state, &kind, &org)
	if err != nil {
		t.Fatalf("F02-20: admitted start missing for %s: %v", requestID, err)
	}
	if state != "admitted" || kind != "chat" || org != db.loginOrg {
		t.Fatalf("F02-20: admission state=%s kind=%s org=%s, want admitted/chat/%s",
			state, kind, org, db.loginOrg)
	}
	var facts int
	if err := db.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM request_terminal_facts f
		  JOIN request_admissions a USING (invocation_id, org_id)
		 WHERE a.client_request_id = $1`,
		requestID,
	).Scan(&facts); err != nil || facts != 1 {
		t.Fatalf("F02-20: bound terminal facts = %d (err %v), want exactly 1", facts, err)
	}
}

func f02CheckBootDuplicateCorrelation(t *testing.T, bs *f02BootServer, db *f02BootDB, up *f02Upstream, requestID string) {
	t.Helper()
	// The client request ID correlates calls; it must not deduplicate them.
	resp2, body2 := f02Chat(t, bs.baseURL, "Bearer f02-boot-key", requestID, "org-hacker")
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("F02-20: duplicate-correlation repeat = %d body %s", resp2.StatusCode, body2)
	}
	if got := up.count(); got != 2 {
		t.Fatalf("F02-20: repeat: upstream hits = %d, want exactly 2 (every accepted call dispatches)", got)
	}
	var adm2, facts2 int
	if err := db.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM request_admissions WHERE client_request_id = $1`,
		requestID,
	).Scan(&adm2); err != nil || adm2 != 2 {
		t.Fatalf("F02-20: repeat: admissions for %s = %d (err %v), want exactly 2", requestID, adm2, err)
	}
	if err := db.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM request_terminal_facts f
		  JOIN request_admissions a USING (invocation_id, org_id)
		 WHERE a.client_request_id = $1`,
		requestID,
	).Scan(&facts2); err != nil || facts2 != 2 {
		t.Fatalf("F02-20: repeat: bound terminal facts = %d (err %v), want exactly 2", facts2, err)
	}
}

// F02-21 startup negatives: every configuration class fails loudly, with
// the documented error shapes and no skip path.
func fuzzF0221(t *testing.T, _ *f02BootDB) {
	t.Helper()
	f02BootEnv(t)
	up := f02UpstreamRecorder(t)
	l := slog.New(slog.DiscardHandler)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	run := func(cfg config.Gateway) error {
		return RunGatewayServerWithJWT(cfg, nil, nil, nil, l, ctx, JWTWiring{}, CircuitScopeWiring{})
	}
	f02CheckBootInvalidAuthMode(t, run, up.srv.URL)
	f02CheckBootMissingEventStream(t, run, up.srv.URL)
	f02CheckBootInvalidEncryptionKey(t, run, up.srv.URL)
	f02CheckBootOccupiedListenPort(t, run, up.srv.URL)
	if got := up.count(); got != 0 {
		t.Fatalf("F02-21: negatives reached upstream %d times", got)
	}
}

func f02CheckBootInvalidAuthMode(t *testing.T, run func(config.Gateway) error, provider string) {
	t.Helper()
	// Validate() wraps invalid auth mode with gateway config context.
	badMode := f02BootConfig(f02FreeAddr(t), provider, "k")
	badMode.AuthMode = "bogus"
	if err := run(badMode); err == nil || !strings.Contains(err.Error(), "invalid gateway config") ||
		!strings.Contains(err.Error(), "auth_mode must be") {
		t.Fatalf("F02-21: auth_mode negative: %v", err)
	}
}

func f02CheckBootMissingEventStream(t *testing.T, run func(config.Gateway) error, provider string) {
	t.Helper()
	noStream := f02BootConfig(f02FreeAddr(t), provider, "k")
	noStream.EventStream = ""
	if err := run(noStream); err == nil || !strings.Contains(err.Error(), "event_stream is required") {
		t.Fatalf("F02-21: event_stream negative: %v", err)
	}
}

func f02CheckBootInvalidEncryptionKey(t *testing.T, run func(config.Gateway) error, provider string) {
	t.Helper()
	// buildGateway passthrough (NOT the Validate wrap).
	badKey := f02BootConfig(f02FreeAddr(t), provider, "k")
	badKey.EncryptionKey = "f02-not-a-valid-key"
	if err := run(badKey); err == nil || !strings.Contains(err.Error(), "invalid encryption_key") {
		t.Fatalf("F02-21: encryption_key negative: %v", err)
	} else if strings.Contains(err.Error(), "invalid gateway config") {
		t.Fatalf("F02-21: encryption_key negative wrapped by Validate: %v", err)
	}
}

func f02CheckBootOccupiedListenPort(t *testing.T, run func(config.Gateway) error, provider string) {
	t.Helper()
	// Occupied listen port: hold the address, expect the listen failure.
	held, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("F02-21: hold listener: %v", err)
	}
	defer func() {
		if err := held.Close(); err != nil {
			t.Errorf("F02-21: close held listener: %v", err)
		}
	}()
	occupied := f02BootConfig(held.Addr().String(), provider, "k")
	errCh := make(chan error, 1)
	go func() { errCh <- run(occupied) }()
	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "gateway listen failed") {
			t.Fatalf("F02-21: occupied port: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("F02-21: occupied-port boot never returned")
	}
}

// F02-22 admin surface: metrics, debug vars, CORS, shadow registration, and
// tracing mounts — all observable without completing an inference (so the
// upstream stays untouched and the shadow mirror never samples).
func fuzzF0222(t *testing.T, _ *f02BootDB) {
	t.Helper()
	up := f02UpstreamRecorder(t)
	cfg := f02ListenerConfig(t, up.srv.URL, "f02-admin-key", true)
	cfg.MetricsEnabled = true
	cfg.AllowedOrigins = []string{"https://boot.example"}
	cfg.Shadow.Enabled = true
	cfg.Shadow.SampleRate = 0
	cfg.DebugPprof = true
	cfg.OTELTracingEndpoint = "http://127.0.0.1:4317"
	bs := f02BootGateway(t, cfg, f02DeadRedis(), JWTWiring{}, nil)
	admin := "http://" + cfg.AdminListen
	f02CheckBootDebugVars(t, admin, cfg, up)
	f02CheckBootMetrics(t, admin)
	f02CheckBootCORS(t, bs)
	f02CheckBootDeniedAdminNoSideEffect(t, bs, up)
}

func f02CheckBootDebugVars(t *testing.T, admin string, cfg config.Gateway, up *f02Upstream) {
	t.Helper()
	// /debug/vars requires localhost access plus the configured bearer.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, admin+"/debug/vars", nil)
	if err != nil {
		t.Fatalf("F02-22: /debug/vars request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer f02-admin-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("F02-22: /debug/vars: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("F02-22: /debug/vars = %d body %s", resp.StatusCode, string(body))
	}
	var dbg map[string]map[string]string
	if err := json.Unmarshal(body, &dbg); err != nil {
		t.Fatalf("F02-22: /debug/vars body: %v", err)
	}
	if dbg["config"]["listen_addr"] != cfg.ListenAddr || dbg["config"]["admin_listen"] != cfg.AdminListen || dbg["config"]["provider"] != up.srv.URL {
		t.Fatalf("F02-22: /debug/vars echo %+v", dbg["config"])
	}
	f02CheckBootDebugVarsDenied(t, admin)
}

func f02CheckBootDebugVarsDenied(t *testing.T, admin string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, admin+"/debug/vars", nil)
	if err != nil {
		t.Fatalf("F02-22: /debug/vars without bearer request: %v", err)
	}
	noAuth, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("F02-22: /debug/vars without bearer: %v", err)
	}
	_, _ = io.Copy(io.Discard, noAuth.Body)
	_ = noAuth.Body.Close()
	if noAuth.StatusCode != http.StatusForbidden {
		t.Fatalf("F02-22: /debug/vars without bearer = %d, want 403", noAuth.StatusCode)
	}
}

func f02CheckBootMetrics(t *testing.T, admin string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, admin+"/metrics", nil)
	if err != nil {
		t.Fatalf("F02-22: /metrics request: %v", err)
	}
	metricsResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("F02-22: /metrics: %v", err)
	}
	metricsBody, _ := io.ReadAll(metricsResp.Body)
	_ = metricsResp.Body.Close()
	if metricsResp.StatusCode != http.StatusOK || len(metricsBody) == 0 {
		t.Fatalf("F02-22: /metrics = %d len %d", metricsResp.StatusCode, len(metricsBody))
	}
}

func f02CheckBootCORS(t *testing.T, bs *f02BootServer) {
	t.Helper()
	// CORS preflight echoes the configured origin.
	pre, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, bs.baseURL+"/v1/chat/completions", nil)
	if err != nil {
		t.Fatalf("F02-22: preflight request: %v", err)
	}
	pre.Header.Set("Origin", "https://boot.example")
	pre.Header.Set("Access-Control-Request-Method", "POST")
	preflight, err := http.DefaultClient.Do(pre)
	if err != nil {
		t.Fatalf("F02-22: preflight: %v", err)
	}
	defer preflight.Body.Close()
	_, _ = io.Copy(io.Discard, preflight.Body)
	_ = preflight.Body.Close()
	if preflight.StatusCode != http.StatusOK && preflight.StatusCode != http.StatusNoContent {
		t.Fatalf("F02-22: preflight = %d", preflight.StatusCode)
	}
	if got := preflight.Header.Get("Access-Control-Allow-Origin"); got != "https://boot.example" {
		t.Fatalf("F02-22: ACAO %q, want https://boot.example", got)
	}
}

func f02CheckBootDeniedAdminNoSideEffect(t *testing.T, bs *f02BootServer, up *f02Upstream) {
	t.Helper()
	// The traced main router still denies unauthenticated traffic.
	denied, _ := f02Chat(t, bs.baseURL, "", "", "")
	if denied.StatusCode != http.StatusUnauthorized {
		t.Fatalf("F02-22: denied chat = %d, want 401", denied.StatusCode)
	}
	if got := up.count(); got != 0 {
		t.Fatalf("F02-22: upstream hits = %d, want 0 (no completion, no shadow mirror)", got)
	}
}

// F02-23 JWT boot: service-account tokens through the real server, dual mode
// with the static key, org identity to the upstream, rejections at the gate.
func fuzzF0223(t *testing.T, db *f02BootDB) {
	t.Helper()
	up := f02UpstreamRecorder(t)
	k := mustRSAJWK(t, "f02-boot-kid")
	jwks := newJWKSServer(t, k)
	jwtw := JWTWiring{
		JWKSURL:       jwks.srv.URL,
		Issuer:        "https://idp.example",
		Audience:      "yabanin-gateway",
		OrgClaim:      "org_id",
		KeyLabelClaim: "key_labels",
	}
	cfg := f02BootConfig(f02FreeAddr(t), up.srv.URL, f02BootStaticKey)
	bs := f02BootGateway(t, cfg, f02DeadRedis(), jwtw, db.pool)
	f02CheckBootValidJWT(t, bs, db, up, k, jwtw)
	f02CheckBootStaticAndRejectedJWTs(t, bs, db, up, k, jwtw)
}

func f02CheckBootValidJWT(t *testing.T, bs *f02BootServer, db *f02BootDB, up *f02Upstream, k jwkPair, jwtw JWTWiring) {
	t.Helper()
	valid := signToken(t, k, f02OrgClaims(jwtw.Issuer, jwtw.Audience, db.loginOrg))
	resp, body := f02Chat(t, bs.baseURL, "Bearer "+valid, "f02-jwt-rid", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("F02-23: jwt chat = %d body %s", resp.StatusCode, body)
	}
	if got := up.count(); got != 1 {
		t.Fatalf("F02-23: upstream hits = %d, want exactly 1", got)
	}
	h := up.lastHeader()
	// Exact outbound identity contract (upstream.Client forwards only
	// X-Request-ID; provider.PrepareRequest sets Content-Type,
	// Authorization, Accept): the org identity hop is exactly absent and
	// the X-Request-ID receipt is exact. Failures never echo credential
	// material.
	if got := h.Get("X-Org-Id"); got != "" {
		t.Fatalf("F02-23: unexpected upstream org identity hop (len %d), want none", len(got))
	}
	if got := h.Get("X-Request-ID"); got != "f02-jwt-rid" {
		t.Fatalf("F02-23: upstream X-Request-ID %q, want f02-jwt-rid", got)
	}
	if auth := h.Get("Authorization"); auth != "Bearer "+f02BootStaticKey {
		t.Fatal("F02-23: upstream credential is not the exact documented fallback credential (presented JWT must never ride upstream)")
	}
	// Independent durable tenant identity (0028): the token org is durably
	// accounted even though the identity hop never crosses the egress.
	var state, kind, org string
	if err := db.pool.QueryRow(t.Context(),
		`SELECT state, kind, org_id FROM request_admissions WHERE client_request_id = $1`,
		"f02-jwt-rid",
	).Scan(&state, &kind, &org); err != nil || state != "admitted" || kind != "chat" || org != db.loginOrg {
		t.Fatalf("F02-23: durable admission for f02-jwt-rid: state=%s kind=%s token-org-match=%v (err %v), want admitted/chat/true",
			state, kind, org == db.loginOrg, err)
	}
}

func f02CheckBootStaticAndRejectedJWTs(t *testing.T, bs *f02BootServer, db *f02BootDB, up *f02Upstream, k jwkPair, jwtw JWTWiring) {
	t.Helper()
	// Dual mode: the static gateway key still authenticates.
	respKey, _ := f02Chat(t, bs.baseURL, "Bearer f02-boot-key", "", "")
	if respKey.StatusCode != http.StatusOK {
		t.Fatalf("F02-23: static key chat = %d, want 200 (dual mode)", respKey.StatusCode)
	}

	// Expired and garbage tokens never reach the upstream.
	expiredClaims := f02OrgClaims(jwtw.Issuer, jwtw.Audience, db.loginOrg)
	expiredClaims["exp"] = time.Now().Add(-2 * time.Minute).Unix()
	expired := signToken(t, k, expiredClaims)
	respExp, _ := f02Chat(t, bs.baseURL, "Bearer "+expired, "", "")
	if respExp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("F02-23: expired token = %d, want 401", respExp.StatusCode)
	}
	respJunk, _ := f02Chat(t, bs.baseURL, "Bearer f02.junk.token", "", "")
	if respJunk.StatusCode != http.StatusUnauthorized {
		t.Fatalf("F02-23: garbage token = %d, want 401", respJunk.StatusCode)
	}
	if got := up.count(); got != 2 {
		t.Fatalf("F02-23: upstream hits = %d, want exactly 2 (jwt + static)", got)
	}
}

// --- corpus wiring -------------------------------------------------------------------

func fuzzFamily02BootLifecycle(f *fuzzSeedRegistrar) {
	for id := 19; id <= 23; id++ {
		f.Add([]byte{byte(id)}) // frozen regression corpus
	}
	// Generated-boot seeds: static valid, jwt valid, unauthenticated;
	// admin/metrics, spoof, request-id, and tracing flag mixes.
	f.Add([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00})
	f.Add([]byte{0x01, 0x01, 0x01, 0x01, 0x01, 0x01})
	f.Add([]byte{0x02, 0x00, 0x01, 0x00, 0x01, 0x00})
	db := startF02BootDB(f.F)
	token, wiring := f02BootGenFixture(f.F, db.loginOrg)
	f.Fuzz(func(t *testing.T, data []byte) {
		t.Helper()
		if len(data) == 1 && data[0] >= 19 && data[0] <= 23 {
			fuzzF02BootCases[int(data[0])](t, db)
			return
		}
		f02BootGenerated(t, data, token, wiring, db)
	})
}

var fuzzF02BootCases = map[int]func(*testing.T, *f02BootDB){
	19: fuzzF0219,
	20: fuzzF0220,
	21: fuzzF0221,
	22: fuzzF0222,
	23: fuzzF0223,
}

func TestFamily02BootRefusesPaidCallsWithoutAccounting(t *testing.T) {
	t.Run("redis-unreachable", func(t *testing.T) { checkBootAdmissionWithoutStore(t, f02DeadRedis()) })
	t.Run("redis-disabled", func(t *testing.T) { checkBootAdmissionWithoutStore(t, nil) })
}

func checkBootAdmissionWithoutStore(t *testing.T, rdb *redis.Client) {
	t.Helper()
	token, wiring := f02BootGenFixture(t, "org-boot-check")
	up := f02UpstreamRecorder(t)
	cfg := f02BootConfig(f02FreeAddr(t), up.srv.URL, "test-static")
	server := f02BootGateway(t, cfg, rdb, wiring, nil)
	for _, tc := range []struct {
		name, credential string
		wantStatus       int
	}{
		{"anonymous", "", http.StatusUnauthorized},
		{"static", "Bearer test-static", http.StatusServiceUnavailable},
		{"jwt", "Bearer " + token, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := f02Chat(t, server.baseURL, tc.credential, "boot-check-"+tc.name, "")
			if count := up.count(); count != 0 {
				t.Fatalf("unexpected provider dispatches: %d", count)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("HTTP %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if tc.wantStatus == http.StatusServiceUnavailable {
				var result struct{ Error struct{ Code string } }
				if err := json.Unmarshal([]byte(body), &result); err != nil || result.Error.Code != "history_unavailable" {
					t.Fatalf("unexpected accounting error envelope: %s", body)
				}
			}
		})
	}
}
