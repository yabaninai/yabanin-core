package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/reireirei/yabanin/pkg/circuit"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/upstream"
	"github.com/stretchr/testify/require"
)

func fuzzAdGapUpstream(f *fuzzSeedRegistrar) {
	f.Helper()
	adGapDispatch(f, adGapVersionRoundTrip, adGapVersionMalformed, adGapVersionWriteFailure,
		adGapLegacyEndpointMatch, adGapLegacyDecryptFailure, adGapProbeRefresh, adGapProbeVersionOutage,
		adGapProbeEvicts, adGapNoOrgModelResolver, adGapAutomaticModel, adGapGlobalBreakerSuccess,
		adGapEmptySingleModel, adGapMissingSingleEndpoint, adGapInvalidSingleClient)
}

func adGapVersionRoundTrip(t *testing.T, _ string) {
	t.Helper()
	var saved string
	fake := &mockRedisForGateway{
		getFn: func(_ context.Context, name string) *redis.StringCmd {
			if name != "orgcreds:ver:org-a" || saved == "" {
				return redis.NewStringResult("", redis.Nil)
			}
			return redis.NewStringResult(saved, nil)
		},
		setFn: func(_ context.Context, name string, value any, ttl time.Duration) *redis.StatusCmd {
			if name != "orgcreds:ver:org-a" || ttl != 168*time.Hour || value != "42" {
				return redis.NewStatusResult("", errors.New("unexpected version write"))
			}
			saved = "42"
			return redis.NewStatusResult("OK", nil)
		},
	}
	store := NewOrgCredsVersionStore(fake, nil)
	version, err := store.GetOrgCredsVersion(t.Context(), "org-a")
	require.NoError(t, err)
	require.Zero(t, version)
	require.NoError(t, store.SetOrgCredsVersion(t.Context(), "org-a", 42))
	version, err = store.GetOrgCredsVersion(t.Context(), "org-a")
	require.NoError(t, err)
	require.Equal(t, int64(42), version)
}

func adGapVersionMalformed(t *testing.T, text string) {
	t.Helper()
	store := NewOrgCredsVersionStore(&stubMCPRedis{values: map[string]string{"orgcreds:ver:org-a": text}}, nil)
	version, err := store.GetOrgCredsVersion(t.Context(), "org-a")
	require.ErrorContains(t, err, "parse org creds version")
	require.Zero(t, version)
}

func adGapVersionWriteFailure(t *testing.T, _ string) {
	t.Helper()
	boom := errors.New("version backend unavailable")
	store := NewOrgCredsVersionStore(&mockRedisForGateway{
		setFn: func(context.Context, string, any, time.Duration) *redis.StatusCmd {
			return redis.NewStatusResult("", boom)
		},
	}, nil)
	require.ErrorIs(t, store.SetOrgCredsVersion(t.Context(), "org-a", 42), boom)
}

func adGapLegacyEndpointMatch(t *testing.T, text string) {
	t.Helper()
	var logs strings.Builder
	gw, keys, info := adGapLegacyGateway(text, adGapDebugLogger(&logs))
	key, use, err := gw.resolveUpstreamKey(t.Context(), "org-a", info)
	require.NoError(t, err)
	require.Equal(t, text, key)
	require.True(t, use.used)
	require.Equal(t, 3, keys.calls(), "exact URL miss, bare URL hit, then decrypt")
	require.Contains(t, logs.String(), "org credential used for upstream key")
	require.NotContains(t, logs.String(), text)
}

func adGapLegacyDecryptFailure(t *testing.T, text string) {
	t.Helper()
	gw, keys, info := adGapLegacyGateway(text, testLogger())
	_, _, err := gw.resolveUpstreamKey(t.Context(), "org-a", info)
	require.NoError(t, err)
	boom := errors.New("credential store unavailable")
	keys.err = boom
	key, use, err := gw.resolveUpstreamKey(t.Context(), "org-a", info)
	require.ErrorIs(t, err, boom)
	require.ErrorContains(t, err, "org credential resolve")
	require.Empty(t, key, "must not disclose the per-model or fallback key")
	require.False(t, use.used)
	require.Equal(t, 4, keys.calls(), "cached probe must not mask a per-request decrypt failure")
}

