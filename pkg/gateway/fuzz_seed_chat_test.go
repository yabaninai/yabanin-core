package cli

// The admission ledger distinguishes refusals before dispatch from failures after
// a provider was paid. Stream termination and buffered replies obey that same boundary.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/cache"
	"github.com/reireirei/yabanin/pkg/circuit"
	"github.com/reireirei/yabanin/pkg/classifier"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/gateway/internal/routehint"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/retry"
	"github.com/reireirei/yabanin/pkg/router"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/stretchr/testify/require"
)

const (
	seedChatPath   = "/v1/chat/completions"
	seedChatLegacy = "/v1/completions"
	seedChatImage  = "/v1/images/generations"
	seedChatMod    = "/v1/moderations"
	seedChatBody   = `{"model":"m","messages":[{"role":"user","content":"hello"}]}`
	seedChatUnary  = `{"model":"m","input":"sample","prompt":"sample"}`
	seedChatStream = `{"model":"m","prompt":"sample","stream":true}`
	seedChatFrames = "data: {\"choices\":[{\"text\":\"fragment\"}]}\n\ndata: [DONE]\n\n"
)

type seedChatPosture func(*testing.T, string)

func seedChatReplay(f *fuzzSeedRegistrar, seedChatCases []seedChatPosture) {
	f.Helper()
	for seedChatI := range seedChatCases {
		f.Add(byte(seedChatI), []byte("message"))
	}
	f.Fuzz(func(t *testing.T, seedChatSel byte, seedChatData []byte) {
		t.Helper()
		seedChatCases[int(seedChatSel)%len(seedChatCases)](t, "sample-"+hex.EncodeToString(seedChatData[:min(48, len(seedChatData))]))
	})
}

func seedChatModel(seedChatURL, seedChatProvider string) resolver.ModelInfo {
	return resolver.ModelInfo{ModelName: "gpt-4o-mini", Provider: seedChatProvider, UpstreamURL: seedChatURL, Enabled: true}
}

// The error body is asserted along with the absent start: two consecutive
// admission stages can reject with the same HTTP status.
func seedChatBadInput(seedChatPathName, seedChatBodyText string, seedChatStatus int, seedChatReason string) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatGW, seedChatStore := g4Gateway(t, seedChatModel(g4BadURL, "openai"))
		var seedChatReader io.Reader = strings.NewReader(strings.ReplaceAll(seedChatBodyText, "sample", seedChatText))
		switch seedChatBodyText {
		case "read":
			seedChatReader = g4ErrReader{}
		case "cap":
			seedChatReader = iotest.ErrReader(&http.MaxBytesError{Limit: 5})
		}
		seedChatRec := g4ServeCtx(t, seedChatGW, t.Context(), seedChatPathName, seedChatReader)
		require.Equal(t, seedChatStatus, seedChatRec.Code, seedChatRec.Body.String())
		require.Contains(t, seedChatRec.Body.String(), seedChatReason)
		require.Empty(t, seedChatStore.admitted)
	}
}

func seedChatPolicy(t *testing.T, seedChatGW *gateway, seedChatEndpoint, seedChatHook string) {
	t.Helper()
	seedChatPolicies := newFakePolicyStore()
	seedChatAttachment := chatAttachment(1)
	seedChatAttachment.Endpoint = seedChatEndpoint
	seedChatPolicies.add("org-test", adminstore.PolicyPipeline{ID: "filter", OrgID: "org-test", Name: "filter", Enabled: true, CurrentVersion: 1}, map[int]string{1: strings.Replace(g4PostDenyYAML("filter", "forbidden-token"), "post_upstream", seedChatHook, 1)}, []adminstore.PolicyAttachment{seedChatAttachment})
	seedChatGW.policyRuntime = newTestRuntime(t, seedChatPolicies, &fakePolicyVersions{}, PolicyModeEnforce)
}

func seedChatSetup(seedChatGW *gateway, seedChatStore *fakeInvocationStore, seedChatMode string) {
	switch seedChatMode {
	case "residency":
		seedChatGW.residencyEnforcer = fakeResidency{dec: policy.Decision{Allowed: false, Reason: "outside region"}}
	case "price":
		seedChatGW.admission = g4DenyAdmission()
	case "start":
		seedChatStore.admitErr = errors.New("missing ledger")
	case "facts", "deny-facts":
		seedChatStore.factsErr = errors.New("missing facts")
	}
}

type seedChatWire struct {
	seedChatPathName, seedChatRequest, seedChatMode string
	seedChatStatus                                  int
	seedChatReason                                  string
	seedChatCalls, seedChatStarts, seedChatFacts    int
}

func (seedChatCase seedChatWire) seedChatRun(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatPayload := n03p02StreamDoc
	if seedChatCase.seedChatRequest == seedChatStream {
		seedChatPayload = seedChatFrames
	}
	seedChatCode := 200
	if seedChatCase.seedChatMode == "up-error" {
		seedChatCode = 429
	}
	seedChatUp, seedChatHits := g4JSONUpstream(t, seedChatCode, seedChatPayload)
	seedChatURL, seedChatProv := seedChatUp.URL, "openai"
	switch seedChatCase.seedChatMode {
	case "unsupported":
		seedChatProv = "anthropic"
	case "bad-url":
		seedChatURL = g4BadURL
	case "dial":
		seedChatURL = paidUnaryDeadUpstream(t)
	case "default":
		seedChatProv = ""
	}
	seedChatGW, seedChatStore := g4Gateway(t, seedChatModel(seedChatURL, seedChatProv))
	seedChatSetup(seedChatGW, seedChatStore, seedChatCase.seedChatMode)
	seedChatCase.seedChatGuards(t, seedChatGW)
	seedChatRec := seedChatCase.seedChatServe(t, seedChatGW, strings.ReplaceAll(seedChatCase.seedChatRequest, "sample", seedChatText))
	require.Equal(t, seedChatCase.seedChatStatus, seedChatRec.Code, seedChatRec.Body.String())
	require.Contains(t, seedChatRec.Body.String(), seedChatCase.seedChatReason)
	require.EqualValues(t, seedChatCase.seedChatCalls, seedChatHits.Load())
	require.Len(t, seedChatStore.admitted, seedChatCase.seedChatStarts)
	require.Len(t, seedChatStore.facts, seedChatCase.seedChatFacts)
}

func (seedChatCase seedChatWire) seedChatGuards(t *testing.T, seedChatGW *gateway) {
	t.Helper()
	seedChatGW.streamIdleTimeout = time.Second
	seedChatGW.fallback = router.NewFallbackExecutor(seedChatGW.res, 1, nil)
	seedChatGW.retryPolicy = retry.Policy{MaxAttempts: 1}
	seedChatEndpoint := "completions"
	if seedChatCase.seedChatPathName == seedChatPath {
		seedChatEndpoint = "chat"
	}
	switch seedChatCase.seedChatMode {
	case "deny", "deny-facts":
		seedChatPolicy(t, seedChatGW, seedChatEndpoint, "post_upstream")
	case "stream_prefix", "stream_final":
		seedChatPolicy(t, seedChatGW, seedChatEndpoint, seedChatCase.seedChatMode)
	}
}

