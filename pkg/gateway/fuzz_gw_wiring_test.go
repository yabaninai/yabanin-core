package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/encryption"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/kms"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/toolexec"
	"github.com/stretchr/testify/require"
)

func fuzzGwGapWiring(f *fuzzSeedRegistrar) {
	gwGapDispatch(f, gwGapKeyset(true), gwGapKeyset(false), gwGapInvalidSigner,
		gwGapProxyRoutes, gwGapProxyInvalid, gwGapProxyPoolless,
		gwGapMemoryRouting, gwGapRegionalRouting, gwGapAffinityDegraded,
		gwGapMissingHistory, gwGapPoollessHistory, gwGapMetering, gwGapCapsOnly, gwGapLimitsMissingRedis,
		gwGapLineageFailure, gwGapLineageUnencrypted, gwGapRedisClassifier, gwGapInvalidFetch)
}

func gwGapInvalidFetch(t *testing.T, text string) {
	t.Helper()
	w, gw, _ := gwGapWiring(t)
	gw.toolPolicies = fuzzToolEngine()
	require.NoError(t, buildGatewayEgress(t.Context(), w, gw))
	res, err := gw.toolExec.ExecuteGuarded(t.Context(), "tenant", "agent", toolexec.ToolHTTPRequest, []byte(`{"url":"unknown://`+text+`"}`))
	require.Nil(t, res)
	var blocked *toolexec.ExecError
	require.ErrorAs(t, err, &blocked)
	require.Equal(t, toolexec.ErrCodeSSRF, blocked.Code)
	require.Contains(t, blocked.Message, "url scheme must be http or https")
}

// Closing the lazy pool before construction makes every attempted query fail
// immediately. The Redis dialer likewise never opens a connection.
func gwGapWiring(t *testing.T) (*gatewayWiring, *gateway, *captureLog) {
	t.Helper()
	deps, gw, _ := wireTestDeps(t, t.Context(), config.Gateway{})
	deps.pool.Close()
	logs := &captureLog{}
	w := &gatewayWiring{pool: deps.pool, l: slog.New(logs)}
	w.rdb = redis.NewClient(&redis.Options{Dialer: seedMcpBackendRejectDial, MaxRetries: -1, DialerRetries: 1})
	rdb := w.rdb
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	w.adminStore = adminstore.New(w.pool, w.l, nil)
	gw.log = w.l
	return w, gw, logs
}

func gwGapKeyset(valid bool) func(*testing.T, string) {
	return func(t *testing.T, text string) {
		t.Helper()
		w, _, logs := gwGapWiring(t)
		sum := sha256.Sum256([]byte("gateway fixture"))
		w.cfg.EncryptionKey = hex.EncodeToString(sum[:])
		w.cfg.CacheHMACSecret = w.cfg.EncryptionKey
		path := filepath.Join(t.TempDir(), "keyset.json")
		want := "versioned credential keyset configured but unusable"
		if valid {
			require.NoError(t, kms.SaveKeysetFile(path, kms.Keyset{Current: 1, Versions: []kms.VersionedKey{{Version: 1, Key: sum[:]}}}))
			want = "versioned keyset adopted"
		}
		t.Setenv("YABANIN_KMS_KEYSET_FILE", path)
		built, err := newGatewayWiring(w.cfg, w.rdb, w.pool, w.l, t.Context(), PolicyWiring{}, JWTWiring{}, CircuitScopeWiring{})
		require.NoError(t, err)
		require.NotNil(t, built.enc)
		require.NotNil(t, built.signer)
		require.Contains(t, logs.String(), "plaintext upstream_api_key migration failed")
		require.Contains(t, logs.String(), want)
	}
}

func gwGapInvalidSigner(t *testing.T, text string) {
	t.Helper()
	var cfg config.Gateway
	cfg.CacheHMACSecret = text
	w, err := newGatewayWiring(cfg, nil, nil, testLogger(), t.Context(), PolicyWiring{}, JWTWiring{}, CircuitScopeWiring{})
	require.ErrorContains(t, err, "invalid cache_hmac_secret")
	require.Nil(t, w)
}

func gwGapProxyRoutes(t *testing.T, text string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.cfg.MCPGatewayEnabled = true
	w.cfg.A2AGatewayEnabled = true
	w.cfg.CircuitEnabled = true
	w.cfg.UpstreamResponseHeaderTimeout = "7s"
	w.cfg.UpstreamNonStreamTimeout = "12s"
	require.NoError(t, buildGatewayEgress(t.Context(), w, gw))
	require.NotNil(t, gw.circuits)
	require.Empty(t, gw.mcpAgentName(t.Context(), text))
	require.Contains(t, logs.String(), "creds_version_store=true")
	gw.rateLimits = newKeyRateLimiter(w.rdb, w.adminStore, w.l)
	r := chi.NewRouter()
	gw.routes(r)
	for _, path := range []string{"/mcp", "/api/mcp/invoke", "/api/a2a/send"} {
		require.True(t, matchRegistered(r, http.MethodPost, path), path)
	}
	require.True(t, matchRegistered(r, http.MethodGet, "/api/mcp/auth/example/callback"))
}

