package runtimesignal_test

import (
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	signal "github.com/reireirei/yabanin/pkg/runtimesignal"
)

func loopStream(steps ...signal.LoopStep) signal.LoopStream {
	return signal.LoopStream{
		Metadata: sample("replica", "episode", signal.KindAgentLoop, signal.ActionFlag).Metadata,
		Steps:    steps,
	}
}

func loopStep(id string, ms int64) signal.LoopStep {
	return signal.LoopStep{Identity: id, At: epoch.Add(time.Duration(ms) * time.Millisecond), Outcome: signal.StepSucceeded}
}

func TestDetectAgentLoopWindow(t *testing.T) {
	cfg := signal.LoopConfig{Threshold: 3, Window: 10 * time.Millisecond, ReorderWithin: time.Millisecond}
	failure := loopStep("lookup:a", 3)
	failure.Outcome = signal.StepFailed
	canceled := loopStep("lookup:a", 5)
	canceled.Outcome = signal.StepCanceled
	expired := loopStep("lookup:a", 10)
	expired.At = expired.At.Add(time.Nanosecond)
	for _, tc := range []struct {
		name  string
		steps []signal.LoopStep
		count int
	}{
		{"threshold minus one", []signal.LoopStep{loopStep("lookup:a", 0), loopStep("lookup:a", 1)}, 0},
		{"exact threshold", []signal.LoopStep{loopStep("lookup:a", 0), failure, canceled}, 3},
		{"different arguments", []signal.LoopStep{loopStep("lookup:a", 0), loopStep("lookup:b", 1), loopStep("lookup:c", 2)}, 0},
		{"window inclusive", []signal.LoopStep{loopStep("lookup:a", 0), failure, loopStep("lookup:a", 10)}, 3},
		{"window expired", []signal.LoopStep{loopStep("lookup:a", 0), failure, expired}, 0},
		{"interleaved and past peak", []signal.LoopStep{
			loopStep("lookup:a", 0), loopStep("lookup:b", 1), loopStep("lookup:a", 2),
			failure, canceled, loopStep("lookup:b", 40),
		}, 4},
		{"reorder at tolerance", []signal.LoopStep{loopStep("lookup:a", 10), loopStep("lookup:a", 9), loopStep("lookup:a", 20)}, 0},
		{"reorder and equal timestamps", []signal.LoopStep{loopStep("lookup:a", 10), loopStep("lookup:a", 9), loopStep("lookup:a", 10)}, 3},
		{"late step completes earlier window", []signal.LoopStep{loopStep("lookup:a", 0), loopStep("lookup:a", 0), loopStep("lookup:a", 11), loopStep("lookup:a", 10)}, 3},
		{"multiple identities qualify", []signal.LoopStep{
			loopStep("lookup:a", 0), loopStep("lookup:a", 1), loopStep("lookup:a", 2),
			loopStep("lookup:b", 3), loopStep("lookup:b", 4), loopStep("lookup:b", 5), loopStep("lookup:b", 6),
		}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkLoopWindow(t, cfg, tc.steps, tc.count)
		})
	}
}

func checkLoopWindow(t *testing.T, cfg signal.LoopConfig, steps []signal.LoopStep, count int) {
	t.Helper()
	before := slices.Clone(steps)
	stream := loopStream(steps...)
	result, err := signal.DetectAgentLoop(cfg, stream)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(steps, before) {
		t.Fatalf("detector mutated input: got %v, want %v", steps, before)
	}
	if count == 0 {
		if result.Reason != signal.LoopBelowThreshold || len(result.Event.Findings) != 0 {
			t.Fatalf("want completed evaluation without a hit; got %+v", result)
		}
		return
	}
	want := signal.Signal{Metadata: stream.Metadata, Finding: signal.Finding{
		Kind: signal.KindAgentLoop, Action: "flag",
		AgentLoop: signal.LoopEvidence{Reason: signal.LoopThresholdReached, Count: count, Threshold: 3, Window: 10 * time.Millisecond},
	}}
	got, err := signal.Step(result.Event)
	if err != nil || result.Reason != signal.LoopThresholdReached || !reflect.DeepEqual(got, []signal.Signal{want}) {
		t.Fatalf("reason=%v, Step=%+v, %v; want threshold hit %+v", result.Reason, got, err, want)
	}
}

