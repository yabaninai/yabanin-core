package cli

// Registry wiring is exercised without external services. Reload postures
// drive the real compiler, including the prompt pins retained across loads.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/cache"
	"github.com/reireirei/yabanin/pkg/gateway/internal/routehint"
	"github.com/reireirei/yabanin/pkg/labels"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/reireirei/yabanin/pkg/pipeline/llmjudge"
	"github.com/reireirei/yabanin/pkg/requestid"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/upstream"
)

type seedPolicyRtPosture func(*testing.T, string)

func seedPolicyRtReplay(seedPolicyRtF *fuzzSeedRegistrar, seedPolicyRtCases ...seedPolicyRtPosture) {
	for seedPolicyRtIndex := range seedPolicyRtCases {
		seedPolicyRtF.Add(byte(seedPolicyRtIndex), "fixture")
	}
	seedPolicyRtF.Fuzz(func(t *testing.T, seedPolicyRtSel byte, seedPolicyRtInput string) {
		t.Helper()
		seedPolicyRtCases[int(seedPolicyRtSel)%len(seedPolicyRtCases)](t, seedPolicyRtInput[:min(len(seedPolicyRtInput), 128)])
	})
}

// fuzzSeedPolicyRuntimeSnapshots checks startup wiring and atomic org reloads.
func fuzzSeedPolicyRuntimeSnapshots(seedPolicyRtF *fuzzSeedRegistrar) {
	seedPolicyRtReplay(seedPolicyRtF,
		seedPolicyRtNoDatabase, seedPolicyRtDefaultUnavailable, seedPolicyRtMissingStore, seedPolicyRtBootFailure, seedPolicyRtBootVersionReader,
		seedPolicyRtNoPromptStudio, seedPolicyRtDurablePins, seedPolicyRtPriorPins, seedPolicyRtPinWriteFailure, seedPolicyRtUnknownPrompt,
		seedPolicyRtLazyRecorder, seedPolicyRtInjectedPartials, seedPolicyRtExplicitPartials,
		seedPolicyRtBadOrgRegistry, seedPolicyRtBadPlanRegistry, seedPolicyRtCanceledReload,
		seedPolicyRtEviction,
	)
}

// fuzzSeedPolicyRuntimeDecisions checks request scoping and decision envelopes.
func fuzzSeedPolicyRuntimeDecisions(seedPolicyRtF *fuzzSeedRegistrar) {
	seedPolicyRtReplay(seedPolicyRtF,
		seedPolicyRtForeignOutcome, seedPolicyRtCopyHint, seedPolicyRtNoHintRequest, seedPolicyRtScopedAttachment,
		seedPolicyRtWorkloadMeta, seedPolicyRtEmptyProjection, seedPolicyRtGuardrailUnknown,
		seedPolicyRtMaskObservation, seedPolicyRtTruncatedDecision, seedPolicyRtEmptyTrace, seedPolicyRtLongTraceField,
		seedPolicyRtMergeEvents, seedPolicyRtReplaceMalformedBase, seedPolicyRtKeepBaseWithoutPost,
		seedPolicyRtKeepBaseWithMalformedPost, seedPolicyRtAbsentEvent, seedPolicyRtAbsentJudgeRequest,
		seedPolicyRtJudgeModelResolved, seedPolicyRtJudgeModelUnavailable, seedPolicyRtJudgeModelUnknown,
	)
}

// fuzzSeedPolicyRuntimeReplay checks stream-stage enforcement and replay wire shape.
func fuzzSeedPolicyRuntimeReplay(seedPolicyRtF *fuzzSeedRegistrar) {
	seedPolicyRtReplay(seedPolicyRtF,
		seedPolicyRtReplayNoRuntime, seedPolicyRtReplayNoOrg, seedPolicyRtPostNoRuntime, seedPolicyRtPostNoOrg,
		seedPolicyRtReplayTightened, seedPolicyRtReplayPrefixDeny, seedPolicyRtReplayMask,
		seedPolicyRtReplayContentless, seedPolicyRtSpliceBadDocument, seedPolicyRtSpliceMissingChoices,
		seedPolicyRtSpliceBadChoices, seedPolicyRtSpliceBadMessage,
	)
}

const seedPolicyRtOrg = "policy-runtime-seed"

func seedPolicyRtRequest(seedPolicyRtCtx context.Context, seedPolicyRtOrgID string) *http.Request {
	seedPolicyRtReq := httptest.NewRequestWithContext(seedPolicyRtCtx, http.MethodPost, "/v1/chat/completions", nil)
	seedPolicyRtReq.Header.Set("X-Org-Id", seedPolicyRtOrgID)
	return seedPolicyRtReq
}

func seedPolicyRtAdd(seedPolicyRtStore *fakePolicyStore, seedPolicyRtID, seedPolicyRtYAML string, seedPolicyRtAtts ...adminstore.PolicyAttachment) {
	seedPolicyRtStore.add(seedPolicyRtOrg, adminstore.PolicyPipeline{ID: seedPolicyRtID, OrgID: seedPolicyRtOrg, Enabled: true, CurrentVersion: 1},
		map[int]string{1: seedPolicyRtYAML}, seedPolicyRtAtts)
}

func seedPolicyRtNoDatabase(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	var seedPolicyRtLogs bytes.Buffer
	seedPolicyRtLog := slog.New(slog.NewTextHandler(&seedPolicyRtLogs, nil))
	seedPolicyRtGW := &gateway{log: seedPolicyRtLog}
	buildPolicyRuntime(t.Context(), &gatewayWiring{l: seedPolicyRtLog, policy: PolicyWiring{Mode: PolicyModeEnforce}}, seedPolicyRtGW)
	require.Contains(t, seedPolicyRtLogs.String(), "no database configured")
	seedPolicyRtRequireUnavailable(t, seedPolicyRtGW, seedPolicyRtInput)
	require.Contains(t, seedPolicyRtLogs.String(), "failure_class=runtime_unavailable")
}

func seedPolicyRtDefaultUnavailable(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtRT := newUnavailablePolicyRuntime(PolicyModeEnforce, "", nil)
	require.Same(t, slog.Default(), seedPolicyRtRT.log)
	seedPolicyRtRequireUnavailable(t, testHookGateway(seedPolicyRtRT), seedPolicyRtInput)
}

func seedPolicyRtRequireUnavailable(t *testing.T, seedPolicyRtGW *gateway, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), seedPolicyRtOrg)
	seedPolicyRtRec := httptest.NewRecorder()
	seedPolicyRtBody := []byte(seedPolicyRtInput)
	seedPolicyRtGot, seedPolicyRtEvent, seedPolicyRtOK := seedPolicyRtGW.policyPreUpstream(seedPolicyRtRec, seedPolicyRtReq, "chat", "m", "openai", seedPolicyRtBody)
	require.False(t, seedPolicyRtOK)
	require.Equal(t, http.StatusServiceUnavailable, seedPolicyRtRec.Code)
	require.Equal(t, "policy_temporarily_unavailable", hookReplayErrorCode(t, seedPolicyRtRec.Body.String()))
	require.Equal(t, seedPolicyRtBody, seedPolicyRtGot)
	require.Empty(t, seedPolicyRtEvent)
	require.False(t, seedPolicyRtGW.policyRuntime.hasSnapshot(seedPolicyRtOrg))
	require.Empty(t, seedPolicyRtGW.policyRuntime.judgePromptVersion(seedPolicyRtReq.Context(), seedPolicyRtOrg))
}

func seedPolicyRtMissingStore(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	var seedPolicyRtLogs bytes.Buffer
	seedPolicyRtLog := slog.New(slog.NewTextHandler(&seedPolicyRtLogs, nil))
	seedPolicyRtGW := &gateway{log: seedPolicyRtLog}
	buildPolicyRuntime(t.Context(), &gatewayWiring{pool: &pgxpool.Pool{}, l: seedPolicyRtLog, policy: PolicyWiring{Mode: PolicyModeEnforce}}, seedPolicyRtGW)
	require.Contains(t, seedPolicyRtLogs.String(), "adminstore does not carry the policystore request surface")
	seedPolicyRtRequireUnavailable(t, seedPolicyRtGW, seedPolicyRtInput)
}

