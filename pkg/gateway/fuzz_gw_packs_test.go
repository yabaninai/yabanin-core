package cli

import (
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/stretchr/testify/require"
)

func fuzzGwGapPacks(f *fuzzSeedRegistrar) {
	gwGapDispatch(f, gwGapSignedGuard, gwGapShadowGuard, gwGapUntrustedGuard,
		gwGapGuardRefusal("golden,golden", "", "duplicate active pack ID"),
		gwGapGuardRefusal("..", "", "invalid active pack ID"),
		gwGapGuardRefusal("absent", "", "read manifest"),
		gwGapGuardRefusal("golden", "unknown", "invalid YABANIN_GUARD_PACK_MODE"),
		gwGapGuardRefusal("", "", "no active pack IDs"), gwGapBrokenVerifier,
		gwGapGuardRoot("testdata/guardpack/absent", "not accessible"),
		gwGapGuardRoot("testdata/guardpack/golden/manifest.json", "not a directory"),
		gwGapProvenance, gwGapUnknownOrigin, gwGapBrokenCachePack,
		gwGapClassifierPack(true), gwGapClassifierPack(false), gwGapBrokenClassifierPack)
}

func gwGapSignedGuard(t *testing.T, text string) {
	t.Helper()
	priv, pub := signingKeyFixture(t)
	root := t.TempDir()
	writeSignedGuardPackFixture(t, root, "signed", "1", wiredSignedPattern, priv, "release")
	signedWiringEnv(t, root, writeVerifierKeyDir(t, "release", pub))
	var cfg config.Gateway
	cfg.GuardMode = "deny"
	gw, err := buildGateway(cfg, nil, nil, testLogger(), t.Context(), JWTWiring{}, CircuitScopeWiring{}, PolicyWiring{})
	require.NoError(t, err)
	_, err = gw.applyEgressGuards([]byte("WIRED_SIGNED_MARKER_42 " + text))
	require.ErrorIs(t, err, guardhooks.ErrDenied)
}

func gwGapShadowGuard(t *testing.T, text string) {
	t.Helper()
	signedWiringEnv(t, "testdata/guardpack", "")
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "golden")
	t.Setenv("YABANIN_GUARD_PACK_MODE", "shadow")
	var gw gateway
	w := &gatewayWiring{l: testLogger()}
	w.cfg.GuardMode = "deny"
	gw.log = w.l
	require.NoError(t, loadGuardHooks(t.Context(), w, &gw))
	require.Equal(t, guardhooks.ModeLog, gw.guardHook().Mode())
	body := []byte("GOLDEN_BLOCK_VALUE " + text)
	out, err := gw.applyEgressGuards(body)
	require.NoError(t, err)
	require.Equal(t, body, out)
}

func gwGapUntrustedGuard(t *testing.T, _ string) {
	t.Helper()
	root := t.TempDir()
	priv, _ := signingKeyFixture(t)
	writeSignedGuardPackFixture(t, root, "signed", "1", wiredSignedPattern, priv, "release")
	signedWiringEnv(t, root, "")
	gw, err := buildGateway(config.Gateway{}, nil, nil, testLogger(), t.Context(), JWTWiring{}, CircuitScopeWiring{})
	require.ErrorContains(t, err, "no verifier configured")
	require.Nil(t, gw)
}

func gwGapGuardRefusal(ids, mode, want string) func(*testing.T, string) {
	return func(t *testing.T, _ string) {
		t.Helper()
		signedWiringEnv(t, "testdata/guardpack", "")
		t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", ids)
		t.Setenv("YABANIN_GUARD_PACK_MODE", mode)
		var gw gateway
		err := loadGuardHooks(t.Context(), &gatewayWiring{l: testLogger()}, &gw)
		require.ErrorContains(t, err, want)
		require.Nil(t, gw.guardLifecycle)
	}
}

func gwGapBrokenVerifier(t *testing.T, _ string) {
	t.Helper()
	signedWiringEnv(t, "testdata/guardpack", filepath.Join(t.TempDir(), "missing"))
	require.ErrorContains(t, loadGuardHooks(t.Context(), &gatewayWiring{l: testLogger()}, &gateway{}), "startup refused (guard pack verifier)")
}

func gwGapGuardRoot(path, want string) func(*testing.T, string) {
	return func(t *testing.T, _ string) {
		t.Helper()
		signedWiringEnv(t, path, "")
		logs := &captureLog{}
		w := &gatewayWiring{l: slog.New(logs)}
		w.cfg.GuardMode = "unsupported"
		var gw gateway
		require.NoError(t, loadGuardHooks(t.Context(), w, &gw))
		require.Nil(t, gw.guardLifecycle)
		require.Contains(t, logs.String(), want)
	}
}

func gwGapProvenance(t *testing.T, text string) {
	t.Helper()
	logs := &captureLog{}
	l := slog.New(logs)
	require.NoError(t, embedderProvenanceGate(config.EmbedderConfig{}, l))
	cfg := config.EmbedderConfig{Enabled: true, BaseURL: "http://embed.invalid", Model: "BAAI/bge-small-en-v1.5"}
	require.NoError(t, embedderProvenanceGate(cfg, l))
	require.Empty(t, logs.String())
	cfg.Model, cfg.ModelExplicit = text, true
	require.NoError(t, embedderProvenanceGate(cfg, l))
	require.Contains(t, logs.String(), "model="+text)
}

func gwGapUnknownOrigin(t *testing.T, text string) {
	t.Helper()
	cfg := config.EmbedderConfig{Enabled: true, BaseURL: "http://embed.invalid", Model: text}
	require.ErrorContains(t, embedderProvenanceGate(cfg, testLogger()), "startup refused (R003 D4)")
}

func gwGapBrokenCachePack(t *testing.T, _ string) {
	t.Helper()
	t.Setenv("YABANIN_ML_PACK_DIR", t.TempDir())
	w, gw, _ := wireTestDeps(t, t.Context(), packCompositionConfig(true))
	w.pool.Close()
	w.l = testLogger()
	require.ErrorContains(t, buildGatewayAccounting(t.Context(), w, gw), "startup refused (R058 model pack)")
	require.Nil(t, gw.cacheSvc)
}

func gwGapClassifierPack(circuit bool) func(*testing.T, string) {
	return func(t *testing.T, _ string) {
		t.Helper()
		t.Setenv("YABANIN_ML_PACK_DIR", wirePackFixture(t, nil))
		w, gw, _ := wireTestDeps(t, t.Context(), config.Gateway{})
		logs := &captureLog{}
		w.l = slog.New(logs)
		w.cfg.ClassifierServiceURL = "http://classifier.invalid"
		w.cfg.ClassifierCircuitEnabled = circuit
		w.cfg.ClassifierCircuitTimeout = "10s"
		w.cfg.ClassifierCircuitThreshold = 3
		ml, err := wireClassifier(t.Context(), w, gw)
		require.NoError(t, err)
		require.NotNil(t, ml)
		require.NotNil(t, gw.driftDetector)
		require.Contains(t, logs.String(), "classifier head model pack attached")
	}
}

func gwGapBrokenClassifierPack(t *testing.T, _ string) {
	t.Helper()
	t.Setenv("YABANIN_ML_PACK_DIR", t.TempDir())
	w, gw, _ := wireTestDeps(t, t.Context(), config.Gateway{})
	w.cfg.ClassifierServiceURL = "http://classifier.invalid"
	ml, err := buildGatewayRouting(t.Context(), w, gw)
	require.ErrorContains(t, err, "startup refused (R058 model pack)")
	require.Nil(t, ml)
	require.Nil(t, gw.classifier)
}