func (seedChatCase seedChatWire) seedChatServe(t *testing.T, seedChatGW *gateway, seedChatRequest string) *httptest.ResponseRecorder {
	t.Helper()
	seedChatCtx := t.Context()
	if seedChatCase.seedChatMode == "hint" {
		seedChatCtx = routehint.WithHint(seedChatCtx, "vertex")
	}
	if seedChatCase.seedChatMode == "nonflush" {
		seedChatRec := httptest.NewRecorder()
		g4ServeW(t, seedChatGW, &g4NoFlush{rec: seedChatRec}, seedChatCase.seedChatPathName, seedChatRequest)
		return seedChatRec
	}
	return g4ServeCtx(t, seedChatGW, seedChatCtx, seedChatCase.seedChatPathName, strings.NewReader(seedChatRequest))
}

func fuzzSeedChatPaidRoutes(f *fuzzSeedRegistrar) {
	seedChatCases := []seedChatPosture{
		seedChatLargeReply(seedChatLegacy, embeddingsResponseLimit), seedChatLargeReply(seedChatMod, moderationsResponseLimit), seedChatClose, seedChatImageDisconnect, seedChatGrantOutage(false),
		seedChatBadInput(seedChatLegacy, "read", 400, "malformed"), seedChatBadInput(seedChatLegacy, "[", 400, "malformed JSON"), seedChatBadInput(seedChatLegacy, `{"prompt":"sample"}`, 400, "model is required"),
		seedChatBadInput(seedChatImage, "read", 400, "malformed"), seedChatBadInput(seedChatImage, "cap", 413, "too large"), seedChatBadInput(seedChatImage, "[", 400, "malformed JSON"), seedChatBadInput(seedChatImage, `{"prompt":"sample"}`, 400, "model is required"), seedChatBadInput(seedChatImage, `{"model":"m"}`, 400, "prompt is required"),
		seedChatBadInput(seedChatMod, "cap", 413, "too large"), seedChatBadInput(seedChatMod, `{"model":"m"}`, 400, "input is required"), seedChatBadInput(seedChatMod, `{"model":"m","input":[]}`, 400, "must not be empty"), seedChatNativeOversize, seedChatNativeUnknown, seedChatImageCost, seedChatDrainCancel,
	}
	for _, seedChatP := range []string{seedChatLegacy, seedChatMod, seedChatImage} {
		for _, seedChatRow := range []seedChatWire{{seedChatP, seedChatUnary, "residency", 403, "residency", 0, 0, 0}, {seedChatP, seedChatUnary, "price", 403, "model_unpriced", 0, 0, 0}, {seedChatP, seedChatUnary, "bad-url", 502, "initialise", 0, 0, 0}, {seedChatP, seedChatUnary, "unsupported", 400, "not_supported", 0, 0, 0}} {
			seedChatCases = append(seedChatCases, seedChatRow.seedChatRun)
		}
	}
	for _, seedChatRow := range []seedChatWire{
		{seedChatMod, seedChatUnary, "default", 200, "forbidden-token", 1, 1, 1},
		{seedChatLegacy, seedChatStream, "nonflush", 501, "streaming not supported", 0, 0, 0}, {seedChatLegacy, seedChatUnary, "hint", 400, "vertex", 0, 0, 0},
		{seedChatLegacy, seedChatStream, "stream_prefix", 400, "stream_policy_unsupported_surface", 0, 0, 0}, {seedChatLegacy, seedChatStream, "stream_final", 400, "stream_policy_unsupported_surface", 0, 0, 0},
		{seedChatLegacy, seedChatStream, "default", 200, "[DONE]", 1, 1, 1}, {seedChatLegacy, seedChatStream, "facts", 200, accountingCommitFailedCode, 1, 1, 0},
		{seedChatLegacy, seedChatStream, "up-error", 200, "upstream request failed", 1, 1, 0}, {seedChatLegacy, seedChatUnary, "up-error", 429, "upstream request failed", 1, 1, 0},
		{seedChatLegacy, seedChatStream, "dial", 200, "upstream request failed", 0, 1, 0}, {seedChatLegacy, seedChatUnary, "dial", 502, "upstream request failed", 0, 1, 0},
		{seedChatLegacy, seedChatUnary, "start", 503, "history_unavailable", 0, 0, 0}, {seedChatLegacy, seedChatUnary, "facts", 500, accountingCommitFailedCode, 1, 1, 0},
		{seedChatLegacy, seedChatUnary, "deny-facts", 400, policyDenyErrorCode, 1, 1, 0}, {seedChatLegacy, seedChatUnary, "deny", 400, policyDenyErrorCode, 1, 1, 1},
		{seedChatImage, seedChatUnary, "start", 503, "history_unavailable", 0, 0, 0}, {seedChatImage, seedChatUnary, "facts", 500, accountingCommitFailedCode, 1, 1, 0}, {seedChatImage, seedChatUnary, "dial", 502, "upstream request failed", 0, 1, 0}, {seedChatImage, seedChatUnary, "up-error", 429, "upstream", 1, 1, 0},
	} {
		seedChatCases = append(seedChatCases, seedChatRow.seedChatRun)
	}
	seedChatReplay(f, seedChatCases)
}

func seedChatNativeOversize(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatRec := httptest.NewRecorder()
	seedChatBody, seedChatOK := readNativeBufferedBody(seedChatRec, nil, &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(seedChatText))}, int64(len(seedChatText)-1))
	require.False(t, seedChatOK)
	require.Empty(t, seedChatBody)
	require.Equal(t, 502, seedChatRec.Code)
	require.Equal(t, "false", seedChatRec.Header().Get("X-Should-Retry"))
}
func seedChatNativeUnknown(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatRec := httptest.NewRecorder()
	writeNativeDispatchError(seedChatRec, errors.New(seedChatText))
	require.Equal(t, 502, seedChatRec.Code)
	require.Equal(t, "false", seedChatRec.Header().Get("X-Should-Retry"))
	require.NotContains(t, seedChatRec.Body.String(), seedChatText)
}
func seedChatImageCost(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatGW, seedChatRead := newUnitImagesGateway(t, `{"data":[]}`)
	seedChatN := len(seedChatText)%4 + 1
	seedChatRec := postImages(t, seedChatGW, fmt.Sprintf(`{"model":"m","prompt":"%s","n":%d}`, seedChatText, seedChatN))
	require.Equal(t, 200, seedChatRec.Code)
	seedChatEvent := seedChatRead()
	require.NotNil(t, seedChatEvent)
	require.InDelta(t, float64(seedChatN)*fixtureImageRate, seedChatEvent.EstimatedCostUSD, 1e-9)
	require.Equal(t, "priced", seedChatEvent.CostStatus)
}
func seedChatDrainCancel(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatCtx, seedChatCancel := context.WithCancel(t.Context())
	seedChatCancel()
	seedChatRec := httptest.NewRecorder()
	seedChatTail := &ssePassthroughTail{w: seedChatRec}
	seedChatWatch := newSSETerminalWatch(seedChatTail)
	(&gateway{}).settleCompletionsStream(seedChatCtx, seedChatRec, g2DiscardLogger(), nil, admitted{}, "openai", "", time.Now(), nil, seedChatWatch, seedChatTail, provider.Usage{}, errors.New(seedChatText))
	require.Contains(t, seedChatRec.Body.String(), "stream drain failed")
	require.Equal(t, 1, strings.Count(seedChatRec.Body.String(), "[DONE]"))
}