func adGapLegacyGateway(text string, logger *slog.Logger) (*gateway, *stubOrgKeys, resolver.ModelInfo) {
	keys := &stubOrgKeys{keys: map[string]string{"org-a|openai|https://provider.invalid": text}}
	gw := &gateway{orgCreds: keys, orgCredsProbe: newOrgCredsProbe(keys, nil, 0, logger), log: logger}
	return gw, keys, resolver.ModelInfo{ModelName: "m", Provider: "openai", UpstreamURL: "https://provider.invalid/v1", UpstreamAPIKey: byokPerModelKey}
}

func adGapProbeRefresh(t *testing.T, text string) {
	t.Helper()
	keys, versions, probe, clock := adGapProbeFixture(testLogger())
	adGapProbeCheck(t, probe, false)
	keys.keys["org-a|openai|https://provider.invalid"] = text
	adGapProbeCheck(t, probe, false)
	require.Equal(t, 1, keys.calls(), "negative cache within TTL")
	*clock = clock.Add(30 * time.Second)
	adGapProbeCheck(t, probe, true)
	require.Equal(t, 2, keys.calls(), "expired negative must re-probe without a version bump")
	*clock = clock.Add(30 * time.Second)
	adGapProbeCheck(t, probe, true)
	require.Equal(t, 2, keys.calls(), "expired positive with unchanged version must not re-probe")
	delete(keys.keys, "org-a|openai|https://provider.invalid")
	require.NoError(t, versions.SetOrgCredsVersion(t.Context(), "org-a", 42))
	*clock = clock.Add(30 * time.Second)
	adGapProbeCheck(t, probe, false)
	require.Equal(t, 3, keys.calls(), "a bumped version must refresh the cached positive")
}

func adGapProbeVersionOutage(t *testing.T, text string) {
	t.Helper()
	var logs strings.Builder
	keys, versions, probe, clock := adGapProbeFixture(adGapDebugLogger(&logs))
	keys.keys["org-a|openai|https://provider.invalid"] = text
	adGapProbeCheck(t, probe, true)
	*clock = clock.Add(30 * time.Second)
	versions.getErr = errors.New("version backend unavailable")
	delete(keys.keys, "org-a|openai|https://provider.invalid")
	adGapProbeCheck(t, probe, false)
	require.Equal(t, 2, keys.calls(), "version failure must not hold a stale positive")
	require.Contains(t, logs.String(), "org creds version probe failed; re-probing the store")
}

func adGapProbeFixture(logger *slog.Logger) (*stubOrgKeys, *stubOrgVersions, *orgCredsProbe, *time.Time) {
	keys := &stubOrgKeys{keys: map[string]string{}}
	versions := &stubOrgVersions{versions: map[string]int64{}}
	probe := newOrgCredsProbe(keys, versions, 0, logger)
	clock := time.Unix(1000, 0)
	probe.now = func() time.Time { return clock }
	return keys, versions, probe, &clock
}

func adGapProbeCheck(t *testing.T, probe *orgCredsProbe, want bool) {
	t.Helper()
	ok, err := probe.probe(t.Context(), "org-a", "openai", "https://provider.invalid")
	require.NoError(t, err)
	require.Equal(t, want, ok)
}