func seedPolicyRtBootFailure(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtPrevious := llmjudge.DefaultDeps()
	t.Cleanup(func() { llmjudge.SetDefaultDeps(seedPolicyRtPrevious) })
	var seedPolicyRtLogs bytes.Buffer
	seedPolicyRtLog := slog.New(slog.NewTextHandler(&seedPolicyRtLogs, nil))
	seedPolicyRtGW := &gateway{log: seedPolicyRtLog}
	buildPolicyRuntime(t.Context(), &gatewayWiring{
		pool: &pgxpool.Pool{}, l: seedPolicyRtLog, adminStore: &adminstore.Store{},
		policy: PolicyWiring{Mode: PolicyModeEnforce, CalloutAllowHosts: []string{"bad_*pattern"}},
	}, seedPolicyRtGW)
	require.Contains(t, seedPolicyRtLogs.String(), "level=ERROR msg=\"policy pipeline unavailable\" mode=enforce")
	seedPolicyRtRequireUnavailable(t, seedPolicyRtGW, seedPolicyRtInput)
}

func seedPolicyRtBootVersionReader(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtPrevious := llmjudge.DefaultDeps()
	t.Cleanup(func() { llmjudge.SetDefaultDeps(seedPolicyRtPrevious) })
	seedPolicyRtDown := errors.New("seed version backend down")
	seedPolicyRtRedis := redis.NewClient(&redis.Options{MaxRetries: -1, DialerRetries: 1, Dialer: func(context.Context, string, string) (net.Conn, error) {
		return nil, seedPolicyRtDown
	}})
	t.Cleanup(func() { require.NoError(t, seedPolicyRtRedis.Close()) })
	seedPolicyRtLog := slog.New(slog.DiscardHandler)
	seedPolicyRtGW := &gateway{log: seedPolicyRtLog, pool: upstream.NewPool(upstream.Options{})}
	seedPolicyRtStore := &adminstore.Store{}
	buildPolicyRuntime(t.Context(), &gatewayWiring{
		pool: &pgxpool.Pool{}, l: seedPolicyRtLog, adminStore: seedPolicyRtStore, rdb: seedPolicyRtRedis,
		policy: PolicyWiring{Mode: PolicyModeEnforce, ColdFailureMode: PolicyColdFailureFailOpen},
	}, seedPolicyRtGW)
	seedPolicyRtRT := seedPolicyRtGW.policyRuntime
	require.NotNil(t, seedPolicyRtRT)
	require.Equal(t, PolicyColdFailureFailOpen, seedPolicyRtRT.coldFailureMode)
	require.Same(t, seedPolicyRtStore, seedPolicyRtRT.store)
	require.Same(t, seedPolicyRtStore, seedPolicyRtRT.sources)
	seedPolicyRtClient, seedPolicyRtOK := seedPolicyRtRT.orgJudgeDeps.Client.(*budgetedJudgeClient)
	require.True(t, seedPolicyRtOK)
	require.Same(t, seedPolicyRtGW.pool, seedPolicyRtClient.pool)
	require.Same(t, llmjudge.DefaultDeps().Client, seedPolicyRtClient)
	require.NotNil(t, seedPolicyRtRT.versions)
	_, seedPolicyRtErr := seedPolicyRtRT.versions.GetPolicyVersion(t.Context(), "tenant-"+seedPolicyRtInput)
	require.ErrorIs(t, seedPolicyRtErr, seedPolicyRtDown)
}

func seedPolicyRtNoPromptStudio(t *testing.T, _ string) {
	t.Helper()
	seedPolicyRtSource, seedPolicyRtOK := promptStudioSourcesFrom(nil)
	require.False(t, seedPolicyRtOK)
	require.Nil(t, seedPolicyRtSource)
}

type seedPolicyRtPinStore struct {
	*fakePolicyStore
	seedPolicyRtStored   map[string]map[string]adminstore.PromptPin
	seedPolicyRtWritten  map[string]map[string]adminstore.PromptPin
	seedPolicyRtWriteErr error
}

func (seedPolicyRtS *seedPolicyRtPinStore) LoadPolicySnapshot(seedPolicyRtCtx context.Context, seedPolicyRtOrgID string) (adminstore.PolicyPipelineSnapshot, error) {
	seedPolicyRtSnapshot, seedPolicyRtErr := seedPolicyRtS.fakePolicyStore.LoadPolicySnapshot(seedPolicyRtCtx, seedPolicyRtOrgID)
	seedPolicyRtSnapshot.PromptPins = seedPolicyRtS.seedPolicyRtStored
	return seedPolicyRtSnapshot, seedPolicyRtErr
}

func (seedPolicyRtS *seedPolicyRtPinStore) SavePolicyPromptPins(_ context.Context, seedPolicyRtOrgID, seedPolicyRtID string, seedPolicyRtVersion int, seedPolicyRtPins map[string]adminstore.PromptPin) error {
	seedPolicyRtS.seedPolicyRtWritten[fmt.Sprintf("%s/%s@%d", seedPolicyRtOrgID, seedPolicyRtID, seedPolicyRtVersion)] = seedPolicyRtPins
	return seedPolicyRtS.seedPolicyRtWriteErr
}

const seedPolicyRtRef = "org:classifier@active"

func seedPolicyRtJudgeFixture() (*fakePolicyStore, *fakePromptStudio, *captureJudgeClient) {
	seedPolicyRtStore := newFakePolicyStore()
	seedPolicyRtAdd(seedPolicyRtStore, "judge", orgJudgeYAML("seed-runtime-judge", seedPolicyRtRef), chatAttachment(1))
	seedPolicyRtStudio := newFakePromptStudio()
	seedPolicyRtJudge := &captureJudgeClient{response: `{"findings":[]}`}
	return seedPolicyRtStore, seedPolicyRtStudio, seedPolicyRtJudge
}

func seedPolicyRtJudgeRequest(t *testing.T, seedPolicyRtRT *PolicyRuntime, seedPolicyRtInput, seedPolicyRtVersion string) policyDecision {
	t.Helper()
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), seedPolicyRtOrg)
	seedPolicyRtBody, seedPolicyRtErr := json.Marshal(map[string][]pipeline.Message{"messages": {{Role: "user", Content: seedPolicyRtInput}}})
	require.NoError(t, seedPolicyRtErr)
	seedPolicyRtRec := httptest.NewRecorder()
	seedPolicyRtGW := testHookGateway(seedPolicyRtRT)
	seedPolicyRtGot, seedPolicyRtEvent, seedPolicyRtOK := seedPolicyRtGW.policyPreUpstream(seedPolicyRtRec, seedPolicyRtReq, "chat", "m", "openai", seedPolicyRtBody)
	require.True(t, seedPolicyRtOK)
	require.Equal(t, seedPolicyRtBody, seedPolicyRtGot)
	seedPolicyRtGW.setJudgeVersionHeader(seedPolicyRtReq.Context(), seedPolicyRtRec, seedPolicyRtOrg)
	require.Equal(t, seedPolicyRtVersion, seedPolicyRtRec.Header().Get(judgeVersionHeaderKey))
	seedPolicyRtDecisions := parseDecisions(t, seedPolicyRtEvent)
	require.Len(t, seedPolicyRtDecisions, 1)
	require.Equal(t, "allow", seedPolicyRtDecisions[0].AppliedAction)
	return seedPolicyRtDecisions[0]
}

