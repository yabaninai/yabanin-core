package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/labels"
	"github.com/reireirei/yabanin/pkg/lineage"
	"github.com/reireirei/yabanin/pkg/mcpagg"
	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/reireirei/yabanin/pkg/pipeline/builtins"
	"github.com/reireirei/yabanin/pkg/pipeline/llmjudge"
	"github.com/reireirei/yabanin/pkg/pipeline/streaming"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/verticals"
	halalpack "github.com/reireirei/yabanin/pkg/verticals/halal"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/gateway/internal/policydecide"
	"github.com/reireirei/yabanin/pkg/gateway/internal/routehint"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
)

// The postures below drive the exits that no request, store or upstream can
// reach on its own: each one substitutes the failing dependency at the seam
// the production code keeps for it and asserts what the gateway still
// answers. Every substitution is restored when the posture ends.

func fuzzGpGapSeamsEgress(f *fuzzSeedRegistrar) {
	f.Helper()
	gpGapDispatch(f, gpGapEgressSessionKeyUnavailable, gpGapCacheProvenanceRefused,
		gpGapCompliancePackRefused, gpGapReplicaIDWithoutHostname, gpGapAdminListenerRefused,
		gpGapMcpInvokeAgentOnly)
}

func fuzzGpGapSeamsGuard(f *fuzzSeedRegistrar) {
	f.Helper()
	gpGapDispatch(f, gpGapGuardForeignErrorBlocks, gpGapGuardForeignErrorForwarded)
}

func fuzzGpGapSeamsRandom(f *fuzzSeedRegistrar) {
	f.Helper()
	gpGapDispatch(f, gpGapJitterMidpoint, gpGapDefaultPolicyUncompilable, gpGapMintWithoutKeyMaterial,
		gpGapPKCEWithoutRandom, gpGapFlowStateWithoutRandom, gpGapBeginWithoutFlowState,
		gpGapBeginWithoutVerifier, gpGapAuditWithoutRandom, gpGapRefreshHeadersRefused)
}

func fuzzGpGapSeamsStream(f *fuzzSeedRegistrar) {
	f.Helper()
	gpGapDispatch(f, gpGapLineageSignerRefused, gpGapLineageHashRefused, gpGapLineageSignRefused,
		gpGapCountCloseFailure, gpGapStopReasonUnrewritten, gpGapCarryMapUnavailable,
		gpGapUploadSpoolUnreadable)
}

func fuzzGpGapSeamsPolicy(f *fuzzSeedRegistrar) {
	f.Helper()
	gpGapDispatch(f, gpGapEngineBuiltinCollision, gpGapEngineCalloutRefused, gpGapEngineCalloutCollision,
		gpGapEngineJudgeCollision, gpGapEngineToolPolicyCollision, gpGapEngineDecideCollision,
		gpGapEngineRouteHintCollision, gpGapPolicyEvictsToCap, gpGapAdoptRefused)
}

// gpGapEntropy names the unavailable random source of one posture.
func gpGapEntropy(text string) error { return errors.New("entropy source " + text) }

// gpGapFailRandom makes the gateway's random source fail for the rest of the test.
func gpGapFailRandom(t *testing.T, err error) {
	t.Helper()
	previous := cryptorandRead
	cryptorandRead = func([]byte) (int, error) { return 0, err }
	t.Cleanup(func() { cryptorandRead = previous })
}

func gpGapEgressSessionKeyUnavailable(t *testing.T, text string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.cfg.MCPGatewayEnabled = true
	gpGapFailRandom(t, gpGapEntropy(text))
	require.NoError(t, buildGatewayEgress(t.Context(), w, gw))
	// The proxy needs no session key; only the native endpoint does.
	require.NotNil(t, gw.mcpProxy)
	require.Nil(t, gw.mcpStreamable)
	require.Contains(t, logs.String(), "mcp gateway proxy enabled")
	require.Contains(t, logs.String(), "mcp gateway: session key generation failed — native endpoint disabled")
	require.Contains(t, logs.String(), gpGapEntropy(text).Error())
}