func fuzzSeedChatAdmission(f *fuzzSeedRegistrar) {
	seedChatCases := []seedChatPosture{seedChatBadInput(seedChatPath, "read", 400, "malformed"), seedChatBadInput(seedChatPath, "[", 400, "malformed JSON"), seedChatBadInput(seedChatPath, `{"model":"m"}`, 400, "messages"), seedChatVertical(g2ValidRequestBody, ""), seedChatVertical(`{}`, "failed to apply"), seedChatVertical(`{"messages":[{}],"max_tokens":"bad"}`, "malformed JSON"), seedChatResidency}
	for _, seedChatRow := range []seedChatWire{{seedChatPath, seedChatBody, "price", 403, "model_unpriced", 0, 0, 0}, {seedChatPath, seedChatBody, "start", 503, "history_unavailable", 0, 0, 0}, {seedChatPath, seedChatBody, "residency", 403, "residency", 0, 0, 0}, {seedChatPath, seedChatBody, "facts", 500, accountingCommitFailedCode, 1, 1, 0}, {seedChatPath, seedChatBody, "deny-facts", 500, accountingCommitFailedCode, 1, 1, 0}, {seedChatPath, seedChatBody, "deny", 400, policyDenyErrorCode, 1, 1, 1}, {seedChatPath, seedChatBody, "up-error", 429, "error", 1, 1, 1}} {
		seedChatCases = append(seedChatCases, seedChatRow.seedChatRun)
	}
	seedChatCases = append(seedChatCases, seedChatTierCases()...)
	seedChatReplay(f, append(seedChatCases, seedChatRule(false), seedChatRule(true), seedChatRuleOutage, seedChatOrgModel(false), seedChatOrgModel(true), seedChatVerticalDenied, seedChatRemapDenied(false), seedChatRemapDenied(true), seedChatGrantOutage(true), seedChatJudgeVersion, seedChatVerticalAnnotated))
}

func seedChatContext(t *testing.T, seedChatWriter http.ResponseWriter) *chatContext {
	t.Helper()
	seedChatCC := g2ChatContext(seedChatWriter, httptest.NewRequestWithContext(t.Context(), http.MethodPost, seedChatPath, nil))
	seedChatCC.body = []byte(g2ValidRequestBody)
	seedChatCC.info = seedChatModel(g4BadURL, "openai")
	return seedChatCC
}
func seedChatVertical(seedChatRaw, seedChatReason string) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatRec := httptest.NewRecorder()
		seedChatCC := seedChatContext(t, seedChatRec)
		seedChatCC.body = []byte(seedChatRaw)
		seedChatOK := applyChatVerticalResult(seedChatRec, seedChatCC, verticals.Request{Prompt: seedChatText, Metadata: map[string]string{"Language": "en"}})
		require.Equal(t, seedChatReason == "", seedChatOK)
		if seedChatReason != "" {
			require.Equal(t, 400, seedChatRec.Code)
			require.Contains(t, seedChatRec.Body.String(), seedChatReason)
			return
		}
		require.Equal(t, seedChatText, seedChatCC.req.Messages[0].Content)
		require.Equal(t, "en", seedChatCC.r.Header.Get("X-Vertical-Language"))
	}
}
func seedChatResidency(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatRec := httptest.NewRecorder()
	seedChatCC := seedChatContext(t, seedChatRec)
	seedChatGW := &gateway{residencyEnforcer: fakeResidency{dec: policy.Decision{Allowed: true, Region: "SG", PackID: seedChatText, RemappedModel: "regional"}}, res: stubModelResolver{"regional": {ModelName: "regional", Enabled: true}}}
	seedChatGW.cfg.DecisionHeaderEnabled = true
	seedChatCC.unknownFallback = true
	require.True(t, seedChatGW.enforceChatPolicy(t.Context(), seedChatCC))
	require.Equal(t, "regional", seedChatCC.model)
	require.Equal(t, seedChatText, seedChatRec.Header().Get("X-Residency-Pack"))
	require.Contains(t, seedChatRec.Header().Get(decisionHeaderKey), "unknown_model_fallback")
}