func seedPolicyRtDurablePins(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtBase, seedPolicyRtStudio, seedPolicyRtJudge := seedPolicyRtJudgeFixture()
	seedPolicyRtPin := adminstore.PromptPin{Ref: seedPolicyRtRef, Version: "8", Body: "Activated: {{ .Input }}"}
	seedPolicyRtStore := &seedPolicyRtPinStore{
		fakePolicyStore:     seedPolicyRtBase,
		seedPolicyRtStored:  map[string]map[string]adminstore.PromptPin{"judge@1": {seedPolicyRtRef: seedPolicyRtPin}},
		seedPolicyRtWritten: make(map[string]map[string]adminstore.PromptPin),
	}
	seedPolicyRtStudio.setPromptVersion(seedPolicyRtOrg, "classifier@active", "9", "New label: {{ .Input }}")
	seedPolicyRtRT := wiredRuntime(t, seedPolicyRtStore, nil, seedPolicyRtStudio, seedPolicyRtJudge)
	seedPolicyRtText := "document-" + hex.EncodeToString([]byte(seedPolicyRtInput))
	seedPolicyRtDecision := seedPolicyRtJudgeRequest(t, seedPolicyRtRT, seedPolicyRtText, "8")
	require.Equal(t, []string{"Activated: " + seedPolicyRtText}, seedPolicyRtJudge.systemPrompts())
	require.Equal(t, map[string]map[string]adminstore.PromptPin{seedPolicyRtOrg + "/judge@1": {seedPolicyRtRef: seedPolicyRtPin}}, seedPolicyRtStore.seedPolicyRtWritten)
	require.Equal(t, "judge", seedPolicyRtDecision.PolicyID)
	require.Len(t, seedPolicyRtDecision.EffectiveHash, 64)
}

func seedPolicyRtPriorPins(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStore, seedPolicyRtStudio, seedPolicyRtJudge := seedPolicyRtJudgeFixture()
	seedPolicyRtVersions := &fakeOrgPolicyVersions{versions: map[string]int64{seedPolicyRtOrg: 11}}
	seedPolicyRtRT := wiredRuntime(t, seedPolicyRtStore, seedPolicyRtVersions, seedPolicyRtStudio, seedPolicyRtJudge)
	seedPolicyRtStudio.setPromptVersion(seedPolicyRtOrg, "classifier@active", "5", "Original: {{ .Input }}")
	seedPolicyRtText := "submission-" + hex.EncodeToString([]byte(seedPolicyRtInput))
	seedPolicyRtFirst := seedPolicyRtJudgeRequest(t, seedPolicyRtRT, seedPolicyRtText, "5")
	seedPolicyRtStudio.setPromptVersion(seedPolicyRtOrg, "classifier@active", "6", "Promoted: {{ .Input }}")
	seedPolicyRtVersions.bump(seedPolicyRtOrg)
	seedPolicyRtReloaded := seedPolicyRtJudgeRequest(t, seedPolicyRtRT, seedPolicyRtText, "5")
	require.Equal(t, int64(12), seedPolicyRtRT.orgs[seedPolicyRtOrg].version)
	require.Equal(t, seedPolicyRtFirst.EffectiveHash, seedPolicyRtReloaded.EffectiveHash)
	require.Equal(t, []string{"Original: " + seedPolicyRtText, "Original: " + seedPolicyRtText}, seedPolicyRtJudge.systemPrompts())
}

func seedPolicyRtPinWriteFailure(t *testing.T, _ string) {
	t.Helper()
	seedPolicyRtBase, seedPolicyRtStudio, seedPolicyRtJudge := seedPolicyRtJudgeFixture()
	seedPolicyRtDown := errors.New("pin write refused")
	seedPolicyRtStore := &seedPolicyRtPinStore{
		fakePolicyStore: seedPolicyRtBase, seedPolicyRtWriteErr: seedPolicyRtDown,
		seedPolicyRtWritten: make(map[string]map[string]adminstore.PromptPin),
	}
	seedPolicyRtStudio.setPromptVersion(seedPolicyRtOrg, "classifier@active", "6", "Record: {{ .Input }}")
	seedPolicyRtRT := wiredRuntime(t, seedPolicyRtStore, nil, seedPolicyRtStudio, seedPolicyRtJudge)
	seedPolicyRtOutcome := seedPolicyRtRT.entryWithOutcome(t.Context(), seedPolicyRtOrg)
	require.ErrorIs(t, seedPolicyRtOutcome.loadErr, seedPolicyRtDown)
	require.ErrorContains(t, seedPolicyRtOutcome.loadErr, "persist policy prompt pins")
	require.Nil(t, seedPolicyRtOutcome.entry)
	require.False(t, seedPolicyRtRT.hasSnapshot(seedPolicyRtOrg))
	require.Empty(t, seedPolicyRtJudge.systemPrompts())
	require.Equal(t, "6", seedPolicyRtStore.seedPolicyRtWritten[seedPolicyRtOrg+"/judge@1"][seedPolicyRtRef].Version)
}

func seedPolicyRtUnknownPrompt(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStore, seedPolicyRtStudio, seedPolicyRtJudge := seedPolicyRtJudgeFixture()
	seedPolicyRtStudio.setPromptVersion("other-tenant", "classifier@active", "9", "Foreign: {{ .Input }}")
	seedPolicyRtRT := wiredRuntime(t, seedPolicyRtStore, nil, seedPolicyRtStudio, seedPolicyRtJudge)
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), seedPolicyRtOrg)
	seedPolicyRtRec := httptest.NewRecorder()
	_, seedPolicyRtEvent, seedPolicyRtOK := testHookGateway(seedPolicyRtRT).policyPreUpstream(seedPolicyRtRec, seedPolicyRtReq, "chat", "m", "openai", []byte(seedPolicyRtInput))
	require.False(t, seedPolicyRtOK)
	require.Equal(t, http.StatusServiceUnavailable, seedPolicyRtRec.Code)
	require.Equal(t, "policy_configuration_unavailable", hookReplayErrorCode(t, seedPolicyRtRec.Body.String()))
	var seedPolicyRtConfig *policyConfigError
	require.ErrorAs(t, seedPolicyRtRT.requestOutcome(seedPolicyRtReq.Context(), seedPolicyRtOrg).loadErr, &seedPolicyRtConfig)
	require.Equal(t, policyConfigStageStepCompile, seedPolicyRtConfig.stage)
	require.ErrorContains(t, seedPolicyRtConfig, "no prompt with label")
	require.Empty(t, seedPolicyRtEvent)
	require.Empty(t, seedPolicyRtJudge.systemPrompts())
}

func seedPolicyRtLazyRecorder(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStudio := newFakePromptStudio()
	seedPolicyRtBody := "Content " + seedPolicyRtInput
	seedPolicyRtStudio.setPromptVersion(seedPolicyRtOrg, "classifier@active", "12", seedPolicyRtBody)
	seedPolicyRtRecorder := &promptVersionRecorder{inner: seedPolicyRtStudio.JudgePromptSource(seedPolicyRtOrg)}
	seedPolicyRtWant := llmjudge.Prompt{Ref: seedPolicyRtRef, Version: "12", Body: seedPolicyRtBody}
	seedPolicyRtPrompt, seedPolicyRtErr := seedPolicyRtRecorder.Load(t.Context(), seedPolicyRtRef)
	require.NoError(t, seedPolicyRtErr)
	require.Equal(t, seedPolicyRtWant, seedPolicyRtPrompt)
	require.Equal(t, map[string]llmjudge.Prompt{seedPolicyRtRef: seedPolicyRtWant}, seedPolicyRtRecorder.pins)
	require.Equal(t, "12", seedPolicyRtRecorder.firstVersion)
}