func gpGapCacheProvenanceRefused(t *testing.T, text string) {
	t.Helper()
	for _, name := range []string{
		"YABANIN_EMBEDDER_BASE_URL", "YABANIN_EMBEDDER_MODEL",
		"YABANIN_EMBEDDER_API_KEY", "YABANIN_EMBEDDER_QUERY_PREFIX",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("YABANIN_ML_PACK_DIR", "")
	model := "operator/" + text
	previous := cacheEmbedderConfig
	cacheEmbedderConfig = func(config.Gateway) config.EmbedderConfig {
		// A default model the operator did not name: provenance is gated.
		return config.EmbedderConfig{Enabled: true, BaseURL: "http://embed.invalid:6006", Model: model}
	}
	t.Cleanup(func() { cacheEmbedderConfig = previous })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w, gw, logs := wireTestDeps(t, ctx, config.Gateway{CacheEnabled: true})

	err := wireCacheService(ctx, w, gw)

	require.ErrorContains(t, err, "startup refused (R003 D4)")
	require.ErrorContains(t, err, "has no provenance manifest")
	require.Nil(t, gw.cacheSvc, "no cache service is wired behind a refused embedder")
	require.Contains(t, logs.String(), "embedder provenance gate refused startup")
	require.Contains(t, logs.String(), "model="+model)
	require.NotContains(t, logs.String(), "semantic cache enabled")
}

func gpGapCompliancePackRefused(t *testing.T, text string) {
	t.Helper()
	w, gw, logs := gwGapWiring(t)
	w.cfg.TaskTag = text
	previous := newVerticalRegistry
	newVerticalRegistry = func() *verticals.Registry {
		// A registry that already holds one of the built-in packs.
		registry := verticals.NewRegistry()
		require.NoError(t, registry.Register(halalpack.New()))
		return registry
	}
	t.Cleanup(func() { newVerticalRegistry = previous })

	registry, err := loadVerticalRegistry(w.cfg, true, w.l)
	require.NoError(t, err)
	w.verticalReg = registry
	buildGatewayCompliance(t.Context(), w, gw)

	require.Contains(t, logs.String(), "vertical pack registration failed")
	require.Contains(t, logs.String(), "id="+halalpack.New().ID())
	require.Contains(t, logs.String(), "already registered")
	// The refused pack stays registered from before; every other one lands.
	require.NotNil(t, gw.verticalReg)
	require.Len(t, gw.verticalReg.List(), 8)
	require.Contains(t, logs.String(), "vertical registry initialized")
	require.Equal(t, text, gw.taskTag)
}

func gpGapReplicaIDWithoutHostname(t *testing.T, text string) {
	t.Helper()
	previous := osHostname
	osHostname = func() (string, error) { return "", errors.New("hostname " + text) }
	t.Cleanup(func() { osHostname = previous })

	id := reservationReplicaID()

	require.True(t, strings.HasPrefix(id, fmt.Sprintf("gateway-%d-", os.Getpid())), id)
	require.NotEqual(t, id, reservationReplicaID(), "each boot still names a distinct replica")
	osHostname = func() (string, error) { return "", nil }
	require.True(t, strings.HasPrefix(reservationReplicaID(), "gateway-"), "a nameless host takes the fallback too")
}

func gpGapAdminListenerRefused(t *testing.T, text string) {
	t.Helper()
	refused := errors.New("admin listener " + text)
	previous := newGatewayAdminListener
	newGatewayAdminListener = func(string, http.Handler, time.Duration, time.Duration, time.Duration) (*http.Server, error) {
		return nil, refused
	}
	t.Cleanup(func() { newGatewayAdminListener = previous })
	var cfg config.Gateway
	cfg.AdminListen = "127.0.0.1:0"
	var gw gateway

	err := startGatewayServers(&gw, chi.NewRouter(), cfg, testLogger(), t.Context())

	require.ErrorIs(t, err, refused)
	require.NotNil(t, gw.drain, "readiness is armed before any listener is built")
}

// gpGapAgentOnlyProxy answers the agent-only refusal the real proxy keeps
// for an empty agent identity.
type gpGapAgentOnlyProxy struct{ message string }

func (p gpGapAgentOnlyProxy) Invoke(context.Context, string, mcpagg.Identity, mcpagg.InvokeRequest) (json.RawMessage, error) {
	return nil, &mcpagg.InvokeError{Code: mcpagg.ErrCodeAgentOnly, Message: p.message}
}

func (gpGapAgentOnlyProxy) ListServerTools(context.Context, string, mcpagg.Identity, string) ([]mcpagg.ToolDescriptor, error) {
	return nil, errors.New("fixture: catalog unused")
}

func gpGapMcpInvokeAgentOnly(t *testing.T, text string) {
	t.Helper()
	gw := &gateway{mcpProxy: gpGapAgentOnlyProxy{message: "agent-only " + text}, log: testLogger()}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/mcp/invoke",
		strings.NewReader(`{"server":"docs","tool":"search"}`))
	req.Header.Set("X-Org-Id", "org-fixture")
	req.Header.Set("X-Agent-Id", "agent-fixture")
	rec := httptest.NewRecorder()

	gw.mcpInvoke(rec, req)

	require.Equal(t, http.StatusForbidden, rec.Code)
	require.JSONEq(t, `{"error":{"type":"agent_only","message":"agent-only `+text+`"}}`, rec.Body.String())
}

