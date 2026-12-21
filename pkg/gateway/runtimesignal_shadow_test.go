package cli

// The shadow signal store has no request-path integration. These tests drive
// the real chat pipeline (retry, fallback hop, terminal accounting) while a
// test-side producer maps what the gateway already observed to runtime signals.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/attemptmeta"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/requestid"
	"github.com/reireirei/yabanin/pkg/retry"
	fallbackrouter "github.com/reireirei/yabanin/pkg/router"
	signal "github.com/reireirei/yabanin/pkg/runtimesignal"
)

const runtimeSignalRequest = "rt-signal-req-1"

var runtimeSignalEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// runtimeSignalUpstream is the controlled recipient: the primary model always
// answers 503 and every other model streams the fixture.
type runtimeSignalUpstream struct {
	mu     sync.Mutex
	routed []string
	srv    *httptest.Server
}

func newRuntimeSignalUpstream(t *testing.T) *runtimeSignalUpstream {
	t.Helper()
	u := &runtimeSignalUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var probe struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &probe)
		u.mu.Lock()
		u.routed = append(u.routed, probe.Model)
		u.mu.Unlock()
		if probe.Model == n03p1t08Model {
			http.Error(w, "transient", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, n03p1t08FullStream())
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *runtimeSignalUpstream) reset() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.routed = nil
}

func (u *runtimeSignalUpstream) requests() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.routed...)
}

// runtimeSignalBudget records every budget check and always allows the request.
type runtimeSignalBudget struct {
	mu     sync.Mutex
	checks []string
}

func (b *runtimeSignalBudget) CheckBudget(_ context.Context, teamID string) error {
	return b.record("team:" + teamID)
}

func (b *runtimeSignalBudget) CheckAgentBudget(_ context.Context, agentID string) error {
	return b.record("agent:" + agentID)
}

func (b *runtimeSignalBudget) record(check string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.checks = append(b.checks, check)
	return nil
}

func (b *runtimeSignalBudget) recorded() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.checks...)
}

// runtimeSignalProducer is the test-side shadow producer. One client retry of
// a logical request is one agent-loop step; the attempt capture of each
// terminal event supplies the dispatches the concentration detector counts.
type runtimeSignalProducer struct {
	stores []*signal.Store
	// proposal is a finding the producer asserts for every request besides the detectors' own.
	proposal   signal.Finding
	now        time.Time
	dispatches []signal.DispatchEvent
	episodes   map[string][]signal.LoopStep
	// outcomes holds, per store, the outcome of every finding in submission order.
	outcomes [][]signal.Outcome
}

func (p *runtimeSignalProducer) clock() time.Time { return p.now }

func (p *runtimeSignalProducer) reset() {
	p.now, p.dispatches, p.episodes, p.outcomes = runtimeSignalEpoch, nil, map[string][]signal.LoopStep{}, make([][]signal.Outcome, len(p.stores))
}

func (p *runtimeSignalProducer) collect(ev *eventpub.Event) {
	p.now = p.now.Add(time.Second)
	outcome := signal.StepFailed
	if ev.EventType == "request.completed" {
		outcome = signal.StepSucceeded
	}
	p.episodes[ev.RequestID] = append(p.episodes[ev.RequestID], signal.LoopStep{Identity: ev.ModelRequested, At: p.now, Outcome: outcome})
	for _, rec := range ev.AttemptCapture.Records {
		if rec.Outcome != "executed" {
			continue
		}
		p.dispatches = append(p.dispatches, signal.DispatchEvent{
			Sequence: uint64(len(p.dispatches) + 1),
			Label:    signal.DispatchLabel{Provider: rec.Provider, Model: rec.ModelRequested},
		})
	}
}

// detectorFindings evaluates both detectors over the producer's record of the traffic so far.
func (p *runtimeSignalProducer) detectorFindings(t *testing.T, key string) []signal.Finding {
	t.Helper()
	loop, err := signal.DetectAgentLoop(signal.LoopConfig{Threshold: 2, Window: time.Minute}, signal.LoopStream{
		Metadata: signal.Metadata{ReplicaID: "shadow-test", RequestKey: key, ObservedAt: p.now}, Steps: p.episodes[key],
	})
	require.NoError(t, err)
	concentration, err := signal.NewProviderConcentrationDetector(signal.ProviderConcentrationConfig{
		WindowSize: 16, MinSamples: 2, MinShare: 0.5, GroupByModel: true,
	})
	require.NoError(t, err)
	evidence, abstention := concentration.Detect(signal.ProviderConcentrationInput{Dispatches: p.dispatches})
	require.Empty(t, abstention, "the captured dispatches are contiguous and above the minimum sample count")
	findings := append([]signal.Finding(nil), loop.Event.Findings...)
	if evidence != nil {
		findings = append(findings, evidence.Finding)
	}
	return findings
}