func seedPolicyRtInjectedPartials(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStore := newFakePolicyStore()
	seedPolicyRtYAML := strings.Replace(partialsSubstituteYAML("seed-runtime-partials"), "    params:\n      on_missing: error\n", "", 1)
	seedPolicyRtAdd(seedPolicyRtStore, "z-observation", flagWordYAML("seed-runtime-observe", "outside-policy"), chatAttachment(2))
	seedPolicyRtAdd(seedPolicyRtStore, "a-partials", seedPolicyRtYAML, chatAttachment(2))
	seedPolicyRtStudio := newFakePromptStudio()
	seedPolicyRtStudio.setPartial(seedPolicyRtOrg, "greeting", "HELLO {{partials.greeting}}")
	seedPolicyRtRT := wiredRuntime(t, seedPolicyRtStore, nil, seedPolicyRtStudio, nil)
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), seedPolicyRtOrg)
	seedPolicyRtSuffix := hex.EncodeToString([]byte(seedPolicyRtInput))
	seedPolicyRtGot, seedPolicyRtEvent, seedPolicyRtOK := testHookGateway(seedPolicyRtRT).policyPreUpstream(httptest.NewRecorder(), seedPolicyRtReq,
		"chat", "m", "openai", []byte("{{partials.greeting}} / "+seedPolicyRtSuffix))
	require.True(t, seedPolicyRtOK)
	require.Equal(t, "HELLO {{partials.greeting}} / "+seedPolicyRtSuffix, string(seedPolicyRtGot))
	seedPolicyRtDecisions := parseDecisions(t, seedPolicyRtEvent)
	require.Len(t, seedPolicyRtDecisions, 2)
	require.Equal(t, "a-partials", seedPolicyRtDecisions[0].PolicyID)
	require.Equal(t, "z-observation", seedPolicyRtDecisions[1].PolicyID)
}

func seedPolicyRtExplicitPartials(t *testing.T, _ string) {
	t.Helper()
	seedPolicyRtStore := newFakePolicyStore()
	seedPolicyRtAdd(seedPolicyRtStore, "explicit-source", partialsSubstituteYAML("seed-runtime-explicit")+"      source: stored-scalar\n", chatAttachment(1))
	seedPolicyRtRT := wiredRuntime(t, seedPolicyRtStore, nil, newFakePromptStudio(), nil)
	seedPolicyRtOutcome := seedPolicyRtRT.entryWithOutcome(t.Context(), seedPolicyRtOrg)
	var seedPolicyRtConfig *policyConfigError
	require.ErrorAs(t, seedPolicyRtOutcome.loadErr, &seedPolicyRtConfig)
	require.Equal(t, policyConfigStageStepCompile, seedPolicyRtConfig.stage)
	require.ErrorContains(t, seedPolicyRtConfig, "params.source: string does not implement")
	require.Nil(t, seedPolicyRtOutcome.entry)
}

type seedPolicyRtChangingStudio struct {
	*fakePromptStudio
	seedPolicyRtHosts []string
}

func (seedPolicyRtS *seedPolicyRtChangingStudio) PartialsLookup(seedPolicyRtOrgID string) adminstore.PartialsSource {
	seedPolicyRtS.seedPolicyRtHosts[0] = "bad_*pattern"
	return seedPolicyRtS.fakePromptStudio.PartialsLookup(seedPolicyRtOrgID)
}

func seedPolicyRtBadOrgRegistry(t *testing.T, _ string) {
	t.Helper()
	seedPolicyRtBadRegistry(t, false)
}

func seedPolicyRtBadPlanRegistry(t *testing.T, _ string) {
	t.Helper()
	seedPolicyRtBadRegistry(t, true)
}

func seedPolicyRtBadRegistry(t *testing.T, seedPolicyRtPerPlan bool) {
	t.Helper()
	seedPolicyRtBase, _, seedPolicyRtJudge := seedPolicyRtJudgeFixture()
	seedPolicyRtHosts := []string{"allowed.example"}
	seedPolicyRtRT, seedPolicyRtErr := NewPolicyRuntime(seedPolicyRtBase, nil, PolicyModeEnforce, seedPolicyRtHosts, slog.New(slog.DiscardHandler))
	require.NoError(t, seedPolicyRtErr)
	seedPolicyRtStudio := newFakePromptStudio()
	seedPolicyRtRT.sources = seedPolicyRtStudio
	seedPolicyRtRT.orgJudgeDeps = llmjudge.Deps{Client: seedPolicyRtJudge}
	if seedPolicyRtPerPlan {
		// The partials source runs between the org and plan registry builds.
		seedPolicyRtRT.sources = &seedPolicyRtChangingStudio{fakePromptStudio: seedPolicyRtStudio, seedPolicyRtHosts: seedPolicyRtHosts}
	} else {
		seedPolicyRtHosts[0] = "bad_*pattern"
	}
	seedPolicyRtOutcome := seedPolicyRtRT.entryWithOutcome(t.Context(), seedPolicyRtOrg)
	require.ErrorContains(t, seedPolicyRtOutcome.loadErr, "policy engine rebuild: policy engine: callout runtime:")
	require.Nil(t, seedPolicyRtOutcome.entry)
	require.False(t, seedPolicyRtRT.hasSnapshot(seedPolicyRtOrg))
	require.Empty(t, seedPolicyRtJudge.systemPrompts())
}

func seedPolicyRtCanceledReload(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStore := newFakePolicyStore()
	seedPolicyRtAdd(seedPolicyRtStore, "active", denyWordYAML("seed-runtime-cancel", "blocked"), chatAttachment(1))
	var seedPolicyRtLogs bytes.Buffer
	seedPolicyRtRT, seedPolicyRtErr := NewPolicyRuntime(ctxHonoringStore{seedPolicyRtStore}, nil, PolicyModeEnforce, nil, slog.New(slog.NewTextHandler(&seedPolicyRtLogs, nil)))
	require.NoError(t, seedPolicyRtErr)
	seedPolicyRtNow := time.Unix(2400, 0)
	seedPolicyRtRT.now = func() time.Time { return seedPolicyRtNow }
	seedPolicyRtGood := seedPolicyRtRT.requestOutcome(t.Context(), seedPolicyRtOrg)
	require.NoError(t, seedPolicyRtGood.loadErr)
	require.NotNil(t, seedPolicyRtGood.entry)
	seedPolicyRtNow = seedPolicyRtNow.Add(time.Minute)
	seedPolicyRtCtx, seedPolicyRtCancel := context.WithCancel(t.Context())
	seedPolicyRtCancel()
	seedPolicyRtStale := seedPolicyRtRT.requestOutcome(seedPolicyRtCtx, seedPolicyRtOrg)
	require.ErrorIs(t, seedPolicyRtStale.loadErr, context.Canceled)
	require.True(t, seedPolicyRtStale.stale)
	require.Same(t, seedPolicyRtGood.entry, seedPolicyRtStale.entry)
	require.Contains(t, seedPolicyRtLogs.String(), "cache_state=stale failure_class=context_canceled")
	seedPolicyRtRecovered := seedPolicyRtRT.requestOutcome(t.Context(), seedPolicyRtOrg)
	require.NoError(t, seedPolicyRtRecovered.loadErr)
	require.NotSame(t, seedPolicyRtGood.entry, seedPolicyRtRecovered.entry)
	seedPolicyRtQuery := policyQuery{endpoint: "chat", hook: pipeline.HookPreUpstream, model: "m"}
	_, _, seedPolicyRtDenied := seedPolicyRtRT.evaluate(t.Context(), seedPolicyRtOrg, seedPolicyRtQuery,
		&pipeline.Payload{Kind: pipeline.KindRequest, Body: []byte("blocked " + seedPolicyRtInput)})
	require.True(t, seedPolicyRtDenied)
}