func TestDetectAgentLoopAbstains(t *testing.T) {
	cfg := signal.LoopConfig{Threshold: 2, Window: 10 * time.Millisecond, ReorderWithin: time.Millisecond}
	for _, tc := range []struct {
		name   string
		change func(*signal.LoopStream)
		want   signal.LoopReason
	}{
		{"truncated", func(s *signal.LoopStream) { s.Truncated = true }, signal.LoopTruncated},
		{"over event bound", func(s *signal.LoopStream) { s.Steps = make([]signal.LoopStep, 257) }, signal.LoopTooManySteps},
		{"empty", func(s *signal.LoopStream) { s.Steps = nil }, signal.LoopEmptyStream},
		{"missing request key despite session", func(s *signal.LoopStream) { s.RequestKey = "" }, signal.LoopMissingRequestKey},
		{"missing step identity", func(s *signal.LoopStream) { s.Steps[4].Identity = "" }, signal.LoopInvalidStepIdentity},
		{"nonopaque step identity", func(s *signal.LoopStream) { s.Steps[4].Identity = "a b" }, signal.LoopInvalidStepIdentity},
		{"oversized step identity", func(s *signal.LoopStream) { s.Steps[4].Identity = strings.Repeat("a", 129) }, signal.LoopInvalidStepIdentity},
		{"missing timestamp", func(s *signal.LoopStream) { s.Steps[4].At = time.Time{} }, signal.LoopMissingTimestamp},
		{"unknown outcome", func(s *signal.LoopStream) { s.Steps[4].Outcome = 0 }, signal.LoopUnsupportedOutcome},
		{"outside tolerance from high-water mark", func(s *signal.LoopStream) { s.Steps[4].At = epoch.Add(2 * time.Millisecond) }, signal.LoopOutOfOrder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := loopStream(loopStep("a", 0), loopStep("a", 1), loopStep("a", 4), loopStep("a", 3), loopStep("a", 4))
			tc.change(&stream)
			result, err := signal.DetectAgentLoop(cfg, stream)
			if err != nil || result.Reason != tc.want || len(result.Event.Findings) != 0 {
				t.Fatalf("got %+v, %v; want abstention reason %v without findings", result, err, tc.want)
			}
		})
	}
}

func TestDetectAgentLoopConfig(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cfg   signal.LoopConfig
		field string
	}{
		{"threshold too low", signal.LoopConfig{Threshold: 1, Window: time.Second}, "loop_threshold"},
		{"threshold too high", signal.LoopConfig{Threshold: 257, Window: time.Second}, "loop_threshold"},
		{"window too short", signal.LoopConfig{Threshold: 2, Window: time.Millisecond - 1}, "loop_window"},
		{"window too long", signal.LoopConfig{Threshold: 2, Window: 5*time.Minute + 1}, "loop_window"},
		{"negative reorder", signal.LoopConfig{Threshold: 2, Window: time.Second, ReorderWithin: -1}, "loop_reorder_within"},
		{"reorder over one second", signal.LoopConfig{Threshold: 2, Window: 5 * time.Minute, ReorderWithin: time.Second + 1}, "loop_reorder_within"},
		{"reorder longer than window", signal.LoopConfig{Threshold: 2, Window: time.Millisecond, ReorderWithin: 2 * time.Millisecond}, "loop_reorder_within"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := signal.DetectAgentLoop(tc.cfg, loopStream(loopStep("a", 0), loopStep("a", 0)))
			requireValidation(t, err, signal.DropMalformed, tc.field)
			if len(result.Event.Findings) != 0 {
				t.Fatalf("invalid config produced findings: %+v", result)
			}
		})
	}
}

func TestDetectAgentLoopMaximumInput(t *testing.T) {
	cfg := signal.LoopConfig{Threshold: 256, Window: 5 * time.Minute, ReorderWithin: time.Second}
	step := loopStep(strings.Repeat("a", 128), 0)
	result, err := signal.DetectAgentLoop(cfg, loopStream(slices.Repeat([]signal.LoopStep{step}, 256)...))
	if err != nil || len(result.Event.Findings) != 1 {
		t.Fatalf("maximum stream: %+v, %v", result, err)
	}
	if got := result.Event.Findings[0].AgentLoop.Count; got != 256 {
		t.Fatalf("count = %d, want 256", got)
	}
}

func TestDetectAgentLoopStrictOrdering(t *testing.T) {
	cfg := signal.LoopConfig{Threshold: 2, Window: time.Millisecond}
	result, err := signal.DetectAgentLoop(cfg, loopStream(loopStep("a", 1), loopStep("a", 0)))
	if err != nil || result.Reason != signal.LoopOutOfOrder || len(result.Event.Findings) != 0 {
		t.Fatalf("got %+v, %v; want out-of-order abstention without findings", result, err)
	}
}

func TestDetectAgentLoopMalformedMetadata(t *testing.T) {
	stream := loopStream(loopStep("a", 0), loopStep("a", 0))
	stream.RequestKey = "not a token"
	result, err := signal.DetectAgentLoop(signal.LoopConfig{Threshold: 2, Window: time.Millisecond}, stream)
	requireValidation(t, err, signal.DropMalformed, "request_key")
	if len(result.Event.Findings) != 0 {
		t.Fatalf("invalid metadata produced findings: %+v", result)
	}
}