func gpGapGuardForeign(t *testing.T, text string, block bool) {
	t.Helper()
	foreign := errors.New("guard evaluator " + text)
	previousApply, previousOutcome := guardApply, guardFailureOutcome
	guardApply = func(*guardhooks.Hook, string) ([]byte, []guardhooks.Hit, error) {
		return nil, nil, foreign
	}
	wantVerdict := guardhooks.VerdictDeny
	if !block {
		guardFailureOutcome = func(guardhooks.FailureMode, error) (guardhooks.Verdict, bool) {
			return guardhooks.VerdictAuditOnly, false
		}
		wantVerdict = guardhooks.VerdictAuditOnly
	}
	t.Cleanup(func() { guardApply, guardFailureOutcome = previousApply, previousOutcome })
	logs := &captureLog{}
	gpGapGuardIsolateMetrics(t)
	gw := &gateway{
		guardHooks:    guardhooks.New(guardhooks.ModeLog),
		policyRuntime: &PolicyRuntime{mode: PolicyModeEnforce},
		log:           slog.New(logs),
	}
	g := &mcpParamGuard{gw: gw}
	body := []byte(`{"q":"` + text + `"}`)

	out, err := gw.applyEgressGuards(body)
	params, deny, mode := g.Scan(t.Context(), body)

	if block {
		require.Nil(t, out)
		require.ErrorIs(t, err, foreign)
		require.Equal(t, "mcp tool params guard evaluation failed", deny)
	} else {
		require.Equal(t, body, out, "a non-blocking verdict forwards the body")
		require.NoError(t, err)
		require.Empty(t, deny, "a non-blocking verdict forwards the tool params")
	}
	require.Equal(t, body, params)
	require.Equal(t, "log", mode)
	audit := "guard evaluation failed | operation="
	require.Equal(t, 2, strings.Count(logs.String(), audit))
	require.Contains(t, logs.String(), audit+"egress | verdict="+string(wantVerdict))
	require.Contains(t, logs.String(), audit+"mcp_tool_params | verdict="+string(wantVerdict))
	require.Equal(t, 2, strings.Count(logs.String(), "failure_class=detector_error"))
	require.NotContains(t, logs.String(), text, "the audit never records the inspected content")
}

