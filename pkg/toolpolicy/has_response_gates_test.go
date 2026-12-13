package toolpolicy

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// gatesLoader is a fixed-rows (or fixed-error) loader for the
// HasResponseGates controls.
type gatesLoader struct {
	policies []Policy
	err      error
}

func (l *gatesLoader) ListEnabled(context.Context, string) ([]Policy, error) {
	return l.policies, l.err
}

// TestEngineHasResponseGates pins the response-gate predicate: deny rows
// gate, allow rows with declared-args checks gate, allow rows whose rules
// fail to compile gate (fail-closed defense in depth), plain allow rows
// and empty orgs do not, and a loader outage fails open. The contrast
// with HasDenyPolicies is pinned too: args checks live on allow rows,
// which the deny-only predicate cannot see.
func TestEngineHasResponseGates(t *testing.T) {
	ctx := context.Background()
	allowRow := func(rules json.RawMessage) Policy {
		return Policy{OrgID: "o", Name: "row", Subject: "*", Tool: "*", Action: ActionAllow, Enabled: true, Rules: rules}
	}

	withRow := func(row Policy) gatesLoader { return gatesLoader{policies: []Policy{row}} }
	deny := Policy{OrgID: "o", Name: "d", Subject: "*", Tool: "*", Action: ActionDeny, Enabled: true}
	for _, tc := range []struct {
		name    string
		loader  gatesLoader
		want    bool
		failure string
	}{
		{"no rows", gatesLoader{}, false, "an org with no rows has no gates"},
		{"plain allow row", withRow(allowRow(nil)), false, "a plain allow row is not a gate"},
		{"deny row", withRow(deny), true, "a deny row is a gate"},
		{"allow row with max_bytes only", withRow(allowRow(json.RawMessage(`{"args":{"max_bytes":10}}`))), true, "a max_bytes rule is a gate"},
		{"allow row with schema only", withRow(allowRow(json.RawMessage(`{"args":{"schema":{"type":"object"}}}`))), true, "a schema rule is a gate"},
		{"compile-error row", withRow(allowRow(json.RawMessage(`{"args":{"deny_regex":["["]}}`))), true, "a row whose rules fail to compile is a gate (fail-closed)"},
		{"loader outage fails open", gatesLoader{err: errors.New("store down")}, false, "a loader outage must report no gates (fail open)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEngine(&tc.loader, time.Minute)
			if e.HasResponseGates(ctx, "o") != tc.want {
				t.Fatal(tc.failure)
			}
		})
	}

	t.Run("allow row with args deny_regex", func(t *testing.T) {
		e := NewEngine(&gatesLoader{policies: []Policy{
			allowRow(json.RawMessage(`{"args":{"deny_regex":["SECRET"]}}`)),
		}}, time.Minute)
		if !e.HasResponseGates(ctx, "o") {
			t.Fatal("an allow row with args checks is a gate")
		}
		if e.HasDenyPolicies(ctx, "o") {
			t.Fatal("HasDenyPolicies must stay false for an args-only allow row (the gap HasResponseGates closes)")
		}
	})

}