func fuzzSeedChatReply(f *fuzzSeedRegistrar) {
	seedChatReplay(f, []seedChatPosture{
		seedChatSample("none", "gpt-4o"), seedChatSample("empty", "gpt-4o"), seedChatSample("hard", "premium"),
		seedChatNoJudge(0), seedChatNoJudge(0.5), seedChatNoJudge(1),
		seedChatJudge("verdict", 1, 1), seedChatJudge("judge-error", 1, 1),
		seedChatJudge("premium-error", 1, 0), seedChatJudge("tool-only", 1, 0), seedChatJudge("denied", 0, 0),
		seedChatToolDeny, seedChatBreaker(circuit.ScopeGlobal), seedChatBreaker(circuit.ScopePerEndpoint), seedChatFallbackDenied,
		seedChatBedrock(n07p6t04ToolsBody, "capability_not_supported"),
		seedChatBedrock(`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,eA=="}}]}]}`, "unsupported_feature"),
		seedChatTranslation, seedChatHopFailures, seedChatQuota, seedChatRetry, seedChatCredOutage,
		seedChatCached(false, "", g2ValidCompletion, 200, "g2 cached answer", 0),
		seedChatCached(true, "", rt02CachedDoc, 200, "[DONE]", 0),
		seedChatCached(false, "post_upstream", n03p02StreamDoc, 400, policyDenyErrorCode, 0),
		seedChatCached(true, "stream_final", n03p02StreamDoc, 400, policyDenyErrorCode, 0),
		seedChatCached(false, "", "{", 200, "g2 cached answer", 1),
		seedChatCached(false, "", `{"choices":[]}`, 200, "g2 cached answer", 1),
		seedChatCached(false, "", `{"choices":[{}]}`, 200, "g2 cached answer", 1),
		seedChatCached(true, "", `{"choices":[{"finish_reason":"stop","message":{"tool_calls":[1]}}]}`, 200, "[DONE]", 1),
		seedChatCacheWrite, seedChatCacheWriteInvalid, seedChatWriterFailures, seedChatUnknown, seedChatRetryHint, seedChatUsage, seedChatCounterfactual,
		seedChatUpstreamMetrics,
	})
}
func seedChatCached(seedChatSSE bool, seedChatHook, seedChatDoc string, seedChatStatus int, seedChatReply string, seedChatCalls int32) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatPayload := g2ValidCompletion
		if seedChatSSE {
			seedChatPayload = seedChatFrames
		}
		seedChatUp, seedChatHits := g4JSONUpstream(t, 200, seedChatPayload)
		seedChatGW, seedChatStore := g4Gateway(t, seedChatModel(seedChatUp.URL, "openai"))
		seedChatGW.cfg.CacheStreamEnabled = true
		seedChatGW.cache = &rt02Cache{hit: &cache.CacheHit{Data: []byte(seedChatDoc), SourceType: "semantic", Similarity: 0.875}}
		if seedChatHook != "" {
			seedChatPolicy(t, seedChatGW, "chat", seedChatHook)
		}
		seedChatRec := g4Serve(t, seedChatGW, seedChatPath, fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"%s"}],"stream":%t}`, seedChatText, seedChatSSE))
		require.Equal(t, seedChatStatus, seedChatRec.Code, seedChatRec.Body.String())
		require.Contains(t, seedChatRec.Body.String(), seedChatReply)
		require.Equal(t, seedChatCalls, seedChatHits.Load())
		require.Len(t, seedChatStore.admitted, int(seedChatCalls))
		if seedChatStatus == 400 {
			require.NotContains(t, seedChatRec.Body.String(), "forbidden-token")
		}
	}
}
func seedChatCacheWrite(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatLog := &g2LogHandler{}
	seedChatCache := &g2RecordingCache{err: errors.New("write unavailable")}
	seedChatCC := seedChatContext(t, httptest.NewRecorder())
	seedChatCC.l = slog.New(seedChatLog)
	(&gateway{cache: seedChatCache}).writeChatCacheAsync(t.Context(), seedChatCC, seedChatCC.info, seedChatText, []byte(g2ValidCompletion), provider.Usage{PromptTokens: 13})
	require.Equal(t, 1, seedChatCache.writeCount())
	require.Equal(t, seedChatText, seedChatCache.lastWrite().ri.Model)
	require.True(t, seedChatLog.find(slog.LevelDebug, "chat cache write failed"))
}
func seedChatCacheWriteInvalid(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatCache := &g2RecordingCache{}
	seedChatCC := seedChatContext(t, httptest.NewRecorder())
	(&gateway{cache: seedChatCache}).writeChatCacheAsync(t.Context(), seedChatCC, seedChatCC.info, seedChatText, []byte(g2ValidCompletion), provider.Usage{CompletionTokens: -1})
	require.Zero(t, seedChatCache.writeCount())
}
func seedChatWriterFailures(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatWriter := newG2FailWriter()
	seedChatCC := seedChatContext(t, seedChatWriter)
	seedChatGW := &gateway{log: g2DiscardLogger(), effortModels: []string{"gpt-4o"}}
	seedChatGW.cfg.EffortRoutingEnabled = true
	seedChatCC.classifierClass = "easy"
	seedChatLog := &g2LogHandler{}
	seedChatCC.l = slog.New(seedChatLog)
	seedChatGW.finishChatCacheHit(t.Context(), seedChatCC, &cache.CacheHit{Data: []byte(g2ValidCompletion), SourceType: "exact"}, nil)
	require.Equal(t, "low", seedChatCC.dec.Effort)
	require.True(t, seedChatLog.find(slog.LevelError, "cache hit write failed"))
	writeChatJSONClient(seedChatWriter, seedChatCC.l, provider.Usage{}, []byte(seedChatText), seedChatCC.model)
	require.True(t, seedChatLog.find(slog.LevelError, "write response failed"))
}
func seedChatUnknown(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatRes := chatRetryError(errors.New(seedChatText))
	require.ErrorContains(t, seedChatRes.Err, seedChatText)
	var seedChatPolicyErr *router.PolicyError
	require.ErrorAs(t, seedChatRes.Err, &seedChatPolicyErr)
	require.False(t, chatRetryPolicy(retry.Policy{}).RetryOn(502, seedChatRes.Err))
	seedChatRec := httptest.NewRecorder()
	require.True(t, (&gateway{}).rejectChatAttempt(t.Context(), seedChatContext(t, seedChatRec), seedChatRes.Err, 0, 1, 0))
	require.Equal(t, 502, seedChatRec.Code)
	require.Contains(t, seedChatRec.Body.String(), "not retried")
}
func seedChatRetryHint(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatErr := upstream429(http.Header{"Retry-After": {seedChatText}})
	require.Zero(t, clientRetryAfterSeconds(429, seedChatErr))
	seedChatErr.Header.Set("Retry-After", "600")
	require.Equal(t, 60, clientRetryAfterSeconds(429, seedChatErr))
	require.Zero(t, extractUpstreamStatus(nil))
	require.Nil(t, upstreamFailureHeaders(nil))
}
func seedChatUsage(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatAdapter := chatUsageAdapter(resolver.ModelInfo{Provider: seedChatText}, g2DiscardLogger())
	seedChatU := completionsUsage([]byte(`{"usage":{"prompt_tokens":3,"completion_tokens":4}}`), nil, seedChatAdapter)
	require.EqualValues(t, 7, seedChatU.TotalTokens)
	seedChatU = completionsUsage(nil, []byte("abcdefghijk"), seedChatAdapter)
	require.EqualValues(t, 3, seedChatU.TotalTokens)
	require.Equal(t, provider.UsageSourceEstimated, seedChatU.Source)
	require.Equal(t, seedChatText+"\n…[truncated in flight]", boundedSample([]byte(seedChatText+"!"), len(seedChatText)))
}
func seedChatCounterfactual(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatGW := &gateway{res: &g2RecordingResolver{err: errors.New("catalog unavailable")}, log: g2DiscardLogger()}
	for _, seedChatName := range []string{"", seedChatText} {
		require.InDelta(t, 1.25, seedChatGW.effectiveCounterfactual(t.Context(), seedChatName, "cheap", "medium", provider.Usage{}, 1.25), 1e-9)
	}
	seedChatGW.res = stubModelResolver{"premium": {ModelName: "gpt-4o", Provider: "openai"}}
	require.Positive(t, seedChatGW.effectiveCounterfactual(t.Context(), "premium", "cheap", "medium", provider.Usage{PromptTokens: 100}, 0))
	require.Zero(t, cachedUsageCounterfactual([]byte(seedChatText), "openai", "gpt-4o"))
	require.Zero(t, cachedUsageCounterfactual([]byte(`{"choices":[{"finish_reason":"stop"}]}`), "openai", "gpt-4o"))
	// A stored usage object the two-counter struct cannot decode (a
	// malformed non-numeric member beside a numeric one) is an unknown
	// counterfactual: it must read 0, not price the decodable member.
	require.Zero(t, cachedUsageCounterfactual(
		[]byte(`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":true}}`), "openai", "gpt-4o"))
	// A decodable usage whose counters are both zero measured nothing: 0.
	require.Zero(t, cachedUsageCounterfactual(
		[]byte(`{"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0}}`), "openai", "gpt-4o"))
}

// seedChatUpstreamMetrics replays the unmeasured-usage split of the
// upstream attempt metrics: an explicit none source counts once, as
// "invalid" for a provider metering defect and "absent" for a capability
// fact, while measured shapes (an estimated fallback, a zero Usage from a
// failed attempt that never saw a body) must not move the counter.
func seedChatUpstreamMetrics(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatGW := &gateway{}
	seedChatInvalid := metrics.UpstreamUsageUnmeasuredTotal.WithLabelValues("openai", "split-invalid", "invalid")
	seedChatBefore := testutil.ToFloat64(seedChatInvalid)
	seedChatGW.emitUpstreamMetrics("openai", "split-invalid", 200, time.Second,
		provider.Usage{Source: provider.UsageSourceNone, MeteringInvalid: true}, 0)
	require.InDelta(t, seedChatBefore+1, testutil.ToFloat64(seedChatInvalid), 0)
	seedChatAbsent := metrics.UpstreamUsageUnmeasuredTotal.WithLabelValues("openai", "split-absent", "absent")
	seedChatBefore = testutil.ToFloat64(seedChatAbsent)
	seedChatGW.emitUpstreamMetrics("openai", "split-absent", 200, time.Second,
		provider.Usage{Source: provider.UsageSourceNone, MeteringInvalid: false}, 0)
	require.InDelta(t, seedChatBefore+1, testutil.ToFloat64(seedChatAbsent), 0)
	// An estimated fallback is measured even when it carries an invalid
	// marker, and a zero Usage from a failed attempt is no metering
	// observation: neither the invalid nor the absent child may move.
	seedChatEstimated := metrics.UpstreamUsageUnmeasuredTotal.WithLabelValues("anthropic", "split-estimated", "invalid")
	seedChatEstimatedAbsent := metrics.UpstreamUsageUnmeasuredTotal.WithLabelValues("anthropic", "split-estimated", "absent")
	seedChatBefore = testutil.ToFloat64(seedChatEstimated)
	seedChatBeforeAbsent := testutil.ToFloat64(seedChatEstimatedAbsent)
	seedChatGW.emitUpstreamMetrics("anthropic", "split-estimated", 200, time.Second,
		provider.Usage{PromptTokens: 100, Source: provider.UsageSourceEstimated, MeteringInvalid: true}, 0)
	seedChatGW.emitUpstreamMetrics("anthropic", "split-estimated", 0, time.Second, provider.Usage{}, 0)
	require.InDelta(t, seedChatBefore, testutil.ToFloat64(seedChatEstimated), 0)
	require.InDelta(t, seedChatBeforeAbsent, testutil.ToFloat64(seedChatEstimatedAbsent), 0)
}