func gpGapGuardForeignErrorBlocks(t *testing.T, text string) {
	t.Helper()
	gpGapGuardForeign(t, text, true)
}

func gpGapGuardForeignErrorForwarded(t *testing.T, text string) {
	t.Helper()
	gpGapGuardForeign(t, text, false)
}

func gpGapJitterMidpoint(t *testing.T, text string) {
	t.Helper()
	gpGapFailRandom(t, gpGapEntropy(text))
	// A zero delta keeps the assertion exact: the fallback is the constant midpoint.
	require.InDelta(t, 0.5, jitterFloat64(), 0, "without a source the jitter is the un-jittered midpoint")
}

func gpGapDefaultPolicyUncompilable(t *testing.T, text string) {
	t.Helper()
	refused := errors.New("default policy " + text)
	previous := compileLabelPolicy
	compileLabelPolicy = func(labels.Policy) (*labels.Compiled, error) { return nil, refused }
	t.Cleanup(func() { compileLabelPolicy = previous })
	require.PanicsWithValue(t, refused, func() { compileDefaultPolicy() },
		"an uncompilable default policy stops the process instead of serving without one")
	require.NotNil(t, defaultLabelPolicy)
}

func gpGapMintWithoutKeyMaterial(t *testing.T, text string) {
	t.Helper()
	refused := errors.New("key material " + text)
	previous := generateSessionKey
	generateSessionKey = func() (string, error) { return "", refused }
	t.Cleanup(func() { generateSessionKey = previous })
	db := f02DB()
	gw := f02SessionGW(db, &memSessionKV{}, nil)
	rec := httptest.NewRecorder()

	gw.mintSessionKey(rec, mintReq(t, principal{APIKeyID: "parent-1", CanMintSessions: true}, `{}`))

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.JSONEq(t, `{"error":{"type":"session_mint_failed","message":"could not mint a session key"}}`, rec.Body.String())
	require.Empty(t, db.f02Find("row", "INSERT INTO session_keys"), "no session row is written without key material")
}

func gpGapPKCEWithoutRandom(t *testing.T, text string) {
	t.Helper()
	gpGapFailRandom(t, gpGapEntropy(text))
	verifier, err := newPKCEVerifier()
	require.Empty(t, verifier)
	require.ErrorContains(t, err, "generate pkce code_verifier")
}

func gpGapFlowStateWithoutRandom(t *testing.T, text string) {
	t.Helper()
	gpGapFailRandom(t, gpGapEntropy(text))
	state, err := newFlowState()
	require.Empty(t, state)
	require.ErrorContains(t, err, "generate mcp flow state")
}

func gpGapBeginWithoutFlowState(t *testing.T, text string) {
	t.Helper()
	s := seedMcpCredsNew(7)
	gpGapFailRandom(t, gpGapEntropy(text))

	url, state, err := s.BeginUserOAuth(t.Context(), "org", "docs", s.seedMcpCredsAgent, "")

	require.Empty(t, url)
	require.Empty(t, state)
	require.ErrorContains(t, err, "generate mcp flow state")
	require.Empty(t, s.pendingState, "no pending row exists without a state capability")
	require.Empty(t, s.verifierStored)
	require.Empty(t, s.auditRows)
}

func gpGapBeginWithoutVerifier(t *testing.T, text string) {
	t.Helper()
	s := seedMcpCredsNew(11)
	// The state nonce draws its bytes first; the read after it fails.
	calls := 0
	previous := cryptorandRead
	cryptorandRead = func(b []byte) (int, error) {
		calls++
		if calls > 1 {
			return 0, gpGapEntropy(text)
		}
		return previous(b)
	}
	t.Cleanup(func() { cryptorandRead = previous })

	url, state, err := s.BeginUserOAuth(t.Context(), "org", "docs", s.seedMcpCredsAgent, "")

	require.Empty(t, url)
	require.Empty(t, state)
	require.ErrorContains(t, err, "generate pkce code_verifier")
	require.Empty(t, s.pendingState, "no pending row is written for a flow without a verifier")
	require.Empty(t, s.verifierStored)
	require.Empty(t, s.auditRows)
}

