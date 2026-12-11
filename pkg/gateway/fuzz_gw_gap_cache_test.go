package cli

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/stretchr/testify/require"
)

func fuzzGwGapCache(f *fuzzSeedRegistrar) {
	gwGapDispatch(f, gwGapCacheMinimal, gwGapCacheEmbedder, gwGapCachePackMismatch,
		gwGapBuildBrokenHeadPack)
}

// gwGapCacheEnv isolates the cache wiring inputs: the only embedder and pack
// values in effect are the ones the posture sets.
func gwGapCacheEnv(t *testing.T, packDir string) {
	t.Helper()
	for _, name := range []string{
		"YABANIN_EMBEDDER_BASE_URL", "YABANIN_EMBEDDER_MODEL",
		"YABANIN_EMBEDDER_API_KEY", "YABANIN_EMBEDDER_QUERY_PREFIX",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("YABANIN_ML_PACK_DIR", packDir)
}

func gwGapCacheMinimal(t *testing.T, _ string) {
	t.Helper()
	gwGapCacheEnv(t, "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w, gw, logs := wireTestDeps(t, ctx, config.Gateway{CacheEnabled: true})
	w.policy = PolicyWiring{Mode: PolicyModeOff}

	require.NoError(t, wireCacheService(ctx, w, gw))

	require.NotNil(t, gw.cacheSvc)
	require.Same(t, gw.cacheSvc, gw.cache)
	require.NotNil(t, gw.cleaner)
	for _, want := range []string{
		"cache enabled but no embedder configured — exact-Redis cache active",
		"embed cache initialized",
		"cache experiment store initialized",
		"cache service initialized",
	} {
		require.Contains(t, logs.String(), want)
	}
	// The off mode is a deployment mistake worth exactly one warning, and no
	// pack or embedder was processed.
	const gated = "cache enabled but the policy mode is off/unset"
	require.Equal(t, 1, strings.Count(logs.String(), gated))
	require.NotContains(t, logs.String(), "model pack")
	require.NotContains(t, logs.String(), "semantic cache enabled")
}

// gwGapCacheEmbedder boots the cache on a verified pack whose id is the
// configured embedder model: the HTTP embedder is wired and an enforcing
// policy mode stays silent about gating.
func gwGapCacheEmbedder(t *testing.T, _ string) {
	t.Helper()
	gwGapCacheEnv(t, wirePackFixture(t, nil))
	t.Setenv("YABANIN_EMBEDDER_BASE_URL", "http://embed.invalid:6006")
	t.Setenv("YABANIN_EMBEDDER_MODEL", "BAAI/bge-small-en-v1.5")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w, gw, logs := wireTestDeps(t, ctx, config.Gateway{CacheEnabled: true})
	w.policy = PolicyWiring{Mode: PolicyModeEnforce}

	require.NoError(t, wireCacheService(ctx, w, gw))

	require.NotNil(t, gw.cacheSvc)
	require.Contains(t, logs.String(), "model pack attached — verified on disk, no download")
	require.Contains(t, logs.String(), "pack_id=BAAI/bge-small-en-v1.5")
	require.Contains(t, logs.String(), "semantic cache enabled")
	require.Contains(t, logs.String(), "embedder_base_url=http://embed.invalid:6006")
	require.NotContains(t, logs.String(), "policy mode is off/unset")
}

// gwGapCachePackMismatch verifies an intact pack that names another model:
// startup proceeds on the operator-supplied embedder model, and the unused
// pack is reported instead of silently adopted.
func gwGapCachePackMismatch(t *testing.T, text string) {
	t.Helper()
	gwGapCacheEnv(t, wirePackFixture(t, nil))
	t.Setenv("YABANIN_EMBEDDER_BASE_URL", "http://embed.invalid:6006")
	t.Setenv("YABANIN_EMBEDDER_MODEL", "operator/"+text)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w, gw, logs := wireTestDeps(t, ctx, config.Gateway{CacheEnabled: true})
	w.policy = PolicyWiring{Mode: PolicyModeShadow}

	require.NoError(t, wireCacheService(ctx, w, gw))

	require.NotNil(t, gw.cacheSvc)
	logsText := logs.String()
	require.Contains(t, logsText, "attached model pack does not match the configured embedder model")
	require.Contains(t, logsText, "embedder_model=operator/"+text)
	require.Contains(t, logsText, "provenance is the operator's supply chain")
	require.Contains(t, logsText, "semantic cache enabled")
	require.NotContains(t, logsText, "model pack attached — verified on disk")
	require.NotContains(t, logsText, "policy mode is off/unset")
}

// gwGapBuildBrokenHeadPack drives the composition root: a tampered head pack
// refuses the whole gateway build at the classifier consumer, after the
// egress and accounting facets already built, and returns no gateway.
func gwGapBuildBrokenHeadPack(t *testing.T, _ string) {
	t.Helper()
	dir := wirePackFixture(t, nil)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "model.safetensors"), []byte("tampered"), 0o600))
	t.Setenv("YABANIN_ML_PACK_DIR", dir)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := packCompositionConfig(false)
	cfg.ClassifierServiceURL = "http://classifier.invalid:8080"
	w, _, _ := wireTestDeps(t, ctx, cfg)

	gw, err := buildGateway(cfg, w.rdb, w.pool, slog.New(slog.DiscardHandler), ctx,
		JWTWiring{}, CircuitScopeWiring{})

	require.ErrorContains(t, err, "startup refused (R058 model pack)")
	require.ErrorContains(t, err, "digest mismatch")
	require.Nil(t, gw)
}
