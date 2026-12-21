package runtimesignal_test

import (
	"reflect"
	"testing"
	"time"

	signal "github.com/reireirei/yabanin/pkg/runtimesignal"
)

// loopEvent is the event one logical request yields whenever its episode is evaluated again.
func loopEvent(t *testing.T, replica, key string, at time.Time) signal.Event {
	t.Helper()
	stream := signal.LoopStream{
		Metadata: signal.Metadata{ReplicaID: replica, RequestKey: key, ObservedAt: at},
		Steps:    []signal.LoopStep{loopStep("tool:digest", 0), loopStep("tool:digest", 1), loopStep("tool:digest", 2)},
	}
	result, err := signal.DetectAgentLoop(signal.LoopConfig{Threshold: 3, Window: time.Second}, stream)
	if err != nil || result.Reason != signal.LoopThresholdReached {
		t.Fatalf("DetectAgentLoop = %+v, %v; want the threshold reached", result, err)
	}
	return result.Event
}

// submit routes one event through Step and Append and returns the outcome of every finding.
func submit(t *testing.T, s *signal.Store, e signal.Event) []signal.Outcome {
	t.Helper()
	entries, err := signal.Step(e)
	if err != nil {
		t.Fatalf("Step: %v", err)
	}
	var outcomes []signal.Outcome
	for _, entry := range entries {
		outcome, err := s.Append(entry)
		if err != nil {
			t.Fatalf("Append(%s): %v", entry.RequestKey, err)
		}
		outcomes = append(outcomes, outcome)
	}
	return outcomes
}

func TestDuplicateRetriesOfOneLogicalRequestCoalescePerReplica(t *testing.T) {
	now := epoch
	replicas := []*signal.Store{newStore(t, 8, 8, &now), newStore(t, 8, 8, &now)}
	const retries = 4
	var rounds [][]signal.Outcome
	for retry := range retries {
		now = epoch.Add(time.Duration(retry) * time.Millisecond)
		var round []signal.Outcome
		for _, s := range replicas {
			round = append(round, submit(t, s, loopEvent(t, s.ReplicaID(), "req-1", now))...)
		}
		rounds = append(rounds, round)
	}
	want := [][]signal.Outcome{
		{signal.Recorded, signal.Recorded},
		{signal.Duplicate, signal.Duplicate},
		{signal.Duplicate, signal.Duplicate},
		{signal.Duplicate, signal.Duplicate},
	}
	if !reflect.DeepEqual(rounds, want) {
		t.Fatalf("outcomes per retry = %v; want %v", rounds, want)
	}
	for i, s := range replicas {
		snap := s.Snapshot()
		checkSnapshot(t, snap, signal.Coverage{Stored: 1, Insertions: 1}, "req-1")
		if first := snap.Observations[0]; first.ReplicaID != s.ReplicaID() || first.StoredAt != epoch || first.ExpiresAt != epoch.Add(time.Second) {
			t.Fatalf("replica %d retained %+v; want the first retry's observation, unrefreshed", i, first)
		}
	}
}

func TestDistinctLogicalRequestsStayDistinct(t *testing.T) {
	now := epoch
	s := newStore(t, 8, 8, &now)
	for i, key := range []string{"req-1", "req-2", "req-3"} {
		now = epoch.Add(time.Duration(i) * time.Millisecond)
		if got := submit(t, s, loopEvent(t, s.ReplicaID(), key, now)); !reflect.DeepEqual(got, []signal.Outcome{signal.Recorded}) {
			t.Fatalf("request %s = %v; want recorded", key, got)
		}
	}
	checkSnapshot(t, s.Snapshot(), signal.Coverage{Stored: 3, Insertions: 3}, "req-1", "req-2", "req-3")
}

// overflowSequence replays retained and dropped keys against a two-slot store.
func overflowSequence(t *testing.T) ([]signal.Outcome, signal.Snapshot) {
	t.Helper()
	now := epoch
	s := newStore(t, 2, 2, &now)
	var outcomes []signal.Outcome
	for i, key := range []string{"a", "b", "c", "a", "c", "b", "a"} {
		now = epoch.Add(time.Duration(i) * time.Millisecond)
		outcome, err := s.Append(sample(s.ReplicaID(), key, signal.KindAgentLoop, signal.ActionFlag))
		if err != nil {
			t.Fatalf("Append(%s) against a full store: %v", key, err)
		}
		outcomes = append(outcomes, outcome)
	}
	return outcomes, s.Snapshot()
}

// withoutReplicaID masks the random identity each store mints so two runs compare directly.
func withoutReplicaID(snap signal.Snapshot) signal.Snapshot {
	snap.ReplicaID = "replica"
	snap.Observations = append([]signal.Observation(nil), snap.Observations...)
	for i := range snap.Observations {
		snap.Observations[i].ReplicaID = "replica"
	}
	return snap
}