func gpGapAuditWithoutRandom(t *testing.T, text string) {
	t.Helper()
	s := seedMcpCredsNew(13)
	gpGapFailRandom(t, gpGapEntropy(text))
	action := "mcp_user_credential_" + text

	s.auditReason(t.Context(), "org", "docs", s.seedMcpCredsAgent, action, "details", "reason")

	require.Empty(t, s.auditRows, "an audit row is dropped rather than inserted under a repeated id")
	require.Contains(t, s.String(), "mcp credential audit id generation failed; row dropped")
	require.Contains(t, s.String(), "action="+action)
	require.Contains(t, s.String(), gpGapEntropy(text).Error())
}

func gpGapRefreshHeadersRefused(t *testing.T, text string) {
	t.Helper()
	s := seedMcpCredsNew(17)
	refused := errors.New("auth headers " + text)
	previous := refreshedAuthHeaders
	refreshedAuthHeaders = func(string, string) (map[string][]string, error) { return nil, refused }
	t.Cleanup(func() { refreshedAuthHeaders = previous })

	headers, retry, err := s.refreshUserOAuth(t.Context(), "org", "docs", s.seedMcpCredsAgent)

	require.Nil(t, headers)
	require.False(t, retry)
	require.ErrorIs(t, err, refused)
	// The provider refresh itself ran and its rotated tokens were stored;
	// only the render of the upstream header was refused.
	require.Len(t, s.seedMcpCredsForms, 1)
	require.Contains(t, s.tokensSet, `"access_token":"new"`)
	require.NotContains(t, s.String(), "continuation")
}

// gpGapLineageGateway wires lineage over a scripted key store that answers
// one valid key, and counts the outbox inserts that reach it.
func gpGapLineageGateway(t *testing.T) (*gateway, *gatewayWiring, *captureLog, *atomic.Int32) {
	t.Helper()
	priv, pub := signingKeyFixture(t)
	inserts := &atomic.Int32{}
	pool := gwGapSQLPool(t, func(sql string) gwGapReply {
		switch {
		case strings.Contains(sql, "FROM org_lineage_keys"):
			return gwGapReply{[]uint32{25, 17, 25}, [][]string{{"key-1", `\x` + hex.EncodeToString(pub), base64.StdEncoding.EncodeToString(priv)}}, "SELECT 1"}
		case strings.HasPrefix(sql, "INSERT INTO lineage_outbox"):
			inserts.Add(1)
			return gwGapReply{tag: "INSERT 0 1"}
		default:
			return gwGapReply{}
		}
	})
	logs := &captureLog{}
	w := &gatewayWiring{pool: pool, l: slog.New(logs)}
	var gw gateway
	gw.cfg.Region = "sg"
	wireLineage(t.Context(), w, &gw)
	t.Cleanup(func() { gw.lineageAsync.Close(time.Second) })
	return &gw, w, logs, inserts
}

// gpGapLineageRefused signs one attestation with the named step failing
// and proves nothing reaches the ledger.
func gpGapLineageRefused(t *testing.T, text, step string, substitute func()) {
	t.Helper()
	gw, w, logs, inserts := gpGapLineageGateway(t)
	substitute()

	gw.attachLineage(t.Context(), "org-fixture", text, "model", resolver.ModelInfo{Provider: "operator", Region: "DE"}, nil, nil, w.l)
	gw.lineageAsync.Close(time.Second)

	require.Zero(t, inserts.Load(), "an attestation without a signature is never appended")
	require.Contains(t, logs.String(), "lineage "+step+" failed")
	require.Contains(t, logs.String(), "refusal "+text)
	require.NotContains(t, logs.String(), "lineage attestation committed")
	require.NotContains(t, logs.String(), "failed to append lineage ledger")
}