func seedPolicyRtEviction(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStore := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	seedPolicyRtRT := newTestRuntime(t, seedPolicyRtStore, nil, PolicyModeEnforce)
	seedPolicyRtNow := time.Unix(5000, 0)
	seedPolicyRtRT.now = func() time.Time { return seedPolicyRtNow }
	seedPolicyRtFresh := &orgPolicyEntry{loadedAt: seedPolicyRtNow.Add(-time.Second)}
	for seedPolicyRtIndex := range policyMaxOrgs - 1 {
		seedPolicyRtRT.orgs[fmt.Sprintf("warm-%d", seedPolicyRtIndex)] = seedPolicyRtFresh
	}
	seedPolicyRtRT.orgs["expired"] = &orgPolicyEntry{loadedAt: seedPolicyRtNow.Add(-time.Minute)}
	seedPolicyRtRT.orgs["oldest-live"] = &orgPolicyEntry{loadedAt: seedPolicyRtNow.Add(-2 * time.Second)}
	seedPolicyRtNewOrg := "new-" + seedPolicyRtInput
	seedPolicyRtOutcome := seedPolicyRtRT.entryWithOutcome(t.Context(), seedPolicyRtNewOrg)
	require.NoError(t, seedPolicyRtOutcome.loadErr)
	require.NotNil(t, seedPolicyRtOutcome.entry)
	require.Len(t, seedPolicyRtRT.orgs, policyMaxOrgs)
	require.False(t, seedPolicyRtRT.hasSnapshot("expired"))
	require.False(t, seedPolicyRtRT.hasSnapshot("oldest-live"))
	require.Same(t, seedPolicyRtFresh, seedPolicyRtRT.entry(t.Context(), "warm-0"))
	require.Same(t, seedPolicyRtOutcome.entry, seedPolicyRtRT.entry(t.Context(), seedPolicyRtNewOrg))
	require.EqualValues(t, 1, seedPolicyRtStore.listCalls.Load())
}

func seedPolicyRtForeignOutcome(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStore := newFakePolicyStore()
	seedPolicyRtAdd(seedPolicyRtStore, "origin", denyWordYAML("seed-runtime-context", "origin-only"), chatAttachment(1))
	seedPolicyRtOrigin := newTestRuntime(t, seedPolicyRtStore, nil, PolicyModeEnforce)
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), seedPolicyRtOrg)
	seedPolicyRtWarmed := requestPolicyEntryOutcome(seedPolicyRtReq, seedPolicyRtOrigin, seedPolicyRtOrg)
	require.NoError(t, seedPolicyRtWarmed.loadErr)
	require.NotNil(t, seedPolicyRtWarmed.entry)
	seedPolicyRtOtherStore := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	seedPolicyRtOther := newTestRuntime(t, seedPolicyRtOtherStore, nil, PolicyModeEnforce)
	seedPolicyRtParent := t.Context()
	seedPolicyRtCtx := withRequestPolicyEntryOutcome(seedPolicyRtParent, seedPolicyRtReq, seedPolicyRtOther, seedPolicyRtOrg)
	require.Same(t, seedPolicyRtParent, seedPolicyRtCtx)
	require.Same(t, seedPolicyRtParent, withRequestPolicyEntryOutcome(seedPolicyRtParent, seedPolicyRtReq, seedPolicyRtOrigin, "foreign-"+seedPolicyRtInput))
	seedPolicyRtDecision, seedPolicyRtMutated, seedPolicyRtDenied := seedPolicyRtOther.evaluate(seedPolicyRtCtx, seedPolicyRtOrg,
		policyQuery{endpoint: "chat", hook: pipeline.HookPreUpstream, model: "m"}, &pipeline.Payload{Kind: pipeline.KindRequest, Body: []byte("origin-only")})
	require.False(t, seedPolicyRtDenied)
	require.Empty(t, seedPolicyRtDecision)
	require.Nil(t, seedPolicyRtMutated)
	require.EqualValues(t, 1, seedPolicyRtOtherStore.listCalls.Load())
}

func seedPolicyRtCopyHint(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStore := newFakePolicyStore()
	seedPolicyRtAdd(seedPolicyRtStore, "z-hint", routeHintYAML("seed-runtime-route-primary", "openai"), chatAttachment(1))
	seedPolicyRtAdd(seedPolicyRtStore, "a-hint", routeHintYAML("seed-runtime-route-hint", "anthropic"), chatAttachment(1))
	seedPolicyRtGW, seedPolicyRtPrimary := hintChainGateway(newTestRuntime(t, seedPolicyRtStore, nil, PolicyModeEnforce),
		hintProviderResolver{providerByModel: map[string]string{"secondary": "anthropic", "tertiary": "meta"}})
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), seedPolicyRtOrg)
	seedPolicyRtParent := seedPolicyRtReq.Context()
	seedPolicyRtBody := []byte(`{"input":"` + hex.EncodeToString([]byte(seedPolicyRtInput)) + `"}`)
	seedPolicyRtGot, _, seedPolicyRtOK := seedPolicyRtGW.policyPreUpstream(httptest.NewRecorder(), seedPolicyRtReq, "chat", "m", "openai", seedPolicyRtBody)
	require.True(t, seedPolicyRtOK)
	require.Equal(t, seedPolicyRtBody, seedPolicyRtGot)
	seedPolicyRtCtx := withRequestRouteHint(seedPolicyRtParent, seedPolicyRtReq)
	require.Equal(t, "anthropic", routehint.HintFrom(seedPolicyRtCtx))
	require.Empty(t, routehint.HintFrom(seedPolicyRtParent))
	require.Equal(t, []string{"anthropic", "openai", "meta"}, providersOf(t, seedPolicyRtGW, seedPolicyRtCtx, seedPolicyRtPrimary))
}

func seedPolicyRtNoHintRequest(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtHint := "provider-" + seedPolicyRtInput
	seedPolicyRtParent := routehint.WithHint(t.Context(), seedPolicyRtHint)
	seedPolicyRtCtx := withRequestRouteHint(seedPolicyRtParent, nil)
	require.Same(t, seedPolicyRtParent, seedPolicyRtCtx)
	require.Equal(t, seedPolicyRtHint, routehint.HintFrom(seedPolicyRtCtx))
}

func seedPolicyRtScopedAttachment(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStore := newFakePolicyStore()
	seedPolicyRtAdd(seedPolicyRtStore, "scoped", denyWordYAML("seed-runtime-scoped", "restricted"),
		adminstore.PolicyAttachment{Endpoint: "messages", ModelPattern: "team-*", KeyLabel: "trusted"})
	seedPolicyRtGW := testHookGateway(newTestRuntime(t, seedPolicyRtStore, nil, PolicyModeEnforce))
	seedPolicyRtBody := []byte(`{"messages":[{"role":"user","content":"restricted"}]}`)
	seedPolicyRtModel := "team-" + hex.EncodeToString([]byte(seedPolicyRtInput))
	seedPolicyRtForeign := []labels.Source{{Name: "key"}, {Name: "team", Labels: labels.Set{"tier": "trusted"}}}
	seedPolicyRtRec, seedPolicyRtEvent, seedPolicyRtOK := seedPolicyRtScopedCall(t.Context(), seedPolicyRtGW, seedPolicyRtForeign, seedPolicyRtModel, seedPolicyRtBody)
	require.True(t, seedPolicyRtOK)
	require.Equal(t, http.StatusOK, seedPolicyRtRec.Code)
	require.Empty(t, seedPolicyRtEvent)
	seedPolicyRtKey := append(seedPolicyRtForeign, labels.Source{Name: "key", Labels: labels.Set{"tier": "trusted"}})
	seedPolicyRtRec, seedPolicyRtEvent, seedPolicyRtOK = seedPolicyRtScopedCall(t.Context(), seedPolicyRtGW, seedPolicyRtKey, seedPolicyRtModel, seedPolicyRtBody)
	require.False(t, seedPolicyRtOK)
	require.Equal(t, http.StatusBadRequest, seedPolicyRtRec.Code)
	require.Equal(t, "content_policy_violation", hookReplayErrorCode(t, seedPolicyRtRec.Body.String()))
	seedPolicyRtDecisions := parseDecisions(t, seedPolicyRtEvent)
	require.Len(t, seedPolicyRtDecisions, 1)
	require.Equal(t, "scoped", seedPolicyRtDecisions[0].PolicyID)
}

func seedPolicyRtScopedCall(seedPolicyRtCtx context.Context, seedPolicyRtGW *gateway, seedPolicyRtSources []labels.Source, seedPolicyRtModel string, seedPolicyRtBody []byte) (*httptest.ResponseRecorder, string, bool) {
	seedPolicyRtReq := seedPolicyRtRequest(withPrincipalLabelSources(seedPolicyRtCtx, seedPolicyRtSources), seedPolicyRtOrg)
	seedPolicyRtRec := httptest.NewRecorder()
	_, seedPolicyRtEvent, seedPolicyRtOK := seedPolicyRtGW.policyPreUpstream(seedPolicyRtRec, seedPolicyRtReq, "messages", seedPolicyRtModel, "openai", seedPolicyRtBody)
	return seedPolicyRtRec, seedPolicyRtEvent, seedPolicyRtOK
}