type seedChatCloseFault struct{ io.Reader }

func (seedChatCloseFault) Close() error { return errors.New("response close failed") }
func seedChatClose(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatLog := &g2LogHandler{}
	closeUpstream(slog.New(seedChatLog), &http.Response{Body: seedChatCloseFault{strings.NewReader(seedChatText)}})
	require.True(t, seedChatLog.find(slog.LevelDebug, "close upstream body"))
}

func seedChatLargeReply(seedChatEndpoint string, seedChatLimit int) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatChunk := strings.Repeat(" ", 64<<10)
		seedChatUp := httptest.NewServer(http.HandlerFunc(func(seedChatW http.ResponseWriter, _ *http.Request) {
			for seedChatLeft := seedChatLimit + 1; seedChatLeft > 0; seedChatLeft -= len(seedChatChunk) {
				if _, seedChatErr := io.WriteString(seedChatW, seedChatChunk[:min(seedChatLeft, len(seedChatChunk))]); seedChatErr != nil {
					return
				}
			}
		}))
		t.Cleanup(seedChatUp.Close)
		seedChatGW, seedChatStore := g4Gateway(t, seedChatModel(seedChatUp.URL, "openai"))
		seedChatRec := g4Serve(t, seedChatGW, seedChatEndpoint, strings.ReplaceAll(seedChatUnary, "sample", seedChatText))
		require.Equal(t, 502, seedChatRec.Code)
		require.Contains(t, seedChatRec.Body.String(), "upstream response too large")
		require.Equal(t, "false", seedChatRec.Header().Get("X-Should-Retry"))
		require.Empty(t, seedChatStore.facts)
	}
}

func seedChatImageDisconnect(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatGW := &gateway{log: g2DiscardLogger()}
	seedChatRead := unitEventCapture(seedChatGW)
	seedChatCtx, seedChatCancel := context.WithCancel(t.Context())
	seedChatCancel()
	seedChatRec := httptest.NewRecorder()
	seedChatGW.finishImagesGeneration(seedChatCtx, seedChatRec, seedChatGW.log, admitted{OrgID: seedChatText, Info: seedChatModel(g4BadURL, "openai")}, "openai", "", &http.Response{}, time.Now(), imagesRequest{}, []byte(`{"usage":{"input_tokens":8,"output_tokens":3}}`))
	seedChatEv := seedChatRead()
	require.NotNil(t, seedChatEv)
	require.EqualValues(t, 8, seedChatEv.TokensIn)
	require.EqualValues(t, 3, seedChatEv.TokensOut)
	require.Empty(t, seedChatRec.Body.String())
}

// Probe failure is advisory. The unsatisfied grant must fail closed at Begin,
// without any connection to a database or dependence on a refused port.
type seedChatOffline struct{ seedChatBegins int }

func (seedChatDB *seedChatOffline) Begin(context.Context) (pgx.Tx, error) {
	seedChatDB.seedChatBegins++
	return nil, io.ErrClosedPipe
}
func (*seedChatOffline) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, io.ErrClosedPipe
}
func (*seedChatOffline) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, io.ErrClosedPipe
}
func (seedChatDB *seedChatOffline) QueryRow(context.Context, string, ...any) pgx.Row {
	return seedChatDB
}
func (*seedChatOffline) Scan(...any) error { return io.ErrClosedPipe }
func seedChatGrantOutage(seedChatIsChat bool) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatDB := &seedChatOffline{}
		seedChatStore := budget.NewReservationStoreWithConfig(seedChatDB, nil, budget.DefaultReservationConfig())
		seedChatRates := budget.ScopedRateSource{Base: budget.BaseRateSource{Units: g5UnitPricer{"openai\x00m": {Provider: "openai", Model: "m", Unit: pricing.UnitPerImage, Rate: 0.02}}}}
		seedChatGW := &gateway{admission: budget.NewAdmission(seedChatStore, seedChatRates, nil, "test", budget.ModeEnforce, g2EnforceLoader, budget.AdmissionConfig{}), log: g2DiscardLogger()}
		seedChatRec := httptest.NewRecorder()
		seedChatCC := seedChatContext(t, seedChatRec)
		seedChatQty := 1.0
		seedChatReq := budget.Request{OrgID: seedChatText, Chain: []budget.ChainHop{{Provider: "openai", Model: "m"}}, UnitKind: pricing.UnitPerImage, UnitQty: &seedChatQty}
		if seedChatIsChat {
			seedChatGate, seedChatOK := seedChatGW.reservationPlan(seedChatRec, seedChatCC.r, "chat.completions", seedChatReq)
			require.True(t, seedChatOK)
			require.False(t, seedChatGW.confirmChatDispatch(t.Context(), seedChatCC, seedChatGate))
		} else {
			_, _, seedChatOK := seedChatGW.reservePlannedRequest(t.Context(), seedChatRec, seedChatCC.r, "images.generation", seedChatReq)
			require.False(t, seedChatOK)
		}
		require.Equal(t, 503, seedChatRec.Code, seedChatRec.Body.String())
		require.Contains(t, seedChatRec.Body.String(), "reservation admission temporarily unavailable")
		require.Positive(t, seedChatDB.seedChatBegins)
	}
}

