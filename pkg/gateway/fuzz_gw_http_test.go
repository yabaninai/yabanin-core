package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/reireirei/yabanin/pkg/classifier"
	"github.com/reireirei/yabanin/pkg/config"
	evaluator "github.com/reireirei/yabanin/pkg/rulesengine"
	"github.com/reireirei/yabanin/pkg/shadow"
	"github.com/stretchr/testify/require"
)

func fuzzGwGapHTTP(f *fuzzSeedRegistrar) {
	gwGapDispatch(f, gwGapJudge, gwGapShadow(true), gwGapShadow(false), gwGapServerInvalid,
		gwGapServerReadiness, gwGapHeaderMalformed, gwGapHeaderBounds, gwGapHeaderCap,
		gwGapDebugDenied, gwGapDebugAllowed, gwGapDebugWriteError, gwGapHealthDraining,
		gwGapScrape(false), gwGapScrape(true), gwGapDecision, gwGapSnapshot, gwGapClock, gwGapPeers,
		gwGapMetricConflict, gwGapAdminListen, gwGapHealthPong)
}

func gwGapJudge(t *testing.T, text string) {
	t.Helper()
	type call struct{ model, auth string }
	arrived := make(chan call, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			t.Error(err)
		}
		arrived <- call{data.Model, r.Header.Get("Authorization")}
		http.Error(w, "fixture refusal", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	w, gw, logs := gwGapWiring(t)
	w.cfg.EvalgateURL, w.cfg.EvalgateModel, w.cfg.EvalgateAPIKey = srv.URL, text, "judge-key"
	buildGatewayObservability(t.Context(), w, gw, classifier.NewMLClassifier(srv.URL, w.l))
	_, measured, err := gw.judge.EvaluateMeasured(t.Context(), "prompt", "cheap", "premium", nil)
	require.Error(t, err)
	require.Equal(t, http.StatusServiceUnavailable, measured.Status)
	require.Equal(t, call{text, "Bearer judge-key"}, <-arrived)
	require.Contains(t, logs.String(), "calibration refresher started")
}

func gwGapShadow(withStore bool) func(*testing.T, string) {
	return func(t *testing.T, text string) {
		t.Helper()
		w, gw, _ := gwGapWiring(t)
		if !withStore {
			w.adminStore = nil
		}
		w.cfg.Shadow.Enabled = true
		w.cfg.Shadow.Model = text
		w.cfg.Shadow.SampleRate = 1
		gwGapRestoreShadow(t)
		configureShadowDispatcher(w, gw)
		require.NotNil(t, gw.shadow)
		mirror, reason := gw.shadow.ShouldMirror(t.Context(), "primary", "tenant")
		if withStore {
			// gwGapWiring closes the pool, so the tenant's region cannot be confirmed.
			require.False(t, mirror)
			require.Equal(t, shadow.SkipResidency, reason)
		} else {
			require.True(t, mirror)
			require.Equal(t, shadow.SkipNone, reason)
		}
		require.Equal(t, text, gw.shadow.Status().Model)
	}
}

func gwGapRestoreShadow(t *testing.T) {
	t.Helper()
	previous := testutil.ToFloat64(shadow.Enabled)
	t.Cleanup(func() { shadow.Enabled.Set(previous) })
}

func gwGapServerInvalid(t *testing.T, _ string) {
	t.Helper()
	err := RunGatewayServer(config.Gateway{}, nil, nil, nil, testLogger(), t.Context())
	require.EqualError(t, err, "invalid gateway config: listen_address is required")
}

func gwGapServerReadiness(t *testing.T, text string) {
	t.Helper()
	t.Setenv("YABANIN_READINESS_DRAIN_DELAY", text)
	var gw gateway
	err := startGatewayServers(&gw, chi.NewRouter(), config.Gateway{}, testLogger(), t.Context())
	require.ErrorContains(t, err, "invalid YABANIN_READINESS_DRAIN_DELAY")
	require.Nil(t, gw.drain)
}

func gwGapHeaderMalformed(t *testing.T, text string) {
	t.Helper()
	t.Setenv("YABANIN_READINESS_DRAIN_DELAY", "0s")
	t.Setenv("YABANIN_HTTP_MAX_HEADER_BYTES", text)
	r := chi.NewRouter()
	err := startGatewayServers(&gateway{}, r, config.Gateway{}, testLogger(), t.Context())
	require.ErrorContains(t, err, "must be an integer")
	srv, err := newGatewayAdminServer(":0", r, time.Second, time.Second, time.Second)
	require.ErrorContains(t, err, "must be an integer")
	require.Nil(t, srv)
}

func gwGapHeaderBounds(t *testing.T, _ string) {
	t.Helper()
	t.Setenv("YABANIN_HTTP_MAX_HEADER_BYTES", "16777217")
	n, err := gatewayMaxHeaderBytes()
	require.ErrorContains(t, err, "must be between 1 and 16777216 bytes")
	require.Zero(t, n)
}

func gwGapHeaderCap(t *testing.T, _ string) {
	t.Helper()
	t.Setenv("YABANIN_HTTP_MAX_HEADER_BYTES", "16777216")
	srv, err := newGatewayHTTPServer(":0", chi.NewRouter())
	require.NoError(t, err)
	require.Equal(t, 16<<20, srv.MaxHeaderBytes)
}

func gwGapDebugDenied(t *testing.T, text string) {
	t.Helper()
	var gw gateway
	gw.cfg.APIKey = text
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/", nil)
	req.Header.Set("Authorization", "Bearer "+text)
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	rec := httptest.NewRecorder()
	gw.gatedPprof("index")(rec, req)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), "forbidden")
}