func TestDetectAgentLoopReplay(t *testing.T) {
	now := epoch
	s := newStore(t, 2, 2, &now)
	cfg := signal.LoopConfig{Threshold: 2, Window: time.Millisecond}
	stream := loopStream(loopStep("a", 0), loopStep("a", 1))
	stream.ReplicaID = s.ReplicaID()
	if got := detectAndObserveLoop(t, s, cfg, stream); got != signal.Recorded {
		t.Fatalf("first submission = %q, want recorded", got)
	}
	now = now.Add(250 * time.Millisecond)
	if got := detectAndObserveLoop(t, s, cfg, stream); got != signal.Duplicate {
		t.Fatalf("identical replay = %q, want duplicate", got)
	}
	stream.RequestKey = "different-episode"
	if got := detectAndObserveLoop(t, s, cfg, stream); got != signal.Recorded {
		t.Fatalf("distinct request = %q, want recorded", got)
	}
	snap := s.Snapshot()
	checkSnapshot(t, snap, signal.Coverage{Stored: 2, Insertions: 2}, "episode", "different-episode")
	want := signal.LoopEvidence{Reason: signal.LoopThresholdReached, Count: 2, Threshold: 2, Window: time.Millisecond}
	if first := snap.Observations[0]; first.AgentLoop != want || !first.ExpiresAt.Equal(epoch.Add(time.Second)) {
		t.Fatalf("first retained observation = %+v; want original expiry and evidence %+v", first, want)
	}
}

func TestConcurrentDetectAgentLoopReplay(t *testing.T) {
	now := epoch
	s := newStore(t, 2, 2, &now)
	cfg := signal.LoopConfig{Threshold: 2, Window: time.Millisecond, ReorderWithin: time.Millisecond}
	stream := loopStream(loopStep("a", 1), loopStep("a", 0))
	stream.ReplicaID = s.ReplicaID()
	const workers = 8
	start := make(chan struct{})
	outcomes := make(chan signal.Outcome, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			if outcome := detectAndObserveLoop(t, s, cfg, stream); outcome != "" {
				outcomes <- outcome
			}
		})
	}
	close(start)
	wg.Wait()
	close(outcomes)
	counts := make(map[signal.Outcome]int)
	for outcome := range outcomes {
		counts[outcome]++
	}
	if want := (map[signal.Outcome]int{signal.Recorded: 1, signal.Duplicate: 7}); !reflect.DeepEqual(counts, want) {
		t.Fatalf("outcome counts = %v; want %v", counts, want)
	}
	checkSnapshot(t, s.Snapshot(), signal.Coverage{Stored: 1, Insertions: 1}, "episode")
}

func detectAndObserveLoop(t *testing.T, s *signal.Store, cfg signal.LoopConfig, stream signal.LoopStream) signal.Outcome {
	t.Helper()
	result, err := signal.DetectAgentLoop(cfg, stream)
	if err != nil {
		t.Error(err)
		return ""
	}
	got, err := s.Observe(result.Event)
	if err != nil || len(got) != 1 {
		t.Errorf("Observe = %v, %v; want one outcome", got, err)
		return ""
	}
	return got[0]
}

func TestStepValidatesLoopEvidence(t *testing.T) {
	valid := signal.Finding{Kind: signal.KindAgentLoop, Action: "flag", AgentLoop: signal.LoopEvidence{
		Reason: signal.LoopThresholdReached, Count: 3, Threshold: 3, Window: time.Second,
	}}
	for _, tc := range []struct {
		name   string
		change func(*signal.Finding)
	}{
		{"other kind", func(f *signal.Finding) { f.Kind = signal.KindRetryPressure }},
		{"not a hit", func(f *signal.Finding) { f.AgentLoop.Reason = signal.LoopBelowThreshold }},
		{"count below threshold", func(f *signal.Finding) { f.AgentLoop.Count = 2 }},
		{"count above stream cap", func(f *signal.Finding) { f.AgentLoop.Count = 257 }},
		{"threshold below minimum", func(f *signal.Finding) { f.AgentLoop.Threshold = 1 }},
		{"wrong window", func(f *signal.Finding) { f.AgentLoop.Window = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := valid
			tc.change(&bad)
			got, err := signal.Step(signal.Event{Metadata: loopStream().Metadata, Findings: []signal.Finding{valid, bad}})
			requireValidation(t, err, signal.DropMalformed, "agent_loop_evidence")
			if len(got) != 0 {
				t.Fatalf("invalid evidence emitted partial signals: %+v", got)
			}
		})
	}
}