func seedChatTiers() *router.TierRouter {
	return router.NewTierRouter(rt02TierLoader{{Name: "premium", Tier: "hard", TierPool: []string{"hard"}, Weight: 1, Enabled: true}, {Name: "economy", Tier: "easy", TierPool: []string{"easy"}, Weight: 1, Enabled: true}, {Name: "balanced", Tier: "medium", TierPool: []string{"medium"}, Weight: 1, Enabled: true}}, nil)
}
func seedChatTierCases() []seedChatPosture {
	return []seedChatPosture{seedChatTier("always_premium", "premium", false), seedChatTier("always_premium", "premium", true), seedChatTier("always_cheap", "economy", false), seedChatTier("always_cheap", "economy", true), seedChatTier("auto", "balanced", false), seedChatTier("auto", "balanced", true), seedChatTier("disabled", "", false), seedChatTier("control", "", false), seedChatTier("threshold", "", false), seedChatTier("batch", "economy", false), seedChatTier("batch", "economy", true)}
}
func seedChatConfigureTier(seedChatGW *gateway, seedChatCC *chatContext, seedChatMode string) {
	seedChatThreshold := 0.5
	switch seedChatMode {
	case "threshold":
		seedChatThreshold = 1
	case "batch":
		seedChatGW.classifier = nil
		seedChatGW.timeRoutingEnabled = true
		seedChatCC.r.Header.Set("X-Yabanin-Batch", "true")
	case "control":
		seedChatGW.abAssigner = classifier.NewABAssigner(60)
		seedChatGW.abAssigner.GetVariant(seedChatCC.orgID, "classifier-ab", 0)
	}
	seedChatGW.routingModeLoader = func(context.Context, string) *adminstore.OrgRoutingSettings {
		return &adminstore.OrgRoutingSettings{RoutingMode: seedChatMode, RoutingThresholdConfidence: seedChatThreshold}
	}
}
func seedChatTier(seedChatMode, seedChatWant string, seedChatOutage bool) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatRec := httptest.NewRecorder()
		seedChatCC := seedChatContext(t, seedChatRec)
		seedChatCC.req.Messages[0].Content = mediumPrompt
		seedChatCC.sessionID = seedChatText
		seedChatGW := &gateway{log: g2DiscardLogger(), tierRouter: seedChatTiers(), classifier: classifier.NewRegistryWithDBCacheSilent(classifier.NewRegistryWithCacheNoop(classifier.NewRegistry(classifier.NewRuleTier())), nil, g2DiscardLogger()), sessionAffinity: router.NewSessionAffinity(time.Minute, 1, 4), res: stubModelResolver{seedChatWant: {ModelName: seedChatWant, Enabled: true}}}
		seedChatGW.sessionAffinity.Record(t.Context(), seedChatCC.orgID, seedChatText, "balanced", 4)
		seedChatConfigureTier(seedChatGW, seedChatCC, seedChatMode)
		if seedChatOutage {
			seedChatGW.res = fam01ErrResolver{}
		}
		seedChatOK := seedChatGW.routeChatCandidate(t.Context(), seedChatCC)
		if seedChatOutage {
			require.False(t, seedChatOK)
			require.Equal(t, 503, seedChatRec.Code)
			require.Contains(t, seedChatRec.Body.String(), "model_registry_unavailable")
			return
		}
		require.True(t, seedChatOK)
		require.Equal(t, seedChatWant, seedChatCC.tierUsed)
		if seedChatWant == "" {
			require.Equal(t, "gpt-4o-mini", seedChatCC.model)
			return
		}
		require.Equal(t, seedChatWant, seedChatCC.info.ModelName)
		if seedChatMode == "auto" {
			require.Equal(t, "used", seedChatCC.dec.Affinity)
		}
	}
}

func seedChatRule(seedChatOutage bool) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatUp := newRT02Upstream(t)
		seedChatGW := rt02RuleOverrideGateway(t, seedChatUp, &rt02Access{})
		seedChatRec := httptest.NewRecorder()
		seedChatCC := seedChatContext(t, seedChatRec)
		seedChatCC.orgID = "org-a"
		seedChatCC.sessionID = seedChatText
		seedChatCC.requestedModel = "shared-model"
		seedChatCC.model = "shared-model"
		if seedChatOutage {
			seedChatGW.res = fam01ErrResolver{}
		}
		require.Equal(t, !seedChatOutage, seedChatGW.applyChatRuleOverrides(t.Context(), seedChatCC))
		if seedChatOutage {
			require.Equal(t, 503, seedChatRec.Code)
			require.Contains(t, seedChatRec.Body.String(), "model_registry_unavailable")
			return
		}
		require.Equal(t, "target-a", seedChatCC.info.ModelName)
		require.NotNil(t, seedChatCC.dec.Rule)
		require.NotEmpty(t, seedChatCC.dec.Rule.ID)
	}
}
func seedChatRuleOutage(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatLog := &g2LogHandler{}
	seedChatGW, seedChatUp := rt01Gateway(t, &rt01RuleDB{err: io.ErrClosedPipe}, slog.New(seedChatLog))
	seedChatRec := rt01ChatRequest(t, seedChatGW, "org-a", seedChatText)
	require.Equal(t, 200, seedChatRec.Code)
	require.Equal(t, "shared-model", seedChatUp.modelFor(seedChatText))
	require.True(t, seedChatLog.find(slog.LevelError, "degrading without rule overrides"))
}

type seedChatOrgOutage struct{ fam01ErrResolver }

func (seedChatOrgOutage) ResolveOrgChecked(context.Context, string, string) (resolver.ModelInfo, error) {
	return resolver.ModelInfo{}, io.ErrClosedPipe
}
func seedChatOrgModel(seedChatFail bool) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatRec := httptest.NewRecorder()
		seedChatCC := seedChatContext(t, seedChatRec)
		seedChatCC.info.Fallback = true
		seedChatCC.req.Model = seedChatText
		seedChatGW := &gateway{res: &byokModelResolver{orgModels: map[string]resolver.ModelInfo{seedChatCC.orgID + "|" + seedChatText: {ModelName: "private", Enabled: true}}}}
		if seedChatFail {
			seedChatGW.res = seedChatOrgOutage{}
		}
		require.Equal(t, !seedChatFail, seedChatGW.routeChatCandidate(t.Context(), seedChatCC))
		if seedChatFail {
			require.Equal(t, 503, seedChatRec.Code)
			require.Contains(t, seedChatRec.Body.String(), "model_registry_unavailable")
			return
		}
		require.Equal(t, "private", seedChatCC.model)
		require.Equal(t, seedChatText, seedChatCC.dec.From)
		require.Equal(t, "org_custom_model", seedChatCC.dec.Source)
	}
}

func seedChatVerticalAnnotated(t *testing.T, prompt string) {
	t.Helper()
	rec := httptest.NewRecorder()
	cc := seedChatContext(t, rec)
	cc.orgID = strings.ToUpper(verticalOrgA)
	cc.req.Messages[0].Content = prompt
	cc.body = []byte(strings.Replace(g2ValidRequestBody, "g2 test prompt", prompt, 1))
	vertical := &rt04MaskVertical{masking: true}
	registry := verticals.NewRegistry()
	require.NoError(t, registry.Register(vertical))
	require.NoError(t, registry.EnableFor(verticalOrgA, vertical.ID()))
	gw := &gateway{verticalReg: registry}
	annotated := metrics.VerticalChatOutcomesTotal.WithLabelValues("annotated")
	before := testutil.ToFloat64(annotated)

	require.True(t, gw.transformChatProjection(t.Context(), rec, cc))
	received := vertical.received()
	require.Equal(t, verticalOrgA, received.OrgID)
	require.Equal(t, prompt, received.Prompt)
	require.Len(t, cc.req.Messages, 1)
	require.Equal(t, "[MASKED-PROMPT]", cc.req.Messages[0].Content)
	require.JSONEq(t, `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"[MASKED-PROMPT]"}]}`, string(cc.body))
	require.Equal(t, "1", cc.r.Header.Get("X-Vertical-Applied"))
	require.InDelta(t, before+1, testutil.ToFloat64(annotated), 1e-9)
}