func TestCapacityOverflowDropsDeterministically(t *testing.T) {
	first, firstSnap := overflowSequence(t)
	second, secondSnap := overflowSequence(t)
	// A replay of a retained key loses nothing; a replay of a dropped key is lost and counted again.
	want := []signal.Outcome{signal.Recorded, signal.Recorded, signal.DroppedReplicaFull, signal.Duplicate,
		signal.DroppedReplicaFull, signal.Duplicate, signal.Duplicate}
	if !reflect.DeepEqual(first, want) || !reflect.DeepEqual(first, second) {
		t.Fatalf("overflow outcomes = %v / %v; want %v from both runs", first, second, want)
	}
	checkSnapshot(t, firstSnap, signal.Coverage{Stored: 2, Dropped: 2, Insertions: 2, LastDropAt: epoch.Add(4 * time.Millisecond)}, "a", "b")
	if !reflect.DeepEqual(withoutReplicaID(firstSnap), withoutReplicaID(secondSnap)) {
		t.Fatalf("overflow snapshots differ:\n%+v\n%+v", firstSnap, secondSnap)
	}
}

func TestReplicaRestartStartsWithNoSignalsObserved(t *testing.T) {
	now := epoch
	before := newStore(t, 1, 1, &now)
	appendSignal(t, before, sample(before.ReplicaID(), "old", signal.KindAgentLoop, signal.ActionFlag), signal.Recorded)
	appendSignal(t, before, sample(before.ReplicaID(), "dropped", signal.KindAgentLoop, signal.ActionFlag), signal.DroppedReplicaFull)
	oldIdentity := before.ReplicaID()

	// The replacement boots at the same clock reading with the same configuration.
	after := newStore(t, 1, 1, &now)
	snap := after.Snapshot()
	checkSnapshot(t, snap, signal.Coverage{})
	if after.ReplicaID() == "" || after.ReplicaID() == oldIdentity {
		t.Fatal("the replacement must boot under a fresh nonempty replica identity")
	}
	if got := snap.Coverage.State(); got != "no signals observed" {
		t.Fatalf("fresh coverage = %q; want no signals observed", got)
	}

	// Late traffic still carrying the crashed replica's identity is neither attributed nor counted as loss.
	_, err := after.Append(sample(oldIdentity, "late", signal.KindAgentLoop, signal.ActionFlag))
	requireValidation(t, err, signal.DropMalformed, "replica_id")
	if got := after.Snapshot().Coverage.State(); got != "no signals observed" {
		t.Fatalf("coverage after a foreign-replica submission = %q; want no signals observed", got)
	}

	appendSignal(t, after, sample(after.ReplicaID(), "new", signal.KindAgentLoop, signal.ActionFlag), signal.Recorded)
	snap = after.Snapshot()
	checkSnapshot(t, snap, signal.Coverage{Stored: 1, Insertions: 1}, "new")
	if snap.ReplicaID != after.ReplicaID() || snap.ReplicaID == oldIdentity {
		t.Fatal("the replacement identity must stay stable and distinct from the crashed replica's")
	}

	// Control without a restart: the same reading still shows the old state, and the new key is lost.
	appendSignal(t, before, sample(oldIdentity, "new", signal.KindAgentLoop, signal.ActionFlag), signal.DroppedReplicaFull)
	checkSnapshot(t, before.Snapshot(), signal.Coverage{Stored: 1, Dropped: 2, Insertions: 1, LastDropAt: epoch}, "old")
}

func TestShadowFindingsAreOnlyRetained(t *testing.T) {
	now := epoch
	s := newStore(t, 8, 8, &now)
	detector, err := signal.NewProviderConcentrationDetector(signal.ProviderConcentrationConfig{WindowSize: 4, MinSamples: 2, MinShare: 1, GroupByModel: true})
	if err != nil {
		t.Fatal(err)
	}
	one := signal.DispatchLabel{Provider: "openai", Model: "m"}
	concentrated, reason := detector.Detect(signal.ProviderConcentrationInput{Dispatches: dispatches(one, one)})
	if concentrated == nil || reason != "" {
		t.Fatalf("Detect = %+v, %q; want a finding", concentrated, reason)
	}
	e := loopEvent(t, s.ReplicaID(), "req-1", now)
	e.Findings = append(e.Findings, concentrated.Finding, signal.Finding{Kind: signal.KindRetryPressure, Action: signal.ActionDeny})
	if got := submit(t, s, e); !reflect.DeepEqual(got, []signal.Outcome{signal.Recorded, signal.Recorded, signal.Recorded}) {
		t.Fatalf("outcomes = %v; want every finding retained without an error", got)
	}
	snap := s.Snapshot()
	checkSnapshot(t, snap, signal.Coverage{Stored: 3, Insertions: 3}, "req-1", "req-1", "req-1")
	want := map[signal.Kind]signal.Action{
		signal.KindAgentLoop: signal.ActionFlag, signal.KindProviderConcentration: signal.ActionFlag, signal.KindRetryPressure: signal.ActionDeny,
	}
	for kind, action := range want {
		if entry, ok := snap.Strongest(kind, "req-1"); !ok || entry.Action != action {
			t.Fatalf("strongest kind %d = %q, %v; want %q", kind, entry.Action, ok, action)
		}
	}
}