func gpGapLineageSignerRefused(t *testing.T, text string) {
	t.Helper()
	gpGapLineageRefused(t, text, "signer creation", func() {
		previous := lineageNewSigner
		lineageNewSigner = func(string, ed25519.PrivateKey) (*lineage.Signer, error) {
			return nil, errors.New("refusal " + text)
		}
		t.Cleanup(func() { lineageNewSigner = previous })
	})
}

func gpGapLineageHashRefused(t *testing.T, text string) {
	t.Helper()
	gpGapLineageRefused(t, text, "hash computation", func() {
		previous := lineageHash
		lineageHash = func(lineage.Attestation) (string, error) { return "", errors.New("refusal " + text) }
		t.Cleanup(func() { lineageHash = previous })
	})
}

func gpGapLineageSignRefused(t *testing.T, text string) {
	t.Helper()
	gpGapLineageRefused(t, text, "sign", func() {
		previous := lineageSign
		lineageSign = func(*lineage.Signer, string) (string, string, error) {
			return "", "", errors.New("refusal " + text)
		}
		t.Cleanup(func() { lineageSign = previous })
	})
}

func gpGapCountCloseFailure(t *testing.T, text string) {
	t.Helper()
	up := &ancillaryUpstream{}
	server := httptest.NewServer(up.handler())
	t.Cleanup(server.Close)
	logs := &captureLog{}
	gw := responsesTestGateway(t, server.URL)
	gw.cfg.APIKey = ancillaryGatewayKey
	gw.res = ancillaryAnthropicStub(server.URL, "")
	gw.log = slog.New(logs)
	closeErr := errors.New("close upstream body " + text)
	previous := closeUpstreamBody
	closeUpstreamBody = func(*http.Response) error { return closeErr }
	t.Cleanup(func() { closeUpstreamBody = previous })
	before := up.count()

	rec := ancillaryPost(t, gw, "/v1/messages/count_tokens", ancillaryCountBody(ancillaryQuote([]byte(text))), nil)

	require.Equal(t, http.StatusOK, rec.Code, "body %s", rec.Body.String())
	require.JSONEq(t, ancillaryCountJSON, rec.Body.String())
	relay := ancillaryRelaySince(t, up, before)
	require.Equal(t, "/v1/messages/count_tokens", relay.path)
	// Each record renders as "message | attrs | " on its own line, so the
	// failure is named once, by the one record it produced.
	closed := 0
	for line := range strings.Lines(logs.String()) {
		if strings.HasPrefix(line, "close upstream body | ") {
			closed++
		}
	}
	require.Equal(t, 1, closed, "the close failure is logged once")
	require.Contains(t, logs.String(), closeErr.Error())
}

func gpGapStopReasonUnrewritten(t *testing.T, text string) {
	t.Helper()
	frame := []byte("event: message_delta\ndata: " + text + "\n\n")
	payload := []byte(`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`)
	refused := errors.New("re-encode " + text)
	previous := nativeJSONMarshal
	nativeJSONMarshal = func(any) ([]byte, error) { return nil, refused }
	t.Cleanup(func() { nativeJSONMarshal = previous })

	out, ok := rewriteNativeStopReason(frame, payload)

	require.False(t, ok)
	require.Equal(t, frame, out, "a re-encode failure leaves the frame exactly as it arrived")
}