func seedPolicyRtWorkloadMeta(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), seedPolicyRtOrg)
	seedPolicyRtWorkload := "workload-" + hex.EncodeToString([]byte(seedPolicyRtInput))
	seedPolicyRtReq.Header.Set("X-Yabanin-Workload", seedPolicyRtWorkload)
	seedPolicyRtReq.Header.Set("X-Team-Id", "assigned-team")
	seedPolicyRtReq.Header.Set("X-API-Key-Id", "request-key")
	require.Equal(t, &pipeline.RequestMeta{
		Org: seedPolicyRtOrg, Key: "request-key", Model: "m", Provider: "openai",
		Labels: map[string]string{"team": "assigned-team", "workload": seedPolicyRtWorkload},
	}, policyMetaWithTeam(seedPolicyRtReq, seedPolicyRtOrg, "m", "openai"))
}

func seedPolicyRtEmptyProjection(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtMeta := &pipeline.RequestMeta{Org: "projection-" + seedPolicyRtInput}
	seedPolicyRtPayload := policyRequestPayload("messages", nil, seedPolicyRtMeta)
	require.Nil(t, seedPolicyRtPayload.Messages)
	require.Empty(t, seedPolicyRtPayload.Body)
	require.Equal(t, pipeline.KindRequest, seedPolicyRtPayload.Kind)
	require.Equal(t, "messages", seedPolicyRtPayload.Endpoint)
	require.Same(t, seedPolicyRtMeta, seedPolicyRtPayload.Meta)
}

func seedPolicyRtGuardrailUnknown(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	require.Equal(t, GuardrailDeny, policyGuardrailVerdict(pipeline.Action("unsupported-"+seedPolicyRtInput)))
}

func seedPolicyRtMaskObservation(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	const seedPolicyRtName = "seed-runtime-mask-observation"
	seedPolicyRtStore := newFakePolicyStore()
	seedPolicyRtYAML := strings.Replace(flagWordYAML(seedPolicyRtName, "record-marker"), "action: flag", "action: mask", 1)
	seedPolicyRtAdd(seedPolicyRtStore, "mask-observation", seedPolicyRtYAML, chatAttachment(1))
	seedPolicyRtGW := testHookGateway(newTestRuntime(t, seedPolicyRtStore, nil, PolicyModeEnforce))
	seedPolicyRtCounter := metrics.GatewayPolicyMasksTotal.WithLabelValues(seedPolicyRtName, "chat")
	t.Cleanup(func() { metrics.GatewayPolicyMasksTotal.DeleteLabelValues(seedPolicyRtName, "chat") })
	seedPolicyRtBefore := testutil.ToFloat64(seedPolicyRtCounter)
	seedPolicyRtBody := []byte("record-marker / " + seedPolicyRtInput)
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), seedPolicyRtOrg)
	seedPolicyRtGot, seedPolicyRtEvent, seedPolicyRtOK := seedPolicyRtGW.policyPreUpstream(httptest.NewRecorder(), seedPolicyRtReq, "chat", "m", "openai", seedPolicyRtBody)
	require.True(t, seedPolicyRtOK)
	require.Equal(t, seedPolicyRtBody, seedPolicyRtGot)
	seedPolicyRtDecisions := parseDecisions(t, seedPolicyRtEvent)
	require.Len(t, seedPolicyRtDecisions, 1)
	require.Equal(t, "mask", seedPolicyRtDecisions[0].EffectiveAction)
	require.Equal(t, "flag", seedPolicyRtDecisions[0].AppliedAction)
	require.InDelta(t, seedPolicyRtBefore+1, testutil.ToFloat64(seedPolicyRtCounter), 0.0001)
}

func seedPolicyRtTruncatedDecision(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	const seedPolicyRtCount = 70
	var seedPolicyRtYAML strings.Builder
	seedPolicyRtYAML.WriteString("apiVersion: ypp/v1\nkind: Policy\nname: seed-runtime-trace\nmode: enforce\nhooks: [pre_upstream]\nsteps:\n")
	for seedPolicyRtIndex := range seedPolicyRtCount {
		fmt.Fprintf(&seedPolicyRtYAML, "  - id: observation-%02d\n    detector: builtin/contains\n    params: {words: [trace-marker], action: flag}\n", seedPolicyRtIndex)
	}
	seedPolicyRtStore := newFakePolicyStore()
	seedPolicyRtAdd(seedPolicyRtStore, "trace", seedPolicyRtYAML.String(), chatAttachment(1))
	seedPolicyRtGW := testHookGateway(newTestRuntime(t, seedPolicyRtStore, nil, PolicyModeEnforce))
	seedPolicyRtID := traceStampTestID(t, "runtime-decision")
	seedPolicyRtReq := seedPolicyRtRequest(requestid.NewContext(t.Context(), requestid.ID(seedPolicyRtID)), seedPolicyRtOrg)
	seedPolicyRtBody := []byte("trace-marker / " + seedPolicyRtInput)
	seedPolicyRtGot, seedPolicyRtEvent, seedPolicyRtOK := seedPolicyRtGW.policyPreUpstream(httptest.NewRecorder(), seedPolicyRtReq, "chat", "m", "openai", seedPolicyRtBody)
	require.True(t, seedPolicyRtOK)
	require.Equal(t, seedPolicyRtBody, seedPolicyRtGot)
	seedPolicyRtDecisions := parseDecisions(t, seedPolicyRtEvent)
	require.Len(t, seedPolicyRtDecisions, 1)
	seedPolicyRtCheckClipping(t, seedPolicyRtDecisions[0], seedPolicyRtCount)
	seedPolicyRtEnv, seedPolicyRtTracked := traceStampPeekEnvelope(seedPolicyRtID)
	require.True(t, seedPolicyRtTracked)
	require.Equal(t, "partial", seedPolicyRtEnv.Completeness)
	require.Equal(t, []string{"truncated:policy_steps", "truncated:policy_findings"}, seedPolicyRtEnv.Reasons)
	traceStampClaim(seedPolicyRtID)
}

func seedPolicyRtCheckClipping(t *testing.T, seedPolicyRtDec policyDecision, seedPolicyRtTotal int) {
	t.Helper()
	require.Equal(t, "partial", seedPolicyRtDec.TraceCompleteness)
	require.Equal(t, "flag", seedPolicyRtDec.AppliedAction)
	require.True(t, seedPolicyRtDec.StepsTruncated)
	require.True(t, seedPolicyRtDec.FindingsTruncated)
	require.Equal(t, seedPolicyRtTotal, seedPolicyRtDec.StepsTotal)
	require.Equal(t, seedPolicyRtTotal, seedPolicyRtDec.FindingsTotal)
	require.Len(t, seedPolicyRtDec.Steps, 64)
	require.Len(t, seedPolicyRtDec.Findings, 64)
	require.Equal(t, "observation-63", seedPolicyRtDec.Steps[63].Step)
	require.Equal(t, "observation-63", seedPolicyRtDec.Findings[63].Step)
}

func seedPolicyRtEmptyTrace(t *testing.T, _ string) {
	t.Helper()
	seedPolicyRtSteps, seedPolicyRtTotal, seedPolicyRtClipped := decisionStepsFromTrace(nil)
	require.Nil(t, seedPolicyRtSteps)
	require.Zero(t, seedPolicyRtTotal)
	require.False(t, seedPolicyRtClipped)
}