func gwGapProxyInvalid(t *testing.T, _ string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.cfg.MCPGatewayEnabled, w.cfg.A2AGatewayEnabled = true, true
	w.cfg.MCPAllowedUpstreams = []string{"bad*entry"}
	w.cfg.A2AAllowedUpstreams = w.cfg.MCPAllowedUpstreams
	require.NoError(t, buildGatewayEgress(t.Context(), w, gw))
	require.Nil(t, gw.toolExec)
	require.Nil(t, gw.mcpProxy)
	require.Nil(t, gw.a2aProxy)
	require.Contains(t, logs.String(), "tool executor disabled")
}

func gwGapProxyPoolless(t *testing.T, _ string) {
	t.Helper()
	w := &gatewayWiring{l: testLogger()}
	w.cfg.MCPGatewayEnabled, w.cfg.A2AGatewayEnabled = true, true
	var gw gateway
	require.NoError(t, buildGatewayEgress(t.Context(), w, &gw))
	r := chi.NewRouter()
	gw.routes(r)
	require.False(t, matchRegistered(r, http.MethodPost, "/mcp"))
	require.False(t, matchRegistered(r, http.MethodPost, "/api/a2a/send"))
	s, ok := orgCredsPoolStore(w.adminStore)
	require.False(t, ok)
	require.Nil(t, s)
}

func gwGapMemoryRouting(t *testing.T, text string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.rdb = nil
	w.cfg.QualityResultsDir = t.TempDir()
	w.cfg.EffortModels = " O3, , Think "
	w.cfg.EffortRoutingEnabled = true
	w.cfg.SessionAffinityEnabled = true
	w.cfg.TimeRoutingEnabled = true
	w.cfg.TimeCheapWindow = "02:30-04:45"
	w.cfg.ClassifierABEnabled = true
	var err error
	sum := sha256.Sum256([]byte("gateway fixture"))
	w.enc, err = encryption.New(hex.EncodeToString(sum[:]))
	require.NoError(t, err)
	gw.cfg = w.cfg
	_, err = buildGatewayRouting(t.Context(), w, gw)
	require.NoError(t, err)
	require.Equal(t, []string{"o3", "think"}, gw.effortModels)
	require.Empty(t, gw.effortForModel(text))
	require.Equal(t, "high", gw.effortForModel("vendor-O3"))
	require.Contains(t, logs.String(), filepath.Join(w.cfg.QualityResultsDir, "approvals.json"))
	require.NotNil(t, gw.abAssigner)
	require.True(t, gw.timeRoutingEnabled)
	require.Equal(t, 150*time.Minute, gw.timeCheapWindow.Start)
	require.Contains(t, logs.String(), "backend=memory")
	require.Equal(t, adminstore.RoutingModeAuto, gw.routingModeLoader(t.Context(), text).RoutingMode)
	rollouts, err := canarySnapshotLoader(w.adminStore).LoadCanaryRollouts(t.Context(), text)
	require.Error(t, err)
	require.Empty(t, rollouts)
}

func gwGapAffinityDegraded(t *testing.T, _ string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.rdb = nil
	w.cfg.SessionAffinityEnabled = true
	w.cfg.SessionAffinityBackend = "redis"
	w.cfg.TimeRoutingEnabled = true
	w.cfg.TimeCheapWindow = "invalid"
	_, err := buildGatewayRouting(t.Context(), w, gw)
	require.NoError(t, err)
	require.Contains(t, logs.String(), "falling back to memory")
	require.NotNil(t, gw.sessionAffinity)
	require.False(t, gw.timeRoutingEnabled)
}

func gwGapRegionalRouting(t *testing.T, text string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.cfg.Region = "local"
	w.cfg.Regions = config.RegionMap{"local": {Name: "local"}}
	w.cfg.SessionAffinityEnabled = true
	w.cfg.SessionAffinityBackend = "redis"
	_, err := buildGatewayRouting(t.Context(), w, gw)
	require.NoError(t, err)
	require.Contains(t, logs.String(), "backend=redis")
	r := chi.NewRouter()
	gw.routes(r)
	h := gw.failoverMiddlewareFunc(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	result := httptest.NewRecorder()
	h.ServeHTTP(result, req)
	require.Equal(t, http.StatusNoContent, result.Code)
	req.Header.Set("X-Org-Id", text)
	result = httptest.NewRecorder()
	h.ServeHTTP(result, req)
	require.Equal(t, http.StatusServiceUnavailable, result.Code)
	require.Contains(t, result.Body.String(), "region_unavailable")
}

func gwGapMissingHistory(t *testing.T, text string) {
	t.Helper()
	gw, err := buildGateway(historyArmedCfg(text, ""), nil, nil, testLogger(), t.Context(), JWTWiring{}, CircuitScopeWiring{})
	require.ErrorContains(t, err, "requires Redis")
	require.Nil(t, gw)
}

func gwGapPoollessHistory(t *testing.T, text string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.pool = nil
	w.cfg = historyArmedCfg(text, "reject")
	require.NoError(t, buildGatewayAccounting(t.Context(), w, gw))
	require.Contains(t, logs.String(), "probe_stream="+text)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	rec := httptest.NewRecorder()
	_, ok := gw.reservationPlan(rec, req, "chat.completions", budget.Request{})
	require.False(t, ok)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), "history_unavailable")
}