// observe feeds every replica store with the findings the completed request produced.
func (p *runtimeSignalProducer) observe(t *testing.T, ev *eventpub.Event) {
	t.Helper()
	p.collect(ev)
	e := signal.Event{Metadata: signal.Metadata{
		RequestKey: ev.RequestID, ObservedAt: p.now, Scope: signal.Scope{OrgID: ev.OrgID},
	}}
	e.Findings = p.detectorFindings(t, ev.RequestID)
	if p.proposal != (signal.Finding{}) {
		e.Findings = append(e.Findings, p.proposal)
	}
	for i, s := range p.stores {
		e.ReplicaID = s.ReplicaID()
		p.outcomes[i] = append(p.outcomes[i], runtimeSignalSubmit(t, s, e)...)
	}
}

func runtimeSignalSubmit(t *testing.T, s *signal.Store, e signal.Event) []signal.Outcome {
	t.Helper()
	entries, err := signal.Step(e)
	require.NoError(t, err)
	var outcomes []signal.Outcome
	for _, entry := range entries {
		outcome, err := s.Append(entry)
		require.NoError(t, err, "a full or emitting store never refuses a submission")
		outcomes = append(outcomes, outcome)
	}
	return outcomes
}

func runtimeSignalStore(t *testing.T, clock func() time.Time, capacity int) *signal.Store {
	t.Helper()
	s, err := signal.NewStore(signal.Config{Capacity: capacity, PerKindCapacity: capacity, TTL: time.Hour, Clock: clock})
	require.NoError(t, err)
	return s
}

// runtimeSignalRun is everything the client, the recipient, the access and
// budget gates, the durable accounting and the event stream observed.
type runtimeSignalRun struct {
	responses  []string
	routed     []string
	access     [][]string
	budgets    []string
	accounting string
	events     string
}

// runtimeSignalRetries sends one logical request three times through a primary
// that always fails and a fallback hop that streams the fixture.
func runtimeSignalRetries(t *testing.T, up *runtimeSignalUpstream, p *runtimeSignalProducer) runtimeSignalRun {
	t.Helper()
	gw := streamTestGateway(up.srv.URL)
	gw.retryPolicy = retry.Policy{MaxAttempts: 2, BaseDelay: time.Nanosecond, MaxDelay: time.Nanosecond}
	gw.res = stubModelResolver{
		n03p1t08Model: {ModelName: n03p1t08Model, Provider: "openai", UpstreamURL: up.srv.URL, Enabled: true, FailoverModels: []string{"fallback"}},
		"fallback":    {ModelName: "fallback", Provider: "openai", UpstreamURL: up.srv.URL, Enabled: true},
	}
	gw.fallback = fallbackrouter.NewFallbackExecutor(gw.res, 3, nil)
	access, budget := &rt02Access{}, &runtimeSignalBudget{}
	gw.wl, gw.budgetEnforcer = access, budget
	accounting := &fakeInvocationStore{}
	gw.invocations = accounting
	up.reset()
	p.reset()
	cap := captureAll(t)

	var run runtimeSignalRun
	for range 3 {
		run.responses = append(run.responses, runtimeSignalPost(t, gw))
		cap.waitFor(t, len(run.responses))
		p.observe(t, cap.all()[len(run.responses)-1])
	}
	keys, teams, models := access.seen()
	run.access = [][]string{keys, teams, models}
	run.budgets, run.routed = budget.recorded(), up.requests()
	run.accounting = runtimeSignalAccounting(t, accounting)
	run.events = runtimeSignalEvents(t, cap.all())
	return run
}