func adGapProbeEvicts(t *testing.T, text string) {
	t.Helper()
	keys, _, probe, clock := adGapProbeFixture(testLogger())
	for i := range orgCredsProbeMaxOrgs - 1 {
		probe.entries[fmt.Sprintf("org-%d\x00openai\x00https://provider.invalid", i)] = &orgCredsProbeEntry{loadedAt: *clock}
	}
	probe.entries["expired\x00openai\x00https://provider.invalid"] = &orgCredsProbeEntry{loadedAt: clock.Add(-30 * time.Second)}
	probe.entries["oldest\x00openai\x00https://provider.invalid"] = &orgCredsProbeEntry{loadedAt: clock.Add(-time.Second)}
	keys.keys["org-a|openai|https://provider.invalid"] = text
	adGapProbeCheck(t, probe, true)
	require.Len(t, probe.entries, orgCredsProbeMaxOrgs)
	require.NotContains(t, probe.entries, "expired\x00openai\x00https://provider.invalid")
	require.NotContains(t, probe.entries, "oldest\x00openai\x00https://provider.invalid")
	require.Contains(t, probe.entries, "org-a\x00openai\x00https://provider.invalid")
}

func adGapNoOrgModelResolver(t *testing.T, text string) {
	t.Helper()
	gw := &gateway{res: stubModelResolver{text: {ModelName: text, Enabled: true}}}
	info, found, err := gw.resolveOrgModelInfo(t.Context(), "", text)
	require.NoError(t, err)
	require.False(t, found)
	require.Empty(t, info)
	info, found, err = gw.resolveOrgModelInfo(t.Context(), "org-a", text)
	require.NoError(t, err)
	require.False(t, found, "a global-only resolver cannot resolve org models")
	require.Empty(t, info)
}

func adGapAutomaticModel(t *testing.T, text string) {
	t.Helper()
	gw := &gateway{cfg: config.Gateway{FallbackModel: text, FallbackKey: byokPerModelKey}}
	info, err := gw.resolveModelInfo(t.Context(), "auto")
	require.NoError(t, err)
	require.Equal(t, text, info.ModelName)
	require.Equal(t, byokPerModelKey, info.UpstreamAPIKey)
	require.True(t, info.Enabled)
}

func adGapGlobalBreakerSuccess(t *testing.T, _ string) {
	t.Helper()
	up := newRT03Upstream(t, nil)
	models := stubModelResolver{"m1": {ModelName: "m1", Provider: "openai", UpstreamURL: up.srv.URL, Enabled: true}}
	gw := circuitGateway(t, up.srv.URL, models, circuit.ScopeGlobal, 1)
	store := &fakeInvocationStore{}
	gw.invocations = store
	rec := rt02Post(t, gw, rt03ChatBody, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, circuit.StateClosed, gw.circuits.State(circuit.GlobalBreakerKey))
	gw.circuits.RecordFailure(circuit.GlobalBreakerKey)
	rec = rt02Post(t, gw, rt03ChatBody, nil)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"error":{"message":"upstream provider unavailable","type":"service_unavailable_error"}}`, rec.Body.String())
	require.Equal(t, 1, up.totalCalls())
	require.Len(t, store.facts, 1)
	require.NotEmpty(t, store.admitted)
	require.True(t, refusalAdmissionsClosed(store.admitted, store.voided, store.admitted[0].InvocationID))
}

func adGapEmptySingleModel(t *testing.T, _ string) {
	t.Helper()
	adGapSingleRefused(t, resolver.ModelInfo{}, "empty premium model")
}

func adGapMissingSingleEndpoint(t *testing.T, text string) {
	t.Helper()
	adGapSingleRefused(t, resolver.ModelInfo{ModelName: text}, "no upstream configured for model "+text)
}

func adGapInvalidSingleClient(t *testing.T, text string) {
	t.Helper()
	adGapSingleRefused(t, resolver.ModelInfo{ModelName: text, UpstreamURL: "ftp://provider.invalid"}, "resolve upstream client for model "+text)
}

func adGapSingleRefused(t *testing.T, model resolver.ModelInfo, message string) {
	t.Helper()
	gw := &gateway{pool: upstream.NewPool(upstream.Options{})}
	resp, err := gw.callUpstreamSingle(t.Context(), model, []byte(`{"messages":[{"role":"user","content":"hi"}]}`))
	require.ErrorContains(t, err, message)
	require.Nil(t, resp)
}

func adGapDebugLogger(logs *strings.Builder) *slog.Logger {
	return slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
}
