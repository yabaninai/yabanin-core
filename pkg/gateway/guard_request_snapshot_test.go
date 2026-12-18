package cli

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/pipeline"
)

const guardProbePolicy = `
apiVersion: ypp/v1
kind: Policy
name: request-probe
mode: enforce
hooks: [pre_upstream, post_upstream, stream_prefix, stream_final]
steps:
  - id: snapshot
    detector: test/guard-snapshot
`

type guardProbe struct {
	pipeline.DetectorBase
	mu       sync.Mutex
	want     *guardhooks.Hook
	activate func(context.Context) error
	seen     []pipeline.PayloadKind
}

func (*guardProbe) Name() string { return "test/guard-snapshot" }

func (p *guardProbe) Run(ctx context.Context, _ *pipeline.Pipeline, in *pipeline.Payload, _ *pipeline.Result) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	hook, bound := guardhooks.RequestHook(ctx)
	if !bound || hook != p.want {
		return errors.New("policy observed a different guard snapshot")
	}
	p.seen = append(p.seen, in.Kind)
	if in.Kind == pipeline.KindRequest && p.activate != nil {
		activate := p.activate
		p.activate = nil
		return activate(ctx)
	}
	return nil
}

func (p *guardProbe) check(t *testing.T, kinds ...pipeline.PayloadKind) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	require.Equal(t, kinds, p.seen)
	p.seen = nil
}

func installGuardProbe(t *testing.T, gw *gateway, probe *guardProbe) {
	t.Helper()
	gw.policyRuntime = streamPolicyGateway(t, PolicyModeEnforce, guardProbePolicy).policyRuntime
	require.NoError(t, gw.policyRuntime.engine.Steps().Register(probe.Name(), func(map[string]any) (pipeline.Step, error) {
		return probe, nil
	}))
}

func TestGuardRequestSnapshotStreamRetryAndRollback(t *testing.T) {
	root := t.TempDir()
	writeVersionedPack(t, root, "old", "1", "PREVIOUS_MARKER")
	writeVersionedPack(t, root, "next", "2", "NEXT_MARKER")
	life, err := reconcileForTest(t, &scriptedGuardStore{}, root, "old")
	require.NoError(t, err)
	_, err = life.StageSources(testPackSources(t, root, "next"))
	require.NoError(t, err)

	var attempts atomic.Int32
	up := newRT03Upstream(t, func(rt03Call) rt03Response {
		if attempts.Add(1) == 1 {
			return rt03Down()
		}
		return rt03Response{ContentType: "text/event-stream", Body: seedStreamFrame("delivered") + seedStreamDone}
	})
	gw := goldenChatGateway(t, up.srv.URL)
	gw.retryPolicy = seedStreamRetryPolicy()
	gw.guardLifecycle = life
	probe := &guardProbe{want: life.ActiveHook(), activate: life.Activate}
	installGuardProbe(t, gw, probe)
	headers := map[string]string{"X-Org-Id": testOrg, "X-Yabanin-Guard-Pack": "old@1"}
	body := string(streamBody(t, "gpt-4o", "NEXT_MARKER"))

	first := rt02Post(t, gw, body, headers)
	require.Equal(t, http.StatusOK, first.Code)
	require.Contains(t, first.Body.String(), "delivered")
	require.Contains(t, first.Body.String(), "data: [DONE]")
	require.Equal(t, 2, up.totalCalls())
	probe.check(t, pipeline.KindRequest, pipeline.KindStreamPrefix, pipeline.KindStreamFinal)

	fresh := rt02Post(t, gw, body, headers)
	require.Equal(t, http.StatusBadRequest, fresh.Code)
	require.Contains(t, fresh.Body.String(), "guard_denied")
	require.Equal(t, 2, up.totalCalls())
	probe.check(t)

	require.NoError(t, life.Rollback(t.Context()))
	restored := rt02Post(t, gw, body, headers)
	require.Equal(t, http.StatusOK, restored.Code)
	require.Contains(t, restored.Body.String(), "delivered")
	require.Equal(t, 3, up.totalCalls())
	probe.check(t, pipeline.KindRequest, pipeline.KindStreamPrefix, pipeline.KindStreamFinal)
}

func TestGuardRequestSnapshotNilSurvivesActivation(t *testing.T) {
	up := newRT03Upstream(t, nil)
	gw := goldenChatGateway(t, up.srv.URL)
	root := t.TempDir()
	writeVersionedPack(t, root, "next", "1", "golden-chat")
	life, err := reconcileForTest(t, &scriptedGuardStore{}, root, "next")
	require.NoError(t, err)
	gw.guardWatch = &guardPackWatcher{}
	probe := &guardProbe{activate: func(context.Context) error {
		gw.guardWatch.hook.Store(life.ActiveHook())
		return nil
	}}
	installGuardProbe(t, gw, probe)
	headers := map[string]string{"X-Org-Id": testOrg}
	first := rt02Post(t, gw, goldenChatBody, headers)
	require.Equal(t, http.StatusOK, first.Code)
	require.Contains(t, first.Body.String(), "ok-from-gpt-4o")
	probe.check(t, pipeline.KindRequest, pipeline.KindResponse)

	fresh := rt02Post(t, gw, goldenChatBody, headers)
	require.Equal(t, http.StatusBadRequest, fresh.Code)
	require.Equal(t, 1, up.totalCalls())
	probe.check(t)
}

func TestGuardRequestSnapshotDirectPolicyAndReplay(t *testing.T) {
	gw := &gateway{gatewayCore: gatewayCore{log: testLogger()}, guardHooks: guardhooks.New(guardhooks.ModeDeny)}
	probe := &guardProbe{want: gw.guardHooks}
	installGuardProbe(t, gw, probe)
	w, req := policyRequest(goldenChatBody)
	_, _, ok := gw.policyPreUpstream(w, req, "chat", "gpt-4o", "openai", []byte(goldenChatBody))
	require.True(t, ok)
	gw.guardHooks = guardhooks.New(guardhooks.ModeLog)
	reply, _, denied := gw.policyPostUpstream(req, "chat", "gpt-4o", "openai", []byte(rt02CachedDoc))
	require.False(t, denied)
	_, _, denied = gw.policyReplayStreamCheck(req, "chat", "gpt-4o", "openai", reply)
	require.False(t, denied)
	probe.check(t, pipeline.KindRequest, pipeline.KindResponse, pipeline.KindStreamPrefix, pipeline.KindStreamFinal)
}
