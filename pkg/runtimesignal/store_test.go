package runtimesignal_test

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	signal "github.com/reireirei/yabanin/pkg/runtimesignal"
)

func newStore(t *testing.T, total, perKind int, now *time.Time) *signal.Store {
	t.Helper()
	s, err := signal.NewStore(signal.Config{
		Capacity: total, PerKindCapacity: perKind, TTL: time.Second,
		Clock: func() time.Time { return *now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func appendSignal(t *testing.T, s *signal.Store, entry signal.Signal, want signal.Outcome) {
	t.Helper()
	if got, err := s.Append(entry); got != want || err != nil {
		t.Fatalf("Append(%s) = %q, %v; want %q", entry.RequestKey, got, err, want)
	}
}

func checkSnapshot(t *testing.T, snap signal.Snapshot, coverage signal.Coverage, keys ...string) {
	t.Helper()
	if snap.Coverage != coverage {
		t.Fatalf("coverage = %+v; want %+v", snap.Coverage, coverage)
	}
	var got []string
	for _, entry := range snap.Observations {
		got = append(got, entry.RequestKey)
	}
	if !reflect.DeepEqual(got, keys) {
		t.Fatalf("retained keys = %v; want %v", got, keys)
	}
}

func TestStoreConfig(t *testing.T) {
	for _, tc := range []struct {
		capacity, perKind int
		ttl               time.Duration
		field             string
	}{
		{0, 1, time.Second, "capacity"},
		{4097, 1, time.Second, "capacity"},
		{1, 0, time.Second, "per_kind_capacity"},
		{1, 2, time.Second, "per_kind_capacity"},
		{1, 1, 0, "ttl"},
		{4096, 1, time.Second, ""},
	} {
		t.Run(fmt.Sprintf("%d/%d/%s", tc.capacity, tc.perKind, tc.ttl), func(t *testing.T) {
			s, err := signal.NewStore(signal.Config{Capacity: tc.capacity, PerKindCapacity: tc.perKind, TTL: tc.ttl})
			if tc.field != "" {
				requireValidation(t, err, signal.DropMalformed, tc.field)
				if s != nil {
					t.Fatal("invalid config produced a store")
				}
				return
			}
			if err != nil || s == nil {
				t.Fatalf("valid config: %v", err)
			}
			checkSnapshot(t, s.Snapshot(), signal.Coverage{})
		})
	}
}

func TestCapacity(t *testing.T) {
	a, b := signal.KindAgentLoop, signal.KindRetryPressure
	for _, tc := range []struct {
		name           string
		total, perKind int
		kinds          []signal.Kind
		outcomes       []signal.Outcome
		coverage       signal.Coverage
		keys           []string
	}{
		{"whole replica", 4, 4, []signal.Kind{a, b, a, a, a, b},
			[]signal.Outcome{signal.Recorded, signal.Recorded, signal.Recorded, signal.Recorded, signal.DroppedReplicaFull, signal.DroppedReplicaFull},
			signal.Coverage{Stored: 4, Dropped: 2, Insertions: 4, LastDropAt: epoch.Add(5 * time.Millisecond)}, []string{"0", "1", "2", "3"}},
		{"kind ceiling", 4, 2, []signal.Kind{a, a, a, b},
			[]signal.Outcome{signal.Recorded, signal.Recorded, signal.DroppedKindFull, signal.Recorded},
			signal.Coverage{Stored: 3, Dropped: 1, Insertions: 3, LastDropAt: epoch.Add(2 * time.Millisecond)}, []string{"0", "1", "3"}},
		{"one slot shared", 1, 1, []signal.Kind{a, b}, []signal.Outcome{signal.Recorded, signal.DroppedReplicaFull},
			signal.Coverage{Stored: 1, Dropped: 1, Insertions: 1, LastDropAt: epoch.Add(time.Millisecond)}, []string{"0"}},
		{"one kind can fill replica", 4, 4, []signal.Kind{a, a, a, a}, []signal.Outcome{signal.Recorded, signal.Recorded, signal.Recorded, signal.Recorded},
			signal.Coverage{Stored: 4, Insertions: 4}, []string{"0", "1", "2", "3"}},
		{"other kind can fill replica", 4, 4, []signal.Kind{b, b, b, b}, []signal.Outcome{signal.Recorded, signal.Recorded, signal.Recorded, signal.Recorded},
			signal.Coverage{Stored: 4, Insertions: 4}, []string{"0", "1", "2", "3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := epoch
			s := newStore(t, tc.total, tc.perKind, &now)
			for i, kind := range tc.kinds {
				now = epoch.Add(time.Duration(i) * time.Millisecond)
				appendSignal(t, s, sample(s.ReplicaID(), fmt.Sprint(i), kind, signal.ActionFlag), tc.outcomes[i])
			}
			snap := s.Snapshot()
			checkSnapshot(t, snap, tc.coverage, tc.keys...)
			if tc.coverage.Dropped > 0 && snap.Coverage.State() != signal.Partial {
				t.Fatal("overflow was not reflected in coverage state")
			}
		})
	}
}

func TestTTL(t *testing.T) {
	now := epoch
	s := newStore(t, 2, 2, &now)
	for _, tc := range []struct {
		at   time.Duration
		key  string
		want signal.Outcome
	}{
		{0, "a", signal.Recorded},
		{time.Millisecond, "b", signal.Recorded},
		{time.Second, "c", signal.DroppedReplicaFull},
		{time.Second + time.Nanosecond, "d", signal.Recorded},
	} {
		now = epoch.Add(tc.at)
		appendSignal(t, s, sample(s.ReplicaID(), tc.key, signal.KindAgentLoop, signal.ActionFlag), tc.want)
	}
	dropAt := epoch.Add(time.Second)
	checkSnapshot(t, s.Snapshot(), signal.Coverage{Stored: 2, Dropped: 1, Expired: 1, Insertions: 3, LastDropAt: dropAt}, "b", "d")
	now = epoch.Add(3 * time.Second)
	for range 2 {
		checkSnapshot(t, s.Snapshot(), signal.Coverage{Dropped: 1, Expired: 3, Insertions: 3, LastDropAt: dropAt})
	}
}

func TestCoverageState(t *testing.T) {
	now := epoch
	s := newStore(t, 1, 1, &now)
	for _, tc := range []struct {
		name string
		at   time.Duration
		key  string
		want signal.CoverageState
	}{
		{"fresh", 0, "", "no signals observed"},
		{"retained", 0, "r", "observed"},
		{"all expired", time.Second + time.Nanosecond, "", "partial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now = epoch.Add(tc.at)
			if tc.key != "" {
				appendSignal(t, s, sample(s.ReplicaID(), tc.key, signal.KindAgentLoop, signal.ActionAllow), signal.Recorded)
			}
			if got := s.Snapshot().Coverage.State(); got != tc.want {
				t.Fatalf("coverage state = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestInvalidEventDoesNotPartiallyWrite(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		reason      signal.DropReason
		change      func(*signal.Event)
	}{
		{"malformed second finding", "kind", signal.DropMalformed, func(e *signal.Event) { e.Findings[1].Kind = 0 }},
		{"oversized second finding", "action", signal.DropOversized, func(e *signal.Event) { e.Findings[1].Action = signal.Action(strings.Repeat("x", 65)) }},
		{"too many findings", "findings", signal.DropOversized, func(e *signal.Event) { e.Findings = make([]signal.Finding, 17) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := epoch
			s := newStore(t, 2, 2, &now)
			a := sample(s.ReplicaID(), "r", signal.KindAgentLoop, signal.ActionFlag)
			e := signal.Event{Metadata: a.Metadata, Findings: []signal.Finding{a.Finding, a.Finding}}
			tc.change(&e)
			got, err := signal.Step(e)
			requireValidation(t, err, tc.reason, tc.field)
			outcomes, err := s.Observe(e)
			requireValidation(t, err, tc.reason, tc.field)
			if len(got) != 0 || len(outcomes) != 0 {
				t.Fatalf("partial output: Step=%v; Observe=%v", got, outcomes)
			}
			checkSnapshot(t, s.Snapshot(), signal.Coverage{})
		})
	}
}

func TestReplayDoesNotRefresh(t *testing.T) {
	now := epoch
	s := newStore(t, 1, 1, &now)
	a := sample(s.ReplicaID(), "r", signal.KindAgentLoop, signal.ActionFlag)
	appendSignal(t, s, a, signal.Recorded)
	now = epoch.Add(250 * time.Millisecond)
	a.ObservedAt = now
	appendSignal(t, s, a, signal.Duplicate)
	snap := s.Snapshot()
	checkSnapshot(t, snap, signal.Coverage{Stored: 1, Insertions: 1}, "r")
	entry := snap.Observations[0]
	if entry.ObservedAt != epoch || entry.StoredAt != epoch || entry.ExpiresAt != epoch.Add(time.Second) {
		t.Fatalf("replay changed timestamps: %+v", entry)
	}
	now = epoch.Add(1001 * time.Millisecond)
	checkSnapshot(t, s.Snapshot(), signal.Coverage{Expired: 1, Insertions: 1})
	appendSignal(t, s, a, signal.Recorded)
	checkSnapshot(t, s.Snapshot(), signal.Coverage{Stored: 1, Expired: 1, Insertions: 2}, "r")
}

func TestUnavailableIdentityDoesNotCoalesce(t *testing.T) {
	now := epoch
	s := newStore(t, 2, 2, &now)
	a := sample(s.ReplicaID(), "", signal.KindAgentLoop, signal.ActionFlag)
	for range 2 {
		appendSignal(t, s, a, signal.Recorded)
	}
	snap := s.Snapshot()
	checkSnapshot(t, snap, signal.Coverage{Stored: 2, Insertions: 2}, "", "")
	if _, ok := snap.Strongest(a.Kind, ""); ok {
		t.Fatal("anonymous observations unexpectedly combined")
	}
}

func TestStrongestAction(t *testing.T) {
	strictestFirst := []signal.Action{"deny", "throttle", "mask", "flag", "allow"}
	for i, stronger := range strictestFirst {
		for _, weaker := range strictestFirst[i+1:] {
			t.Run(string(stronger)+"/"+string(weaker), func(t *testing.T) { checkStrongest(t, stronger, weaker, stronger) })
			t.Run(string(weaker)+"/"+string(stronger), func(t *testing.T) { checkStrongest(t, weaker, stronger, stronger) })
		}
	}
	for _, tc := range []struct {
		first, second, want signal.Action
	}{
		{"pause", "deny", "pause"}, {"deny", "pause", "deny"},
	} {
		t.Run(string(tc.first)+"/"+string(tc.second), func(t *testing.T) { checkStrongest(t, tc.first, tc.second, tc.want) })
	}
}

func checkStrongest(t *testing.T, first, second, want signal.Action) {
	t.Helper()
	now := epoch
	s := newStore(t, 2, 2, &now)
	a := sample(s.ReplicaID(), "r", signal.KindAgentLoop, first)
	e := signal.Event{Metadata: a.Metadata, Findings: []signal.Finding{a.Finding, {Kind: a.Kind, Action: second}}}
	got, err := s.Observe(e)
	if err != nil || !reflect.DeepEqual(got, []signal.Outcome{signal.Recorded, signal.Recorded}) {
		t.Fatalf("Observe = %v, %v", got, err)
	}
	snap := s.Snapshot()
	checkSnapshot(t, snap, signal.Coverage{Stored: 2, Insertions: 2}, "r", "r")
	if entry, ok := snap.Strongest(a.Kind, "r"); !ok || entry.Action != want {
		t.Fatalf("strongest = %q, %v; want %q", entry.Action, ok, want)
	}
}

func TestActionRank(t *testing.T) {
	for _, tc := range []struct {
		action signal.Action
		rank   int
	}{
		{"deny", 4}, {"throttle", 3}, {"mask", 2}, {"flag", 1}, {"allow", 0},
		{"pause", 4}, {"Throttle", 4}, {"THROTTLE", 4}, {"throttled", 4}, {"rate_limit", 4}, {"delay", 4},
		{"Allow", 4}, {"FLAG", 4}, {" deny", 4}, {"block", 4}, {"redact", 4}, {"warn", 4}, {"", 4},
	} {
		t.Run(fmt.Sprintf("%q", tc.action), func(t *testing.T) {
			now := epoch
			s := newStore(t, 1, 1, &now)
			appendSignal(t, s, sample(s.ReplicaID(), "r", signal.KindAgentLoop, tc.action), signal.Recorded)
			snap := s.Snapshot()
			checkSnapshot(t, snap, signal.Coverage{Stored: 1, Insertions: 1}, "r")
			got := snap.Observations[0].Action
			if got != tc.action || got.Rank() != tc.rank {
				t.Fatalf("retained action = %q, rank %d; want %q, rank %d", got, got.Rank(), tc.action, tc.rank)
			}
		})
	}
}

func TestReplicaIsolationAndSnapshotOwnership(t *testing.T) {
	now := epoch
	a, b := newStore(t, 1, 1, &now), newStore(t, 1, 1, &now)
	if a.ReplicaID() == "" || b.ReplicaID() == "" || a.ReplicaID() == b.ReplicaID() {
		t.Fatal("stores must have distinct nonempty replica identities")
	}
	entry := sample(a.ReplicaID(), "r", signal.KindAgentLoop, signal.ActionDeny)
	appendSignal(t, a, entry, signal.Recorded)
	_, err := b.Append(entry)
	requireValidation(t, err, signal.DropMalformed, "replica_id")
	checkSnapshot(t, b.Snapshot(), signal.Coverage{})
	snap := a.Snapshot()
	checkSnapshot(t, snap, signal.Coverage{Stored: 1, Insertions: 1}, "r")
	snap.Observations[0].RequestKey = "mutated"
	checkSnapshot(t, a.Snapshot(), signal.Coverage{Stored: 1, Insertions: 1}, "r")
}

func TestConcurrentAppendObserveAndSnapshot(t *testing.T) {
	now := epoch
	s := newStore(t, 12, 12, &now)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for worker := range 4 {
		wg.Go(func() {
			<-start
			concurrentWorker(t, s, worker)
		})
	}
	close(start)
	wg.Wait()
	if c := s.Snapshot().Coverage; c != (signal.Coverage{Stored: 12, Dropped: 20, Insertions: 12, LastDropAt: epoch}) {
		t.Fatalf("final coverage = %+v", c)
	}
}

func concurrentWorker(t *testing.T, s *signal.Store, worker int) {
	t.Helper()
	for i := range 8 {
		a := sample(s.ReplicaID(), fmt.Sprintf("%d-%d", worker, i), signal.KindAgentLoop, signal.ActionFlag)
		var err error
		if i%2 == 0 {
			_, err = s.Append(a)
		} else {
			_, err = s.Observe(signal.Event{Metadata: a.Metadata, Findings: []signal.Finding{a.Finding}})
		}
		if err != nil {
			t.Error(err)
		}
		snap := s.Snapshot()
		if snap.Coverage.Stored != len(snap.Observations) || len(snap.Observations) > 12 {
			t.Errorf("incoherent snapshot: %+v", snap)
		}
	}
}