// runtimeSignalPost returns the client's response exactly as it goes on the wire.
func runtimeSignalPost(t *testing.T, gw *gateway) string {
	t.Helper()
	ctx := requestid.NewContext(context.Background(), runtimeSignalRequest)
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(n03p1t08ChatBody()))
	r.Header.Set("Content-Type", "application/json")
	goldenIdentity(r)
	rec := httptest.NewRecorder()
	gw.chatCompletions(rec, r)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var wire bytes.Buffer
	require.NoError(t, rec.Result().Write(&wire))
	return wire.String()
}

// runtimeSignalAccounting canonicalizes the durable seam. Only the gateway's
// own per-request identity and wall-clock readings are masked.
func runtimeSignalAccounting(t *testing.T, store *fakeInvocationStore) string {
	t.Helper()
	require.Len(t, store.admitted, 3)
	require.Len(t, store.facts, 3)
	require.Empty(t, store.voided)
	seen := map[string]bool{}
	for i, rec := range store.facts {
		require.Equal(t, store.admitted[i].InvocationID, rec.InvocationID, "each client retry is its own admitted invocation")
		require.False(t, seen[rec.InvocationID], "invocation identities must not repeat across retries")
		seen[rec.InvocationID] = true
		store.admitted[i].InvocationID, store.facts[i] = "invocation", maskTerminalFact(t, rec)
	}
	b, err := json.Marshal(struct {
		Admitted []admissionRecord     `json:"admitted"`
		Facts    []terminalFactsRecord `json:"facts"`
	}{store.admitted, store.facts})
	require.NoError(t, err)
	return string(b)
}

func maskTerminalFact(t *testing.T, rec terminalFactsRecord) terminalFactsRecord {
	t.Helper()
	rec.InvocationID, rec.Fields = "invocation", maps.Clone(rec.Fields)
	for _, clock := range []string{"ts", "duration_ms", "first_token_ms", "invocation_id"} {
		require.NotEmpty(t, rec.Fields[clock], clock)
		rec.Fields[clock] = "per-request"
	}
	capture, err := attemptmeta.Decode(rec.Fields[attemptmeta.Field])
	require.NoError(t, err)
	for i := range capture.Records {
		capture.Records[i].StartMS, capture.Records[i].FirstByteMS, capture.Records[i].EndMS = nil, nil, nil
	}
	rec.Fields[attemptmeta.Field] = capture.Encode()
	return rec
}

// runtimeSignalEvents canonicalizes the published events with the same masks
// the golden harness applies to clock-derived and identity fields.
func runtimeSignalEvents(t *testing.T, events []*eventpub.Event) string {
	t.Helper()
	normalized := make([]eventpub.Event, 0, len(events))
	for _, ev := range events {
		if ev.AttemptCapture != nil {
			_, _, err := ev.AttemptCapture.Shape()
			require.NoError(t, err)
		}
		copy := *ev
		copy.TS, copy.InvocationID, copy.DurationMs, copy.FirstTokenMs, copy.AttemptCapture = 0, "", 0, 0, nil
		normalized = append(normalized, copy)
	}
	b, err := json.Marshal(normalized)
	require.NoError(t, err)
	return string(b)
}

func TestRuntimeSignalCapacityOverflowLeavesRequestUnchanged(t *testing.T) {
	up := newRuntimeSignalUpstream(t)
	control := runtimeSignalRetries(t, up, &runtimeSignalProducer{})

	shadow := &runtimeSignalProducer{now: runtimeSignalEpoch}
	full := runtimeSignalStore(t, shadow.clock, 1)
	occupant, err := full.Append(signal.Signal{Metadata: signal.Metadata{
		ReplicaID: full.ReplicaID(), RequestKey: "occupant", ObservedAt: runtimeSignalEpoch,
	}, Finding: signal.Finding{Kind: signal.KindAgentLoop, Action: signal.ActionFlag}})
	require.NoError(t, err)
	require.Equal(t, signal.Recorded, occupant)
	shadow.stores = []*signal.Store{full}

	run := runtimeSignalRetries(t, up, shadow)

	require.Equal(t, control, run, "a full store must not alter routing, status, headers, budgets or accounting")
	dropped := signal.DroppedReplicaFull
	require.Equal(t, [][]signal.Outcome{{dropped, dropped, dropped, dropped, dropped}}, shadow.outcomes)
	snap := full.Snapshot()
	require.Equal(t, signal.Coverage{Stored: 1, Dropped: 5, Insertions: 1, LastDropAt: runtimeSignalEpoch.Add(3 * time.Second)}, snap.Coverage)
	require.Equal(t, signal.Partial, snap.Coverage.State())
	require.Len(t, snap.Observations, 1)
	require.Equal(t, "occupant", snap.Observations[0].RequestKey, "overflow never evicts a live observation")
}