func gwGapDebugAllowed(t *testing.T, text string) {
	t.Helper()
	var gw gateway
	gw.cfg.APIKey = text
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/cmdline", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+text)
	rec := httptest.NewRecorder()
	gw.gatedPprof("cmdline")(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, strings.Join(os.Args, "\x00"), rec.Body.String())
}

func gwGapDebugWriteError(t *testing.T, text string) {
	t.Helper()
	var gw gateway
	gw.cfg.APIKey = text
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/vars", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("Authorization", "Bearer "+text)
	writer := newG2FailWriter()
	previous, output := slog.Default(), log.Writer()
	logs := &captureLog{}
	slog.SetDefault(slog.New(logs))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(output)
	})
	gw.debugVars(writer, req)
	require.Equal(t, "application/json", writer.Header().Get("Content-Type"))
	require.Contains(t, logs.String(), "failed to encode debug vars response")
}

func gwGapMetricConflict(t *testing.T, _ string) {
	t.Helper()
	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(prometheus.NewGauge(prometheus.GaugeOpts{Name: "yabanin_shadow_enabled", Help: "fixture with incompatible descriptor"})))
	prev := prometheus.DefaultRegisterer
	prometheus.DefaultRegisterer = reg
	t.Cleanup(func() { prometheus.DefaultRegisterer = prev })
	var cfg config.Gateway
	cfg.Shadow.Enabled, cfg.MetricsEnabled = true, true
	logs := &captureLog{}
	mountGatewayMetrics(chi.NewRouter(), cfg, slog.New(logs))
	require.Contains(t, logs.String(), "shadow metric registration failed")
	require.Contains(t, logs.String(), "yabanin_shadow_enabled")
}

func gwGapAdminListen(t *testing.T, _ string) {
	t.Helper()
	t.Setenv("YABANIN_HTTP_MAX_HEADER_BYTES", "2048")
	t.Setenv("YABANIN_READINESS_DRAIN_DELAY", "0s")
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		var cfg config.Gateway
		cfg.ListenAddr, cfg.AdminListen = "127.0.0.1:65536", "127.0.0.1:65537"
		logs := &captureLog{}
		err := startGatewayServers(&gateway{}, chi.NewRouter(), cfg, slog.New(logs), t.Context())
		require.ErrorContains(t, err, "gateway listen failed")
		synctest.Wait()
		require.Contains(t, logs.String(), "admin listen failed")
	})
}