func gwGapMetering(t *testing.T, text string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.cfg.HistoryAdmissionEnabled = true
	w.cfg.EventStream = text
	w.cfg.Reservations = "shadow"
	w.cfg.CreditsCacheTTL = "19s"
	w.cfg.FairAdmissionEnabled = true
	w.cfg.FairAdmissionCapacity = 11
	w.cfg.FairAdmissionMaxPerTenant = 3
	w.cfg.FairAdmissionQueueLimit = 7
	w.cfg.TaskTokenBudget = 15
	t.Setenv("YABANIN_KEY_RATE_LIMITS", "1")
	t.Setenv("YABANIN_ORG_CAPS", "enforce")
	require.NoError(t, buildGatewayAccounting(t.Context(), w, gw))
	t.Cleanup(gw.admission.Stop)
	require.NotNil(t, gw.rateLimits)
	require.NotNil(t, gw.rateLimits.caps)
	require.NotNil(t, gw.fair)
	require.NotNil(t, gw.tokenBudget)
	for _, want := range []string{"capacity=11", "max_per_tenant=3", "queue_limit=7", "cache_ttl=19s", "reservations_gate=shadow", "probe_stream=" + text} {
		require.Contains(t, logs.String(), want)
	}
}

func gwGapCapsOnly(t *testing.T, text string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.cfg.HistoryAdmissionEnabled = true
	w.cfg.EventStream = text
	t.Setenv("YABANIN_KEY_RATE_LIMITS", "0")
	t.Setenv("YABANIN_ORG_CAPS", "shadow")
	require.NoError(t, buildGatewayAccounting(t.Context(), w, gw))
	require.NotNil(t, gw.rateLimits)
	require.NotNil(t, gw.rateLimits.caps)
	require.Contains(t, logs.String(), "history-only admission controller")
	require.Contains(t, logs.String(), "probe_stream="+text)
}

func gwGapLimitsMissingRedis(t *testing.T, _ string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.rdb = nil
	t.Setenv("YABANIN_KEY_RATE_LIMITS", "1")
	t.Setenv("YABANIN_ORG_CAPS", "enforce")
	require.NoError(t, buildGatewayAccounting(t.Context(), w, gw))
	require.Nil(t, gw.rateLimits)
	require.Contains(t, logs.String(), "key rate limits disabled")
	require.Contains(t, logs.String(), "org caps disabled")
}

func gwGapLineageFailure(t *testing.T, text string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.cfg.LineageEnabled = true
	w.cfg.TaskTag = text
	sum := sha256.Sum256([]byte("gateway fixture"))
	w.cfg.EncryptionKey = hex.EncodeToString(sum[:])
	gw.guardHooks = guardhooks.New(guardhooks.ModeDeny)
	buildGatewayCompliance(t.Context(), w, gw)
	t.Cleanup(func() { gw.lineageAsync.Close(time.Second) })
	require.Equal(t, text, gw.taskTag)
	require.Contains(t, logs.String(), "plaintext lineage key migration failed")
	gw.residencyEnforcer.Enforce(t.Context(), text, "model", "US", "family")
	require.Contains(t, logs.String(), "residency region lookup failed")
	var ev eventpub.Event
	gw.attachLineage(t.Context(), text, "req", "model", resolver.ModelInfo{Provider: "openai", Region: "US"}, nil, &ev, w.l)
	require.Contains(t, logs.String(), "lineage key retrieval failed")
	require.Empty(t, ev.RegionEvidence)
}

func gwGapLineageUnencrypted(t *testing.T, text string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.cfg.LineageEnabled = true
	w.cfg.EncryptionKey = text
	w.cfg.TaskTag = "bad tag"
	buildGatewayCompliance(t.Context(), w, gw)
	t.Cleanup(func() { gw.lineageAsync.Close(time.Second) })
	require.Empty(t, gw.taskTag)
	require.Contains(t, logs.String(), "signing will use raw keys")
	require.Contains(t, logs.String(), "invalid task tag")
}

func gwGapRedisClassifier(t *testing.T, _ string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.pool = nil
	ml, err := wireClassifier(t.Context(), w, gw)
	require.NoError(t, err)
	require.Nil(t, ml)
	require.NotNil(t, gw.classifier)
	require.Contains(t, logs.String(), "redis-only")
}