func seedPolicyRtLongTraceField(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtPrefix := strings.Repeat("x", 512)
	seedPolicyRtSteps, seedPolicyRtTotal, seedPolicyRtClipped := decisionStepsFromTrace([]pipeline.StepTrace{{
		Step: "judge", Outcome: pipeline.StepRan, Duration: 3 * time.Millisecond,
		Error: seedPolicyRtPrefix + "/" + seedPolicyRtInput,
	}})
	require.Equal(t, 1, seedPolicyRtTotal)
	require.False(t, seedPolicyRtClipped)
	require.Equal(t, []policyStepTrace{{Step: "judge", Outcome: "ran", Duration: 3, Error: seedPolicyRtPrefix}}, seedPolicyRtSteps)
}

func seedPolicyRtMergeEvents(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtName := "post-" + hex.EncodeToString([]byte(seedPolicyRtInput))
	seedPolicyRtBase := `[{"policy_id":"before","verdict":"allow","hook":"pre_upstream"}]`
	seedPolicyRtPost := fmt.Sprintf(`[{"policy_id":%q,"verdict":"mask","hook":"post_upstream"}]`, seedPolicyRtName)
	seedPolicyRtCtx := withPolicyEvent(t.Context(), appendPolicyEvents(seedPolicyRtBase, seedPolicyRtPost))
	require.Equal(t, []policyDecision{
		{PolicyID: "before", Verdict: "allow", Hook: "pre_upstream"},
		{PolicyID: seedPolicyRtName, Verdict: "mask", Hook: "post_upstream"},
	}, parseDecisions(t, policyEventFrom(seedPolicyRtCtx)))
}

func seedPolicyRtReplaceMalformedBase(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtPost := fmt.Sprintf(`[{"policy_id":"post-%s","verdict":"flag"}]`, hex.EncodeToString([]byte(seedPolicyRtInput)))
	requireSameBytes(t, seedPolicyRtPost, appendPolicyEvents(`{"not":"an array"}`, seedPolicyRtPost))
}

func seedPolicyRtKeepBaseWithoutPost(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtBase := fmt.Sprintf(`[{"policy_id":"only-%s","verdict":"allow"}]`, hex.EncodeToString([]byte(seedPolicyRtInput)))
	requireSameBytes(t, seedPolicyRtBase, appendPolicyEvents(seedPolicyRtBase, ""))
}

func seedPolicyRtKeepBaseWithMalformedPost(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtBase := fmt.Sprintf(`[{"policy_id":"retained-%s","verdict":"allow"}]`, hex.EncodeToString([]byte(seedPolicyRtInput)))
	requireSameBytes(t, seedPolicyRtBase, appendPolicyEvents(seedPolicyRtBase, `[42]`))
}

func seedPolicyRtAbsentEvent(t *testing.T, _ string) {
	t.Helper()
	require.Empty(t, policyEventFrom(t.Context()))
}

func seedPolicyRtAbsentJudgeRequest(t *testing.T, _ string) {
	t.Helper()
	require.False(t, hasJudgeHeader(nil))
}

func seedPolicyRtJudgeModelResolved(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtRef := "alias-" + seedPolicyRtInput
	const seedPolicyRtURL = "https://judge.example/v1"
	seedPolicyRtGW := &gateway{res: fam01SelectiveResolver{known: map[string]resolver.ModelInfo{
		seedPolicyRtRef: {ModelName: "canonical", Provider: "openai", UpstreamURL: seedPolicyRtURL, UpstreamTimeout: 3 * time.Second},
	}}}
	seedPolicyRtKeys := &stubOrgKeys{keys: map[string]string{seedPolicyRtOrg + "|openai|" + seedPolicyRtURL: "fixture"}}
	seedPolicyRtGW.orgCreds = seedPolicyRtKeys
	seedPolicyRtGW.orgCredsProbe = newOrgCredsProbe(seedPolicyRtKeys, nil, time.Minute, testLogger())
	seedPolicyRtTarget, seedPolicyRtErr := (gatewayJudgeModels{gw: seedPolicyRtGW}).ResolveJudgeModel(t.Context(), seedPolicyRtRef)
	require.NoError(t, seedPolicyRtErr)
	require.Equal(t, llmjudge.Target{Model: "canonical", Provider: "openai", UpstreamURL: seedPolicyRtURL, Timeout: 3 * time.Second}, seedPolicyRtTarget)
	seedPolicyRtCredential, seedPolicyRtErr := (gatewayJudgeKeys{gw: seedPolicyRtGW}).ResolveJudgeKey(t.Context(), seedPolicyRtOrg, seedPolicyRtTarget)
	require.NoError(t, seedPolicyRtErr)
	require.Equal(t, "fixture", seedPolicyRtCredential)
}

func seedPolicyRtJudgeModelUnavailable(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtRef := "alias-" + seedPolicyRtInput
	seedPolicyRtModels := gatewayJudgeModels{gw: &gateway{res: fam01ErrResolver{}}}
	seedPolicyRtTarget, seedPolicyRtErr := seedPolicyRtModels.ResolveJudgeModel(t.Context(), seedPolicyRtRef)
	require.ErrorContains(t, seedPolicyRtErr, fmt.Sprintf("judge model %q: registry unavailable", seedPolicyRtRef))
	require.Equal(t, llmjudge.Target{}, seedPolicyRtTarget)
}

func seedPolicyRtJudgeModelUnknown(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtRef := "unknown-" + seedPolicyRtInput
	seedPolicyRtModels := gatewayJudgeModels{gw: &gateway{res: fam01SelectiveResolver{}}}
	seedPolicyRtTarget, seedPolicyRtErr := seedPolicyRtModels.ResolveJudgeModel(t.Context(), seedPolicyRtRef)
	require.EqualError(t, seedPolicyRtErr, fmt.Sprintf("judge model %q: unknown", seedPolicyRtRef))
	require.Equal(t, llmjudge.Target{}, seedPolicyRtTarget)
}

func seedPolicyRtReplayNoRuntime(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), seedPolicyRtOrg)
	seedPolicyRtDoc := []byte(seedPolicyRtInput)
	seedPolicyRtGot, seedPolicyRtEvent, seedPolicyRtDenied := (&gateway{}).policyReplayStreamCheck(seedPolicyRtReq, "chat", "m", "openai", seedPolicyRtDoc)
	require.Equal(t, seedPolicyRtDoc, seedPolicyRtGot)
	require.Empty(t, seedPolicyRtEvent)
	require.False(t, seedPolicyRtDenied)
}

func seedPolicyRtReplayNoOrg(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStore := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	seedPolicyRtGW := testHookGateway(newTestRuntime(t, seedPolicyRtStore, nil, PolicyModeEnforce))
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), "")
	seedPolicyRtDoc := []byte(seedPolicyRtInput)
	seedPolicyRtGot, seedPolicyRtEvent, seedPolicyRtDenied := seedPolicyRtGW.policyReplayStreamCheck(seedPolicyRtReq, "chat", "m", "openai", seedPolicyRtDoc)
	require.Equal(t, seedPolicyRtDoc, seedPolicyRtGot)
	require.Empty(t, seedPolicyRtEvent)
	require.False(t, seedPolicyRtDenied)
	require.Zero(t, seedPolicyRtStore.listCalls.Load())
}

func seedPolicyRtPostNoRuntime(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), seedPolicyRtOrg)
	seedPolicyRtDoc := []byte(seedPolicyRtInput)
	seedPolicyRtGot, seedPolicyRtEvent, seedPolicyRtDenied := (&gateway{}).policyPostUpstream(seedPolicyRtReq, "chat", "m", "openai", seedPolicyRtDoc)
	require.Equal(t, seedPolicyRtDoc, seedPolicyRtGot)
	require.Empty(t, seedPolicyRtEvent)
	require.False(t, seedPolicyRtDenied)
}

func seedPolicyRtPostNoOrg(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStore := &countedPolicyStore{fakePolicyStore: newFakePolicyStore()}
	seedPolicyRtGW := testHookGateway(newTestRuntime(t, seedPolicyRtStore, nil, PolicyModeEnforce))
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), "")
	seedPolicyRtDoc := []byte(seedPolicyRtInput)
	seedPolicyRtGot, seedPolicyRtEvent, seedPolicyRtDenied := seedPolicyRtGW.policyPostUpstream(seedPolicyRtReq, "chat", "m", "openai", seedPolicyRtDoc)
	require.Equal(t, seedPolicyRtDoc, seedPolicyRtGot)
	require.Empty(t, seedPolicyRtEvent)
	require.False(t, seedPolicyRtDenied)
	require.Zero(t, seedPolicyRtStore.listCalls.Load())
}