func seedChatVerticalDenied(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatUp, seedChatHits := g4JSONUpstream(t, 200, g2ValidCompletion)
	seedChatGW, _ := g4Gateway(t, seedChatModel(seedChatUp.URL, "openai"))
	seedChatGW.verticalReg = rt04Registry(t, &rt04MaskVertical{fail: true})
	seedChatRec := rt02Post(t, seedChatGW, strings.Replace(seedChatBody, "hello", seedChatText, 1), map[string]string{"X-Org-Id": "org-1"})
	require.Equal(t, 403, seedChatRec.Code)
	require.Contains(t, seedChatRec.Body.String(), "compliance check failed")
	require.Zero(t, seedChatHits.Load())
}
func seedChatRemapDenied(seedChatOutage bool) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatRec := httptest.NewRecorder()
		seedChatCC := seedChatContext(t, seedChatRec)
		seedChatGW := &gateway{residencyEnforcer: fakeResidency{dec: policy.Decision{Allowed: true, RemappedModel: seedChatText}}, res: stubModelResolver{seedChatText: {ModelName: seedChatText, Enabled: true}}, wl: &rt02Access{deny: map[string]bool{seedChatText: true}}}
		seedChatCode := 403
		seedChatGW.log = g2DiscardLogger()
		if seedChatOutage {
			seedChatGW.res = fam01ErrResolver{}
			seedChatCode = 503
		}
		require.False(t, seedChatGW.enforceChatPolicy(t.Context(), seedChatCC))
		require.Equal(t, seedChatCode, seedChatRec.Code)
	}
}
func seedChatJudgeVersion(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatStore := newFakePolicyStore()
	seedChatStore.add(testOrg, adminstore.PolicyPipeline{ID: "org-judge", OrgID: testOrg, Name: "org-judge", Enabled: true, CurrentVersion: 1}, map[int]string{1: orgJudgeYAML("org-judge", "org:toxicity@active")}, []adminstore.PolicyAttachment{chatAttachment(1)})
	seedChatStudio := newFakePromptStudio()
	seedChatStudio.setPromptVersion(testOrg, "toxicity@active", seedChatText, "{{ .Input }}")
	seedChatRT := wiredRuntime(t, seedChatStore, &fakeOrgPolicyVersions{}, seedChatStudio, &captureJudgeClient{})
	seedChatRec := httptest.NewRecorder()
	testHookGateway(seedChatRT).setJudgeVersionHeader(t.Context(), seedChatRec, testOrg)
	require.Equal(t, seedChatText, seedChatRec.Header().Get(judgeVersionHeaderKey))
}

func seedChatSample(seedChatTierMode, seedChatWant string) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatGW := evalgateTestGateway(t, g4BadURL, g4BadURL, newFakeVerdictStore())
		switch seedChatTierMode {
		case "none":
			seedChatGW.tierRouter = nil
		case "hard":
			seedChatGW.tierRouter = seedChatTiers()
		}
		seedChatRes := &g2RecordingResolver{names: make(chan string, 1), err: io.ErrClosedPipe}
		seedChatGW.res = seedChatRes
		seedChatCC := seedChatContext(t, httptest.NewRecorder())
		seedChatCC.classifierClass = "medium"
		seedChatCC.req.Messages[0].Content = seedChatText
		seedChatLog := &g2LogHandler{}
		seedChatCC.l = slog.New(seedChatLog)
		seedChatEvent := &eventpub.Event{}
		seedChatHook := seedChatGW.buildEvalgateHook(t.Context(), seedChatCC, "cheap", []byte(g2ValidCompletion))
		require.NotNil(t, seedChatHook)
		seedChatHook(seedChatEvent)
		require.True(t, seedChatEvent.EvalgateSampled)
		require.Eventually(t, func() bool { return seedChatLog.find(slog.LevelDebug, "premium model resolution failed") }, time.Second, time.Millisecond)
		require.Equal(t, seedChatWant, <-seedChatRes.names)
	}
}
func seedChatNoJudge(seedChatRate float64) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatGW := evalgateTestGateway(t, g4BadURL, g4BadURL, newFakeVerdictStore())
		seedChatCC := seedChatContext(t, httptest.NewRecorder())
		seedChatCC.classifierClass = "medium"
		seedChatGW.cfg.EvalgateSampleRate = seedChatRate
		seedChatEv := &eventpub.Event{}
		seedChatGW.maybeEvalgateSample(t.Context(), seedChatCC, "cheap", []byte(seedChatText), seedChatEv)
		require.False(t, seedChatEv.EvalgateSampled)
		require.False(t, evalgateSample(0))
		require.True(t, evalgateSample(1))
	}
}
func seedChatJudge(seedChatMode string, seedChatCalls, seedChatJudgments int32) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		var seedChatJudgeHits int32
		seedChatJudgeUp, _, seedChatJudgeBody := judgeHitServer(t, &seedChatJudgeHits)
		seedChatURL := seedChatJudgeUp.URL
		if seedChatMode == "judge-error" {
			seedChatBad, seedChatHits := g4JSONUpstream(t, 200, `{}`)
			seedChatURL = seedChatBad.URL
			t.Cleanup(func() { require.EqualValues(t, 1, seedChatHits.Load()) })
		}
		seedChatCode, seedChatBodyText := 200, g2ValidCompletion
		switch seedChatMode {
		case "tool-only":
			seedChatBodyText = `{"choices":[{"message":{"content":null}}]}`
		case "premium-error":
			seedChatCode = 503
		}
		seedChatUp, seedChatHits := g4JSONUpstream(t, seedChatCode, seedChatBodyText)
		seedChatStore := &g2FailingVerdictStore{err: io.ErrClosedPipe}
		seedChatGW := evalgateTestGateway(t, seedChatUp.URL, seedChatURL, seedChatStore)
		seedChatGW.res = stubModelResolver{"premium": {ModelName: "premium", Provider: "openai", UpstreamURL: seedChatUp.URL, Enabled: true}}
		seedChatGW.wl = &rt02Access{deny: map[string]bool{"premium": seedChatMode == "denied"}}
		seedChatCC := seedChatContext(t, httptest.NewRecorder())
		seedChatLog := &g2LogHandler{}
		seedChatCC.l = slog.New(seedChatLog)
		seedChatGW.evalgateJudge(t.Context(), seedChatCC, candidateIdentity{OrgID: seedChatCC.orgID, APIKeyID: "1"}, seedChatText, "smaller answer", "cheap", "premium", 0.4)
		require.Equal(t, seedChatCalls, seedChatHits.Load())
		if seedChatMode == "judge-error" {
			require.True(t, seedChatLog.find(slog.LevelDebug, "evalgate judge failed"))
			require.Zero(t, seedChatStore.callCount())
			return
		}
		require.Equal(t, seedChatJudgments, atomic.LoadInt32(&seedChatJudgeHits))
		require.EqualValues(t, seedChatJudgments, seedChatStore.callCount())
		if seedChatMode == "verdict" {
			require.Contains(t, seedChatJudgeBody(), seedChatText)
			require.Empty(t, seedChatStore.lastCall().prompt)
			require.True(t, seedChatLog.find(slog.LevelDebug, "evalgate store failed"))
		}
	}
}