func gpGapCarryMapUnavailable(t *testing.T, text string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		carryErr := errors.New("carry map " + text)
		previousProcessor := newStreamChunkProcessor
		newStreamChunkProcessor = func(map[string]string) (*streaming.ChunkProcessor, error) {
			return nil, carryErr
		}
		t.Cleanup(func() { newStreamChunkProcessor = previousProcessor })
		logs := &bytes.Buffer{}
		previousLogger := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { slog.SetDefault(previousLogger) })

		prefix := strings.Replace(streamPseudonymizeYAML("SECRET"), "prefix_tokens: 1", "prefix_tokens: 1000", 1)
		gw := streamPolicyGateway(t, PolicyModeEnforce, prefix, streamDenyFinalYAML("unused"))
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		rec := httptest.NewRecorder()
		run := &streamRun{gw: gw, w: rec, l: gw.log, ctx: ctx, streamCtx: ctx, cancelStream: cancel,
			orgID: testOrg, finalInfo: seedStreamInfo(seedStreamURL, "openai")}
		pw := run.newStreamPolicyWriter()
		require.NotNil(t, pw)
		mpGapWriteWire(t, pw, seedStreamFrame(text+" SECRET ends"))
		require.Empty(t, mpGapBody(pw, rec))
		// Advance the bubble clock until the deadline timer has decided the prefix.
		body := ""
		for range 8 {
			<-time.After(time.Second)
			synctest.Wait()
			if body = mpGapBody(pw, rec); body != "" {
				break
			}
		}
		require.Contains(t, logs.String(), "stream chunk carry-map unavailable")
		require.Contains(t, logs.String(), carryErr.Error())
		// The held frames still carry the text the policy mutated, so none
		// of it reaches the client: the stream ends exactly like a prefix denial.
		require.Equal(t, string(streaming.AbortFrame("stream blocked by policy")), body)
		require.NotContains(t, body, text)
		require.NotContains(t, body, "SECRET")
		pw.mu.Lock()
		done, held, carry := pw.done, pw.held, pw.fp
		pw.mu.Unlock()
		require.True(t, done)
		require.Empty(t, held)
		require.Nil(t, carry)
		// After the abort every later frame is dropped.
		mpGapWriteWire(t, pw, seedStreamFrame(" plus SEC"))
		require.Equal(t, body, mpGapBody(pw, rec))
	})
}

func gpGapUploadSpoolUnreadable(t *testing.T, text string) {
	t.Helper()
	previous := createUploadSpool
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	// The handler's deferred discard closes its end; this one is the test's.
	t.Cleanup(func() { createUploadSpool = previous; require.NoError(t, reader.Close()) })
	createUploadSpool = func() (*os.File, error) { return writer, nil }
	gw := &gateway{batchStore: batchStoreWithClosedPool(t)}

	rec := uploadFile(t, batchTestRouter(gw), "org-fixture", "input.jsonl", "batch", []byte(text+" line"))

	// A pipe cannot rewind, so the read-back fails before any store write.
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.JSONEq(t, `{"error":{"type":"api_error","message":"upload processing failed"}}`, rec.Body.String())
}

// gpGapEngineCollision hands the engine wiring a registry that already
// holds the named step, so that registration is refused.
func gpGapEngineCollision(t *testing.T, name string, factory pipeline.StepFactory) {
	t.Helper()
	previous := newPolicyPipelineEngine
	newPolicyPipelineEngine = func() *pipeline.Engine {
		eng := pipeline.NewEngine()
		require.NoError(t, eng.Steps().Register(name, factory))
		return eng
	}
	t.Cleanup(func() { newPolicyPipelineEngine = previous })

	eng, err := newPolicyEngineWithJudgeDeps(nil, llmjudge.DefaultDeps(), testLogger())

	require.Nil(t, eng)
	require.ErrorContains(t, err, "policy engine: ")
	require.ErrorContains(t, err, fmt.Sprintf("step factory %q is already registered", name))
}

func gpGapEngineBuiltinCollision(t *testing.T, _ string) {
	t.Helper()
	gpGapEngineCollision(t, builtins.NameNationalPII, policydecide.Factory)
}

func gpGapEngineJudgeCollision(t *testing.T, _ string) {
	t.Helper()
	gpGapEngineCollision(t, llmjudge.FactoryName, policydecide.Factory)
}

func gpGapEngineToolPolicyCollision(t *testing.T, _ string) {
	t.Helper()
	gpGapEngineCollision(t, toolpolicy.StepName, llmjudge.Factory)
}