func TestRuntimeSignalDetectorsEmitWithoutEnforcement(t *testing.T) {
	up := newRuntimeSignalUpstream(t)
	control := runtimeSignalRetries(t, up, &runtimeSignalProducer{})

	shadow := &runtimeSignalProducer{now: runtimeSignalEpoch, proposal: signal.Finding{Kind: signal.KindRetryPressure, Action: signal.ActionDeny}}
	shadow.stores = []*signal.Store{runtimeSignalStore(t, shadow.clock, 16)}
	run := runtimeSignalRetries(t, up, shadow)

	require.Equal(t, control, run, "emitting detectors and a retained deny must not alter the request")
	recorded, duplicate := signal.Recorded, signal.Duplicate
	// Per retry: concentration; then loop + concentration; each retry also proposes its finding.
	require.Equal(t, [][]signal.Outcome{{recorded, recorded, recorded, duplicate, duplicate, duplicate, duplicate, duplicate}}, shadow.outcomes)
	snap := shadow.stores[0].Snapshot()
	require.Equal(t, signal.Coverage{Stored: 3, Insertions: 3}, snap.Coverage)
	require.Equal(t, signal.Observed, snap.Coverage.State())
	for kind, want := range map[signal.Kind]signal.Action{
		signal.KindAgentLoop: signal.ActionFlag, signal.KindProviderConcentration: signal.ActionFlag, signal.KindRetryPressure: signal.ActionDeny,
	} {
		entry, ok := snap.Strongest(kind, runtimeSignalRequest)
		require.True(t, ok, "kind %d retained for the request", kind)
		require.Equal(t, want, entry.Action)
	}
	for _, response := range run.responses {
		require.Contains(t, response, n03p1t08FullStream(), "every retry still received the full stream")
	}
}

func TestRuntimeSignalDuplicateRetriesCoalescePerReplica(t *testing.T) {
	up := newRuntimeSignalUpstream(t)
	shadow := &runtimeSignalProducer{now: runtimeSignalEpoch}
	shadow.stores = []*signal.Store{runtimeSignalStore(t, shadow.clock, 16), runtimeSignalStore(t, shadow.clock, 16)}
	runtimeSignalRetries(t, up, shadow)

	// One outcome per finding. Retry 1 records the concentration flag; retry 2
	// records the loop flag and replays the concentration flag; retry 3 replays both.
	want := slices.Concat(
		[]signal.Outcome{signal.Recorded},
		[]signal.Outcome{signal.Recorded, signal.Duplicate},
		[]signal.Outcome{signal.Duplicate, signal.Duplicate},
	)
	for i, s := range shadow.stores {
		require.Equal(t, want, shadow.outcomes[i], "replica %d", i)
		snap := s.Snapshot()
		require.Equal(t, signal.Coverage{Stored: 2, Insertions: 2}, snap.Coverage)
		require.Equal(t, s.ReplicaID(), snap.ReplicaID)
		for _, entry := range snap.Observations {
			require.Equal(t, runtimeSignalRequest, entry.RequestKey)
			require.Equal(t, s.ReplicaID(), entry.ReplicaID)
		}
		loop, ok := snap.Strongest(signal.KindAgentLoop, runtimeSignalRequest)
		require.True(t, ok)
		require.Equal(t, runtimeSignalEpoch.Add(2*time.Second), loop.StoredAt, "retained at the first emitting retry, never refreshed")
		require.Equal(t, signal.LoopEvidence{Reason: signal.LoopThresholdReached, Count: 2, Threshold: 2, Window: time.Minute}, loop.AgentLoop,
			"the third retry's larger peak count did not replace the first retained evidence")
		concentration, ok := snap.Strongest(signal.KindProviderConcentration, runtimeSignalRequest)
		require.True(t, ok)
		require.Equal(t, runtimeSignalEpoch.Add(time.Second), concentration.StoredAt)
	}
}