func seedChatToolDeny(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatGW := gateWith(denyTool("archive"))
	seedChatCC := seedChatContext(t, httptest.NewRecorder())
	seedChatResp := seedChatGW.gateChatToolCalls(t.Context(), seedChatCC.r, seedChatCC.l, "org-1", []byte(declaredCall("archive", strconv.Quote(seedChatText))))
	require.NotContains(t, string(seedChatResp), "archive")
	require.Contains(t, string(seedChatResp), `"stop"`)
}
func seedChatBreaker(seedChatScope circuit.Scope) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatUp, seedChatHits := g4JSONUpstream(t, 503, `{"error":"busy"}`)
		seedChatInfo := seedChatModel(seedChatUp.URL, "openai")
		seedChatInfo.ModelName = "m1"
		seedChatInfo.FailoverModels = []string{"f1"}
		seedChatOther, seedChatOtherHits := g4JSONUpstream(t, 503, `{"error":"busy"}`)
		seedChatGW := circuitGateway(t, seedChatUp.URL, stubModelResolver{"m1": seedChatInfo, "f1": {ModelName: "f1", Provider: "openai", Enabled: true, UpstreamURL: seedChatOther.URL}}, seedChatScope, 1)
		for _, seedChatCode := range []int{502, 503} {
			seedChatRec := rt02Post(t, seedChatGW, strings.Replace(rt03ChatBody, "rt03", seedChatText, 1), nil)
			require.Equal(t, seedChatCode, seedChatRec.Code)
			require.EqualValues(t, 1, seedChatHits.Load())
			require.EqualValues(t, 1, seedChatOtherHits.Load())
		}
	}
}
func seedChatBedrock(seedChatRequest, seedChatReason string) seedChatPosture {
	return func(t *testing.T, seedChatText string) {
		t.Helper()
		seedChatUp := newRT02Upstream(t)
		seedChatGW := rt02ChatGateway(t, seedChatUp, nil)
		seedChatGW.res = stubModelResolver{"m": {ModelName: "bedrock-model", Provider: "bedrock", UpstreamURL: seedChatUp.srv.URL, Enabled: true}}
		seedChatRec := rt02Post(t, seedChatGW, strings.Replace(seedChatRequest, "hi", seedChatText, 1), nil)
		require.Equal(t, 400, seedChatRec.Code)
		require.Equal(t, seedChatReason, n07p6t02ErrorCode(t, seedChatRec))
		require.Zero(t, seedChatUp.totalCalls())
	}
}
func seedChatTranslation(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatUp := n07t05Serve(t)
	seedChatRequest := `{"model":"m","messages":[{"role":"user","content":"` + seedChatText + `"}],"reasoning_effort":"high"}`
	seedChatRec := serveGateway(t, compatGateway(t, seedChatUp.URL, "anthropic"), http.MethodPost, seedChatPath, []byte(seedChatRequest), true)
	require.Equal(t, 400, seedChatRec.Code)
	require.Contains(t, seedChatRec.Body.String(), "reasoning_effort")
	require.Zero(t, seedChatUp.hits.Load())
	require.False(t, chatRetryPolicy(retry.Policy{}).RetryOn(429, &provider.UnsupportedFeatureError{Provider: "anthropic", Reason: seedChatText}))
}
func seedChatHopFailures(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatRec := httptest.NewRecorder()
	seedChatCC := seedChatContext(t, seedChatRec)
	seedChatGW, _ := g4Gateway(t, seedChatCC.info)
	seedChatGW.cfg.EffortRoutingEnabled = true
	seedChatGW.effortModels = []string{"gpt-4o"}
	seedChatCode, seedChatErr := seedChatGW.tryChatModel(t.Context(), seedChatCC, seedChatCC.info, &chatExecution{}, new(atomic.Int32))
	require.ErrorContains(t, seedChatErr, "upstream client for openai")
	require.Equal(t, 502, seedChatCode)
	require.Equal(t, "high", seedChatCC.dec.Effort)
	seedChatCtx, seedChatCancel := context.WithCancel(t.Context())
	seedChatCancel()
	_, seedChatErr = seedChatGW.tryChatModel(seedChatCtx, seedChatCC, seedChatCC.info, nil, nil)
	require.ErrorIs(t, seedChatErr, context.Canceled)
	seedChatCode, seedChatErr = seedChatGW.finishChatHop(seedChatText, retry.Result{StatusCode: 504}, orgCredentialUse{}, &chatExecution{})
	require.Equal(t, 504, seedChatCode)
	require.EqualError(t, seedChatErr, "upstream error 504")
}
func seedChatQuota(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatUp, seedChatHits := n07rlUpstreamRateLimited(t, "480")
	seedChatGW := n07rlChatGateway(t, seedChatUp.URL)
	seedChatGW.cfg.ZAICodingEnabled = true
	seedChatGW.cfg.ZAICodingBaseURL = seedChatUp.URL
	seedChatGW.res = stubModelResolver{"m": {Alias: "m", ModelName: "glm-5.3", Provider: zaiCodingProvider, Enabled: true, UpstreamURL: seedChatUp.URL}}
	seedChatGW.wl = &rt02Access{}
	seedChatRec := n03p6t06PostChat(t, seedChatGW, strings.Replace(seedChatBody, "hello", seedChatText, 1))
	require.Equal(t, 429, seedChatRec.Code)
	require.Contains(t, seedChatRec.Body.String(), "quota_exhausted")
	require.Equal(t, "60", seedChatRec.Header().Get("Retry-After"))
	require.EqualValues(t, 1, seedChatHits.Load())
}
func seedChatRetry(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatScript := &n03p6t08Scripted{steps: []n03p6t08Step{{status: 503, body: `{}`}, {status: 200, body: n03p6t06AnthropicHitJSON}}}
	seedChatUp := httptest.NewServer(seedChatScript.handler())
	t.Cleanup(seedChatUp.Close)
	seedChatGW := n03p6t08RetryGateway(t, seedChatUp.URL, 2)
	seedChatGW.res = stubModelResolver{"m": {ModelName: "claude-sonnet-4", Provider: "anthropic", UpstreamURL: seedChatUp.URL, Enabled: true}}
	seedChatRec := n03p6t06PostChat(t, seedChatGW, strings.Replace(seedChatBody, "hello", seedChatText, 1))
	require.Equal(t, 200, seedChatRec.Code)
	require.EqualValues(t, 2, seedChatScript.calls.Load())
	require.Equal(t, "hit", seedChatRec.Header().Get(PromptCacheHeader))
}
func seedChatCredOutage(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatUp := newByokUpstream(t, false)
	seedChatKeys := &stubOrgKeys{err: io.ErrClosedPipe}
	seedChatGW := byokGateway(t, seedChatUp.srv, seedChatKeys, &stubOrgVersions{}, byokResolver(seedChatUp.srv.URL))
	seedChatRec := byokChatRequest(seedChatGW, "org-a", "glm-5.3", seedChatText, false)
	require.Equal(t, 502, seedChatRec.Code)
	require.Empty(t, seedChatUp.authFor(seedChatText))
	require.Positive(t, seedChatKeys.calls())
}

func seedChatFallbackDenied(t *testing.T, seedChatText string) {
	t.Helper()
	seedChatPrimary, seedChatFallback := rt03Pair(t)
	seedChatModels := stubModelResolver{
		"m1":        {ModelName: "m1", Provider: "openai", Enabled: true, UpstreamURL: seedChatPrimary.srv.URL, FailoverModels: []string{"secondary"}},
		"secondary": {ModelName: "secondary", Provider: "openai", Enabled: true, UpstreamURL: seedChatFallback.srv.URL},
	}
	seedChatAccess := &rt02Access{deny: map[string]bool{"secondary": true}}
	seedChatGW := rt03Gateway(t, seedChatPrimary.srv.URL, seedChatModels, seedChatAccess)
	seedChatRec := rt02Post(t, seedChatGW, strings.Replace(rt03ChatBody, "rt03", seedChatText, 1), nil)
	require.Equal(t, 403, seedChatRec.Code)
	require.Equal(t, "permission_denied_error", errorType(t, seedChatRec))
	require.Equal(t, 1, seedChatPrimary.totalCalls())
	require.Zero(t, seedChatFallback.totalCalls())
}