func gpGapEngineDecideCollision(t *testing.T, _ string) {
	t.Helper()
	gpGapEngineCollision(t, policydecide.FactoryName, llmjudge.Factory)
}

func gpGapEngineRouteHintCollision(t *testing.T, _ string) {
	t.Helper()
	gpGapEngineCollision(t, routehint.FactoryName, policydecide.Factory)
}

func gpGapEngineCalloutRefused(t *testing.T, text string) {
	t.Helper()
	// A wildcard outside the leading "*." position is refused by the SSRF parser.
	eng, err := newPolicyEngineWithJudgeDeps([]string{"bad*" + text}, llmjudge.DefaultDeps(), testLogger())
	require.Nil(t, eng)
	require.ErrorContains(t, err, "policy engine: callout runtime: callout: allow-list entry")
}

// gpGapEngineCalloutCollision hands the engine a registry that already holds
// the callout step, so the runtime's own registration is refused. The
// registry walk order is not fixed, but every refused name leaves through
// the same exit.
func gpGapEngineCalloutCollision(t *testing.T, _ string) {
	t.Helper()
	previous := newPolicyPipelineEngine
	newPolicyPipelineEngine = func() *pipeline.Engine {
		eng := pipeline.NewEngine()
		require.NoError(t, eng.Steps().Register("callout", policydecide.Factory))
		return eng
	}
	t.Cleanup(func() { newPolicyPipelineEngine = previous })

	eng, err := newPolicyEngineWithJudgeDeps([]string{"example.com"}, llmjudge.DefaultDeps(), testLogger())

	require.Nil(t, eng)
	require.ErrorContains(t, err, "policy engine: callout: register ")
	require.ErrorContains(t, err, "is already registered")
}

func gpGapPolicyEvictsToCap(t *testing.T, _ string) {
	t.Helper()
	rt := &PolicyRuntime{orgs: map[string]*orgPolicyEntry{}, ttl: time.Minute}
	now := time.Now()
	for i := policyMaxOrgs; i > 0; i-- {
		rt.orgs[fmt.Sprintf("org-%d", i)] = &orgPolicyEntry{loadedAt: now}
	}
	// The empty org id is a legitimate cache key and here the oldest entry.
	rt.orgs[""] = &orgPolicyEntry{loadedAt: now.Add(-time.Second)}

	rt.evictLocked(now)
	require.Len(t, rt.orgs, policyMaxOrgs, "an over-cap cache reaches the cap whatever the iteration order")

	// A cache at the cap keeps every entry.
	before := make([]string, 0, len(rt.orgs))
	for id := range rt.orgs {
		before = append(before, id)
	}
	rt.evictLocked(now)
	require.Len(t, rt.orgs, len(before))
	for _, id := range before {
		require.Contains(t, rt.orgs, id)
	}
}

func gpGapAdoptRefused(t *testing.T, text string) {
	t.Helper()
	root := gpGapDurablePack(t)
	refused := errors.New("adopt " + text)
	previous := adoptStagedWithPrior
	adoptStagedWithPrior = func(*guardhooks.PackLifecycle, *slog.Logger, guardhooks.Mode, string, policystore.GuardPackState, guardhooks.SignatureVerifier) error {
		return refused
	}
	t.Cleanup(func() { adoptStagedWithPrior = previous })
	// The durable record already names the staged version: the adopt path.
	store := gpGapDurableWinnerStore("golden@1", "core")

	life, err := reconcileGuardPackLifecycle(t.Context(), store, testLogger(), guardhooks.ModeDeny, root,
		testPackSources(t, root, "golden"), nil, config.GuardPackStartupEnv)

	require.ErrorIs(t, err, refused)
	require.Nil(t, life, "a refused adopt hands back no lifecycle")
	require.Empty(t, store.casCalls(), "the adopt path never CASes")
	require.Equal(t, "golden@1", store.state.ActiveVersion, "the durable record is left as read")
}
