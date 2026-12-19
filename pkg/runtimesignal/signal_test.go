package runtimesignal_test

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	signal "github.com/reireirei/yabanin/pkg/runtimesignal"
)

var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func sample(replica, key string, kind signal.Kind, action signal.Action) signal.Signal {
	return signal.Signal{
		Metadata: signal.Metadata{
			ReplicaID: replica, RequestKey: key, ObservedAt: epoch,
			Scope: signal.Scope{OrgID: "org", SessionID: "session", AgentID: "agent", TaskID: "task"},
		},
		Finding: signal.Finding{Kind: kind, Action: action},
	}
}

func TestReplayIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, replica, key string
		kind               signal.Kind
		action             signal.Action
		same, keyed        bool
	}{
		{"identical", "a", "req", signal.KindAgentLoop, signal.ActionFlag, true, true},
		{"different replica", "b", "req", signal.KindAgentLoop, signal.ActionFlag, false, true},
		{"different request", "a", "req-2", signal.KindAgentLoop, signal.ActionFlag, false, true},
		{"different source", "a", "req", signal.KindRetryPressure, signal.ActionFlag, false, true},
		{"stricter action", "a", "req", signal.KindAgentLoop, signal.ActionDeny, false, true},
		{"unknown raw action", "a", "req", signal.KindAgentLoop, "FLAG", false, true},
		{"missing request identity", "a", "", signal.KindAgentLoop, signal.ActionFlag, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := signal.ReplayIdentity{ReplicaID: "a", RequestKey: "req", Kind: signal.KindAgentLoop, Action: signal.ActionFlag}
			got, ok := sample(tc.replica, tc.key, tc.kind, tc.action).ReplayIdentity()
			if ok != tc.keyed || (got == want) != tc.same {
				t.Fatalf("identity = %+v, %v; want keyed=%v, equal=%v", got, ok, tc.keyed, tc.same)
			}
		})
	}
}

func TestStep(t *testing.T) {
	a := sample("replica", "request", signal.KindContextInflation, signal.ActionThrottle)
	b := sample("replica", "request", signal.KindRecursionPressure, "")
	a.Metadata.Scope.TaskID = strings.Repeat("x", 128)
	b.Metadata = a.Metadata
	c := a
	c.Action = signal.Action(strings.Repeat("x", 64))
	for _, tc := range []struct {
		name     string
		findings []signal.Finding
		want     []signal.Signal
	}{
		{"no findings", nil, nil},
		{"ordered findings", []signal.Finding{a.Finding, b.Finding}, []signal.Signal{a, b}},
		{"maximum event", slices.Repeat([]signal.Finding{c.Finding}, 16), slices.Repeat([]signal.Signal{c}, 16)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := signal.Event{Metadata: a.Metadata, Findings: tc.findings}
			for range 2 {
				got, err := signal.Step(e)
				if err != nil || !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("Step = %+v, %v; want %+v", got, err, tc.want)
				}
			}
		})
	}
}

func requireValidation(t *testing.T, err error, reason signal.DropReason, field string) {
	t.Helper()
	var validation *signal.ValidationError
	if !errors.As(err, &validation) || validation.Reason != reason || validation.Field != field {
		t.Fatalf("validation error = %v; want %s %s", err, reason, field)
	}
}

func TestValidate(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		reason      signal.DropReason
		change      func(*signal.Signal)
	}{
		{"zero timestamp", "observed_at", signal.DropMalformed, func(s *signal.Signal) { s.ObservedAt = time.Time{} }},
		{"missing replica", "replica_id", signal.DropMalformed, func(s *signal.Signal) { s.ReplicaID = "" }},
		{"invalid request key", "request_key", signal.DropMalformed, func(s *signal.Signal) { s.RequestKey = "req\n" }},
		{"oversized scope", "agent_id", signal.DropOversized, func(s *signal.Signal) { s.Scope.AgentID = strings.Repeat("a", 129) }},
		{"unknown kind", "kind", signal.DropMalformed, func(s *signal.Signal) { s.Kind = 255 }},
		{"oversized action", "action", signal.DropOversized, func(s *signal.Signal) { s.Action = signal.Action(strings.Repeat("a", 65)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sample("replica", "request", signal.KindAgentLoop, signal.ActionFlag)
			if err := signal.Validate(s); err != nil {
				t.Fatalf("valid control: %v", err)
			}
			tc.change(&s)
			requireValidation(t, signal.Validate(s), tc.reason, tc.field)
		})
	}
}