func seedPolicyRtReplayGateway(t *testing.T, seedPolicyRtRT *PolicyRuntime, seedPolicyRtDoc string) (*gateway, *rt02Upstream) {
	t.Helper()
	seedPolicyRtUp := newRT02Upstream(t)
	seedPolicyRtGW := rt02ChatGateway(t, seedPolicyRtUp, nil)
	seedPolicyRtGW.cfg.CacheStreamEnabled = true
	seedPolicyRtGW.policyRuntime = seedPolicyRtRT
	seedPolicyRtGW.cache = &rt02Cache{hit: &cache.CacheHit{Data: []byte(seedPolicyRtDoc), SourceType: "exact", Similarity: 1}}
	return seedPolicyRtGW, seedPolicyRtUp
}

func seedPolicyRtReplayRequest(seedPolicyRtInput string) string {
	return `{"model":"m","stream":true,"messages":[{"role":"user","content":"replay-` + hex.EncodeToString([]byte(seedPolicyRtInput)) + `"}]}`
}

func seedPolicyRtReplayTightened(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStore := newFakePolicyStore()
	seedPolicyRtVersions := &fakeOrgPolicyVersions{versions: map[string]int64{"org-a": 1}}
	seedPolicyRtRT := newTestRuntime(t, seedPolicyRtStore, seedPolicyRtVersions, PolicyModeEnforce)
	seedPolicyRtGW, seedPolicyRtUp := seedPolicyRtReplayGateway(t, seedPolicyRtRT, n03p02StreamDoc)
	seedPolicyRtReq := seedPolicyRtReplayRequest(seedPolicyRtInput)
	seedPolicyRtFirst := rt02Post(t, seedPolicyRtGW, seedPolicyRtReq, nil)
	require.Equal(t, http.StatusOK, seedPolicyRtFirst.Code)
	require.Contains(t, seedPolicyRtFirst.Body.String(), "forbidden-token")
	seedPolicyRtStore.add("org-a", adminstore.PolicyPipeline{ID: "late-final", Enabled: true, CurrentVersion: 1},
		map[int]string{1: n03p02StreamYAML("stream_final", r011DenyWordStep("forbidden-token"))}, []adminstore.PolicyAttachment{chatAttachment(1)})
	seedPolicyRtVersions.bump("org-a")
	seedPolicyRtAfter := rt02Post(t, seedPolicyRtGW, seedPolicyRtReq, nil)
	seedPolicyRtVerifyReplayDeny(t, seedPolicyRtAfter, seedPolicyRtUp)
}

func seedPolicyRtReplayPrefixDeny(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	_, seedPolicyRtRT := r011Runtime(t, &fakePolicyVersions{}, n03p02StreamYAML("stream_prefix", r011DenyWordStep("forbidden-token")))
	seedPolicyRtGW, seedPolicyRtUp := seedPolicyRtReplayGateway(t, seedPolicyRtRT, n03p02StreamDoc)
	seedPolicyRtRec := rt02Post(t, seedPolicyRtGW, seedPolicyRtReplayRequest(seedPolicyRtInput), nil)
	seedPolicyRtVerifyReplayDeny(t, seedPolicyRtRec, seedPolicyRtUp)
}

func seedPolicyRtVerifyReplayDeny(t *testing.T, seedPolicyRtRec *httptest.ResponseRecorder, seedPolicyRtUp *rt02Upstream) {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, seedPolicyRtRec.Code)
	require.Equal(t, "content_policy_violation", hookReplayErrorCode(t, seedPolicyRtRec.Body.String()))
	require.NotContains(t, seedPolicyRtRec.Body.String(), "forbidden-token")
	require.NotContains(t, seedPolicyRtRec.Body.String(), "data:")
	require.Zero(t, seedPolicyRtUp.totalCalls())
}

func seedPolicyRtReplayMask(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	_, seedPolicyRtRT := r011Runtime(t, &fakePolicyVersions{}, n03p02StreamYAML("stream_prefix", r011RedactStep("badge", "cached-badge-[0-9]+")))
	seedPolicyRtGW, seedPolicyRtUp := seedPolicyRtReplayGateway(t, seedPolicyRtRT, r011RedactableDoc)
	seedPolicyRtRec := rt02Post(t, seedPolicyRtGW, seedPolicyRtReplayRequest(seedPolicyRtInput), nil)
	require.Equal(t, http.StatusOK, seedPolicyRtRec.Code)
	require.Equal(t, "EXACT", seedPolicyRtRec.Header().Get("X-Cache"))
	require.Equal(t, "text/event-stream", seedPolicyRtRec.Header().Get("Content-Type"))
	require.Contains(t, seedPolicyRtRec.Body.String(), "id [REDACTED:badge:1] issued")
	require.NotContains(t, seedPolicyRtRec.Body.String(), "cached-badge-777")
	require.True(t, strings.HasSuffix(seedPolicyRtRec.Body.String(), "data: [DONE]\n\n"))
	require.Zero(t, seedPolicyRtUp.totalCalls())
}

func seedPolicyRtReplayContentless(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtStore := newFakePolicyStore()
	seedPolicyRtAdd(seedPolicyRtStore, "prefix", n03p02StreamYAML("stream_prefix", r011DenyWordStep("forbidden-token")), chatAttachment(1))
	seedPolicyRtAdd(seedPolicyRtStore, "final", n03p02StreamYAML("stream_final", r011DenyWordStep("forbidden-token")), chatAttachment(1))
	seedPolicyRtGW := testHookGateway(newTestRuntime(t, seedPolicyRtStore, nil, PolicyModeEnforce))
	seedPolicyRtReq := seedPolicyRtRequest(t.Context(), seedPolicyRtOrg)
	seedPolicyRtDoc := []byte(`{"choices":[],"extension":"forbidden-token / ` + hex.EncodeToString([]byte(seedPolicyRtInput)) + `"}`)
	seedPolicyRtGot, seedPolicyRtEvent, seedPolicyRtDenied := seedPolicyRtGW.policyReplayStreamCheck(seedPolicyRtReq, "chat", "m", "openai", seedPolicyRtDoc)
	require.True(t, seedPolicyRtDenied)
	require.Equal(t, seedPolicyRtDoc, seedPolicyRtGot)
	seedPolicyRtDecisions := parseDecisions(t, seedPolicyRtEvent)
	require.Len(t, seedPolicyRtDecisions, 1)
	require.Equal(t, "final", seedPolicyRtDecisions[0].PolicyID)
	require.Equal(t, "stream_final", seedPolicyRtDecisions[0].Hook)
	require.Equal(t, "deny", seedPolicyRtDecisions[0].AppliedAction)
}

func seedPolicyRtSpliceBadDocument(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtUnspliced(t, `["an array"]`, seedPolicyRtInput)
}

func seedPolicyRtSpliceMissingChoices(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtUnspliced(t, `{"other":[]}`, seedPolicyRtInput)
}

func seedPolicyRtSpliceBadChoices(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtUnspliced(t, `{"choices":{"message":{"content":"original"}}}`, seedPolicyRtInput)
}

func seedPolicyRtSpliceBadMessage(t *testing.T, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtUnspliced(t, `{"choices":[{"message":[]}],"id":"cached"}`, seedPolicyRtInput)
}

func seedPolicyRtUnspliced(t *testing.T, seedPolicyRtDoc, seedPolicyRtInput string) {
	t.Helper()
	seedPolicyRtGot, seedPolicyRtOK := spliceReplayContent([]byte(seedPolicyRtDoc), "replacement-"+seedPolicyRtInput)
	require.False(t, seedPolicyRtOK)
	requireSameBytes(t, seedPolicyRtDoc, string(seedPolicyRtGot))
}