// The client negotiates RESP2 on a pipe. The only supported application
// command is PING; even an unexpected handshake command cannot dial out.
func gwGapHealthPong(t *testing.T, _ string) {
	t.Helper()
	var workers sync.WaitGroup
	rdb := redis.NewClient(&redis.Options{Protocol: 2, DisableIdentity: true, MaxRetries: -1, DialerRetries: 1,
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			workers.Go(func() { gwGapPingServer(server) })
			return client, nil
		}})
	t.Cleanup(func() { require.NoError(t, rdb.Close()); workers.Wait() })
	var gw gateway
	gw.rdb = rdb
	r := chi.NewRouter()
	healthHandler(&gw, r, testLogger())
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var body map[string]string
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, "up", body["redis"])
	require.Equal(t, "ok", body["status"])
}

// gwGapReadPingCommand reads one RESP command and returns its first word;
// ok is false when the stream ends or carries a malformed or oversized member.
func gwGapReadPingCommand(r *bufio.Reader) (command string, ok bool) {
	var count int
	if _, err := fmt.Fscanf(r, "*%d\r\n", &count); err != nil {
		return "", false
	}
	for range count {
		var n int
		if _, err := fmt.Fscanf(r, "$%d\r\n", &n); err != nil || n < 0 || n > 1024 {
			return "", false
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return "", false
		}
		if command == "" {
			command = string(buf[:n])
		}
	}
	return command, true
}

func gwGapPingServer(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	for {
		command, ok := gwGapReadPingCommand(r)
		if !ok {
			return
		}
		reply := "-ERR unknown command\r\n"
		if strings.EqualFold(command, "ping") {
			reply = "+PONG\r\n"
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

func gwGapHealthDraining(t *testing.T, _ string) {
	t.Helper()
	var gw gateway
	gw.drain = &DrainReadiness{}
	gw.drain.SetDraining()
	r := chi.NewRouter()
	logs := &captureLog{}
	healthHandler(&gw, r, slog.New(logs))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.JSONEq(t, `{"status":"draining"}`, rec.Body.String())
	r.ServeHTTP(newG2FailWriter(), req)
	require.Contains(t, logs.String(), "health encode error")
}

func gwGapScrape(authorized bool) func(*testing.T, string) {
	return func(t *testing.T, text string) {
		t.Helper()
		var gw gateway
		gw.cfg.MetricsBearerKey = text
		r := chi.NewRouter()
		gw.registerMetrics(r, testLogger())
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil)
		if authorized {
			req.Header.Set("Authorization", "Bearer "+text)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if authorized {
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), "go_goroutines")
		} else {
			require.Equal(t, http.StatusUnauthorized, rec.Code)
			require.Equal(t, "unauthorized\n", rec.Body.String())
		}
	}
}

func gwGapDecision(t *testing.T, text string) {
	t.Helper()
	var gw gateway
	gw.cfg.DecisionEventEnabled = true
	d := routingDecision{From: text}
	require.JSONEq(t, `{"source":"passthrough","from":"`+text+`"}`, gw.decisionJSON("passthrough", d))
	d.Confidence = math.NaN()
	require.Empty(t, gw.decisionJSON("tier_router", d))
}

func gwGapSnapshot(t *testing.T, text string) {
	t.Helper()
	var gw gateway
	gw.eng = evaluator.NewSnapshotCache(0, 0)
	first := gw.ruleSnapshot(text, nil)
	require.Same(t, first, gw.ruleSnapshot(text, nil))
	require.NotSame(t, first, gw.ruleSnapshot("other", nil))
}

func gwGapClock(t *testing.T, _ string) {
	t.Helper()
	var gw gateway
	fixed := time.Unix(12345, 678)
	gw.nowFn = func() time.Time { return fixed }
	require.Equal(t, fixed, gw.now())
}

func gwGapPeers(t *testing.T, text string) {
	t.Helper()
	peers := getPeerURLs(config.RegionMap{"active": {Name: text, GatewayURL: "https://peer.invalid"}, "offline": {Name: "offline"}})
	require.Len(t, peers, 1)
	require.Equal(t, text, peers[0].Region)
	require.Equal(t, "https://peer.invalid", peers[0].URL)
}
