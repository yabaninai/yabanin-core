package adminstore

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// functions, so they are exercised here without a database; the SQL itself
// is covered by the Real-PG int tests (routing_map_int_test.go,
// provider_health_int_test.go).

func timeNowPtr() *time.Time { t := time.Now().UTC(); return &t }

func model(name string, enabled bool, fallback *string, failover ...string) RoutingMapModel {
	if failover == nil {
		failover = []string{}
	}
	return RoutingMapModel{
		ModelName: name, DisplayName: name, Tier: "smart", Provider: "openai-compat",
		Enabled: enabled, FallbackModel: fallback, FailoverModels: failover, TierPool: []string{},
	}
}

func strptr(s string) *string { return &s }

func warningCodes(ws []RoutingMapWarning) map[string]int {
	out := map[string]int{}
	for _, w := range ws {
		out[w.Code]++
	}
	return out
}

func TestComputeRoutingWarnings_ChainTargetMissing(t *testing.T) {
	models := []RoutingMapModel{model("m1", true, nil, "ghost")}
	ws := computeRoutingWarnings(models, nil, nil)
	if got := warningCodes(ws)[WarnChainTargetMissing]; got != 1 {
		t.Fatalf("chain_target_missing count = %d, want 1; warnings %+v", got, ws)
	}
	if ws[0].Scope != "model" || ws[0].Source != "m1" || ws[0].Target != "ghost" {
		t.Errorf("warning identity = %+v", ws[0])
	}
}

func TestComputeRoutingWarnings_ChainTargetDisabled(t *testing.T) {
	models := []RoutingMapModel{model("m1", true, nil, "off"), model("off", false, nil)}
	ws := computeRoutingWarnings(models, nil, nil)
	if got := warningCodes(ws)[WarnChainTargetDisabled]; got != 1 {
		t.Fatalf("chain_target_disabled count = %d, want 1; warnings %+v", got, ws)
	}
}

func TestComputeRoutingWarnings_FallbackModelCountsAsChain(t *testing.T) {
	models := []RoutingMapModel{model("m1", true, strptr("ghost"), "m2"), model("m2", true, nil)}
	ws := computeRoutingWarnings(models, nil, nil)
	if got := warningCodes(ws)[WarnChainTargetMissing]; got != 1 {
		t.Fatalf("fallback target must warn: %+v", ws)
	}
}

func TestComputeRoutingWarnings_ChainCycle(t *testing.T) {
	cases := []struct {
		name   string
		models []RoutingMapModel
	}{
		{"self failover", []RoutingMapModel{model("m1", true, nil, "m1")}},
		{"self fallback", []RoutingMapModel{model("m1", true, strptr("m1"))}},
		{"duplicate entry", []RoutingMapModel{model("m1", true, nil, "m2", "m2"), model("m2", true, nil)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws := computeRoutingWarnings(tc.models, nil, nil)
			if got := warningCodes(ws)[WarnChainCycle]; got != 1 {
				t.Fatalf("chain_cycle count = %d, want 1; warnings %+v", got, ws)
			}
		})
	}
}

func TestComputeRoutingWarnings_AliasTargets(t *testing.T) {
	models := []RoutingMapModel{model("live", true, nil)}
	aliases := []RoutingMapAlias{
		{Alias: "a-missing", TargetModel: "ghost"},
		{Alias: "a-disabled", TargetModel: "off"},
		{Alias: "a-ok", TargetModel: "live"},
	}
	disabled := model("off", false, nil)
	ws := computeRoutingWarnings(append(models, disabled), aliases, nil)
	codes := warningCodes(ws)
	if codes[WarnAliasTargetMissing] != 1 || codes[WarnAliasTargetDisabled] != 1 {
		t.Fatalf("alias warnings = %+v", ws)
	}
	for _, w := range ws {
		if w.Scope != "alias" {
			t.Errorf("scope = %q, want alias", w.Scope)
		}
	}
}

func TestComputeRoutingWarnings_RuleTargets(t *testing.T) {
	models := []RoutingMapModel{model("live", true, nil), model("off", false, nil)}
	rules := []RoutingMapRule{
		{ID: "r1", MatchExpr: "model == 'a'", TargetModel: "ghost", Enabled: true},
		{ID: "r2", MatchExpr: "model == 'b'", TargetModel: "off", Enabled: true},
		{ID: "r3", MatchExpr: "model == 'c'", TargetModel: "live", Enabled: true},
		// A disabled rule is inert — its target must NOT warn.
		{ID: "r4", MatchExpr: "model == 'd'", TargetModel: "ghost", Enabled: false},
	}
	ws := computeRoutingWarnings(models, nil, rules)
	codes := warningCodes(ws)
	if codes[WarnRuleTargetMissing] != 1 || codes[WarnRuleTargetDisabled] != 1 {
		t.Fatalf("rule warnings = %+v", ws)
	}
	for _, w := range ws {
		if w.Scope != "rule" {
			t.Errorf("scope = %q, want rule", w.Scope)
		}
	}
}

// overlapMsg restates the per-rule message for the tests; its exact text is
// pinned verbatim once, in TestComputeRoutingWarnings_RuleOverlap.
func overlapMsg(id string, peers int) string {
	return fmt.Sprintf(`routing rule %q shares its match expression with other enabled rules (peer_count: %d); the engine evaluates rules highest-priority first and stops at the first match, so at most one of them routes any request`, id, peers)
}

const overlapMsgLow = `routing rule "low" shares its match expression with other enabled rules (peer_count: 1); the engine evaluates rules highest-priority first and stops at the first match, so at most one of them routes any request`

func overlapWarnings(ws []RoutingMapWarning) []RoutingMapWarning {
	out := []RoutingMapWarning{}
	for _, w := range ws {
		if w.Code == WarnRuleOverlap {
			out = append(out, w)
		}
	}
	return out
}

// checkOverlapWarnings is the real-read oracle for an overlapping group: nil
// only when the rule_overlap warnings flag exactly the wanted rules, each
// once. A per-rule lookup would pass two warnings for one twin; this
// returns the difference instead.
func checkOverlapWarnings(ws []RoutingMapWarning, want []string) error {
	remaining := slices.Clone(want)
	for _, w := range overlapWarnings(ws) {
		i := slices.Index(remaining, w.Source)
		if i < 0 {
			return fmt.Errorf("rule_overlap flags %q, which is no twin still awaiting its warning (flagged %v, want exactly %v)", w.Source, overlapSources(ws), want)
		}
		remaining = slices.Delete(remaining, i, i+1)
	}
	if len(remaining) > 0 {
		return fmt.Errorf("rule_overlap missing for %v (flagged %v, want exactly %v)", remaining, overlapSources(ws), want)
	}
	return nil
}

func overlapSources(ws []RoutingMapWarning) []string {
	var out []string
	for _, w := range overlapWarnings(ws) {
		out = append(out, w.Source)
	}
	return out
}

// The oracle is under test too: only the exact pair passes, in either
// order; one twin flagged twice, a missing twin and an outsider each fail.
func TestCheckOverlapWarnings(t *testing.T) {
	overlap := func(sources ...string) []RoutingMapWarning {
		out := make([]RoutingMapWarning, len(sources))
		for i, s := range sources {
			out[i] = RoutingMapWarning{Code: WarnRuleOverlap, Source: s}
		}
		return out
	}
	pair := []string{"low", "high"}
	cases := []struct {
		name string
		got  []RoutingMapWarning
		ok   bool
	}{
		{"exact pair", overlap("low", "high"), true},
		{"either order", overlap("high", "low"), true},
		{"one twin flagged twice", overlap("low", "low"), false},
		{"one twin missing", overlap("low"), false},
		{"outsider flagged", overlap("low", "high", "off"), false},
		{"nothing flagged", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkOverlapWarnings(tc.got, pair)
			if tc.ok && err != nil {
				t.Fatalf("an exact output is rejected: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("a non-exact output is accepted: %+v", tc.got)
			}
		})
	}
}

// Rows arrive in map order (priority ascending), the opposite of the
// gateway's highest-first evaluation, and equal priorities tie on database
// order the map cannot see; so the oracle is that every member of a group
// of enabled twins is flagged with the count of its peers, nothing ranks
// the members, and the row order changes nothing.
func TestComputeRoutingWarnings_RuleOverlap(t *testing.T) {
	if got := overlapMsg("low", 1); got != overlapMsgLow {
		t.Fatalf("overlap message = %q, want %q", got, overlapMsgLow)
	}
	models := []RoutingMapModel{model("live", true, nil)}
	rules := []RoutingMapRule{
		{ID: "low", MatchExpr: "model_requested == 'm'", TargetModel: "live", Priority: 5, Enabled: true},
		{ID: "high", MatchExpr: "model_requested == 'm'", TargetModel: "live", Priority: 10, Enabled: true},
	}
	got := overlapWarnings(computeRoutingWarnings(models, nil, rules))
	want := []RoutingMapWarning{
		{Code: WarnRuleOverlap, Scope: "rule", Source: "low", PeerCount: 1, Message: overlapMsg("low", 1)},
		{Code: WarnRuleOverlap, Scope: "rule", Source: "high", PeerCount: 1, Message: overlapMsg("high", 1)},
	}
	if len(got) != len(want) {
		t.Fatalf("rule_overlap warnings = %d, want %d (both members flagged): %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("rule_overlap[%d]\n got %+v\nwant %+v", i, got[i], want[i])
		}
	}
}

// The same group in the opposite row order yields the same warnings: the
// store's row order must not decide what the operator is told.
func TestComputeRoutingWarnings_RuleOverlap_RowOrderIndependent(t *testing.T) {
	models := []RoutingMapModel{model("live", true, nil)}
	expr := "model_requested == 'm'"
	ascending := []RoutingMapRule{
		{ID: "low", MatchExpr: expr, TargetModel: "live", Priority: 5, Enabled: true},
		{ID: "high", MatchExpr: expr, TargetModel: "live", Priority: 10, Enabled: true},
	}
	descending := []RoutingMapRule{ascending[1], ascending[0]}
	// The warnings are keyed by Source so the slice order may differ.
	bySource := func(ws []RoutingMapWarning) map[string]RoutingMapWarning {
		out := map[string]RoutingMapWarning{}
		for _, w := range overlapWarnings(ws) {
			out[w.Source] = w
		}
		return out
	}
	gotAsc := bySource(computeRoutingWarnings(models, nil, ascending))
	gotDesc := bySource(computeRoutingWarnings(models, nil, descending))
	if len(gotAsc) != 2 || len(gotDesc) != 2 {
		t.Fatalf("both orders must flag 2 members: asc %+v desc %+v", gotAsc, gotDesc)
	}
	for _, id := range []string{"low", "high"} {
		if gotAsc[id] != gotDesc[id] {
			t.Errorf("rule %s: ascending %+v != descending %+v", id, gotAsc[id], gotDesc[id])
		}
	}
}

// Equal priorities: the engine's tie order is database order, so the map
// must not pick a winner there either; the group is flagged as a group.
func TestComputeRoutingWarnings_RuleOverlap_EqualPriority(t *testing.T) {
	models := []RoutingMapModel{model("live", true, nil)}
	expr := "model_requested == 'm'"
	rules := []RoutingMapRule{
		{ID: "b", MatchExpr: expr, TargetModel: "live", Priority: 10, Enabled: true},
		{ID: "a", MatchExpr: expr, TargetModel: "live", Priority: 10, Enabled: true},
	}
	got := overlapWarnings(computeRoutingWarnings(models, nil, rules))
	want := []RoutingMapWarning{
		{Code: WarnRuleOverlap, Scope: "rule", Source: "b", PeerCount: 1, Message: overlapMsg("b", 1)},
		{Code: WarnRuleOverlap, Scope: "rule", Source: "a", PeerCount: 1, Message: overlapMsg("a", 1)},
	}
	if len(got) != len(want) {
		t.Fatalf("rule_overlap warnings = %d, want %d (both members flagged): %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("rule_overlap[%d]\n got %+v\nwant %+v", i, got[i], want[i])
		}
	}
}

// A group of three reports two peers for every member; a disabled twin is
// inert and a distinct expression is not a conflict.
func TestComputeRoutingWarnings_RuleOverlap_GroupAndInert(t *testing.T) {
	models := []RoutingMapModel{model("live", true, nil)}
	expr := "model_requested == 'x'"
	group := []RoutingMapRule{
		{ID: "g1", MatchExpr: expr, TargetModel: "live", Priority: 1, Enabled: true},
		{ID: "g2", MatchExpr: expr, TargetModel: "live", Priority: 2, Enabled: true},
		{ID: "g3", MatchExpr: expr, TargetModel: "live", Priority: 3, Enabled: true},
		{ID: "off", MatchExpr: expr, TargetModel: "live", Priority: 4, Enabled: false},
		{ID: "solo", MatchExpr: "model_requested == 'y'", TargetModel: "live", Priority: 5, Enabled: true},
	}
	got := overlapWarnings(computeRoutingWarnings(models, nil, group))
	want := []RoutingMapWarning{
		{Code: WarnRuleOverlap, Scope: "rule", Source: "g1", PeerCount: 2, Message: overlapMsg("g1", 2)},
		{Code: WarnRuleOverlap, Scope: "rule", Source: "g2", PeerCount: 2, Message: overlapMsg("g2", 2)},
		{Code: WarnRuleOverlap, Scope: "rule", Source: "g3", PeerCount: 2, Message: overlapMsg("g3", 2)},
	}
	if len(got) != len(want) {
		t.Fatalf("rule_overlap warnings = %d, want %d (g1,g2,g3 only): %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("rule_overlap[%d]\n got %+v\nwant %+v", i, got[i], want[i])
		}
	}
}

// The wire shape of an overlap warning is the source rule and a peer count,
// never a target. Rule ids are UUIDs and model names are free text, so a
// peer rule id sent as `target` would be read as a model name: here a live
// model IS named after the peer rule, and the warning must still give a
// client no target to look up.
func TestComputeRoutingWarnings_RuleOverlap_WireShape(t *testing.T) {
	const (
		source = "ab0a416b-305f-4986-a726-8a9bc392cb62"
		peer   = "f6fe0f92-2ce0-4d50-89ff-f5a770235bc9"
	)
	models := []RoutingMapModel{model(peer, true, nil)}
	rules := []RoutingMapRule{
		{ID: source, MatchExpr: "model_requested == 'm'", TargetModel: peer, Enabled: true},
		{ID: peer, MatchExpr: "model_requested == 'm'", TargetModel: peer, Enabled: true},
	}
	got := overlapWarnings(computeRoutingWarnings(models, nil, rules))
	require.Len(t, got, 2)
	assert.Equal(t, source, got[0].Source)
	raw, err := json.Marshal(got[0])
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	assert.Equal(t, []string{"code", "message", "peer_count", "scope", "source"}, slices.Sorted(maps.Keys(fields)), "wire shape %s", raw)
	assert.Equal(t, "1", string(fields["peer_count"]), "wire shape %s", raw)
}

// A large overlapping group costs the map linear bytes: one bounded warning
// per rule. The budget is a round figure well above one rule id plus one
// sentence, and far below any list of the group's ids.
func TestComputeRoutingWarnings_RuleOverlap_ScaleIsLinear(t *testing.T) {
	const (
		group           = 1000
		maxWarningBytes = 512
	)
	expr := "model_requested == 'm'"
	rules := make([]RoutingMapRule, 0, group)
	for i := range group {
		rules = append(rules, RoutingMapRule{ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i), MatchExpr: expr, TargetModel: "live", Enabled: true})
	}
	got := overlapWarnings(computeRoutingWarnings([]RoutingMapModel{model("live", true, nil)}, nil, rules))
	require.Len(t, got, group)
	payload, err := json.Marshal(got)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(payload), group*maxWarningBytes, "%d rules serialize %d warning bytes", group, len(payload))
	assertBoundedOverlap(t, got, group-1, maxWarningBytes)
}

// assertBoundedOverlap checks every warning of one overlapping group: it
// reports the group's peer count and serializes within the byte budget.
func assertBoundedOverlap(t *testing.T, ws []RoutingMapWarning, peers, maxBytes int) {
	t.Helper()
	for _, w := range ws {
		assert.Equal(t, peers, w.PeerCount, "warning %+v", w)
		one, err := json.Marshal(w)
		require.NoError(t, err)
		assert.LessOrEqual(t, len(one), maxBytes, "warning %+v", w)
	}
}

func TestComputeRoutingWarnings_CleanMapHasNoWarnings(t *testing.T) {
	models := []RoutingMapModel{model("m1", true, nil, "m2"), model("m2", true, nil)}
	ws := computeRoutingWarnings(models, []RoutingMapAlias{{Alias: "a", TargetModel: "m1"}}, []RoutingMapRule{{ID: "r", TargetModel: "m2", Enabled: true}})
	if len(ws) != 0 {
		t.Fatalf("clean map produced warnings: %+v", ws)
	}
}

func TestGetRoutingMap_NilDBErrors(t *testing.T) {
	s := newForTest(nil, slog.Default(), nil)
	if _, err := s.GetRoutingMap(context.Background(), "org-1"); err == nil {
		t.Fatal("nil db must error")
	}
}

func TestGroupProviderHealth_GroupsAndSorts(t *testing.T) {
	ts := timeNowPtr()
	rows := []ProviderHealthModelRow{
		{Provider: "b-provider", Model: "b1", Requests: 10, Errors: 1, P50Ms: 100, P95Ms: 200, LastError: "boom", LastErrorA: ts},
		{Provider: "a-provider", Model: "a1", Requests: 30, Errors: 3},
		{Provider: "", Model: "mystery", Requests: 5, Errors: 0},
		{Provider: "a-provider", Model: "a2", Requests: 20, Errors: 0},
	}
	got := groupProviderHealth(rows)
	if len(got) != 3 {
		t.Fatalf("providers = %d, want 3: %+v", len(got), got)
	}
	// Sorted by request volume desc: a-provider (50), b-provider (10), unknown (5).
	if got[0].Provider != "a-provider" || got[1].Provider != "b-provider" || got[2].Provider != "unknown" {
		t.Fatalf("provider order = %s,%s,%s", got[0].Provider, got[1].Provider, got[2].Provider)
	}
	if got[0].Requests != 50 || got[0].Errors != 3 {
		t.Errorf("a-provider aggregate = %d/%d, want 50 req / 3 err", got[0].Requests, got[0].Errors)
	}
	if got[0].ErrorRate != 0.06 {
		t.Errorf("a-provider error rate = %v, want 0.06", got[0].ErrorRate)
	}
	if len(got[0].Models) != 2 || got[0].Models[0].Model != "a1" || got[0].Models[0].ErrorRate != 0.1 {
		t.Errorf("a-provider models = %+v", got[0].Models)
	}
	if got[2].Models[0].Model != "mystery" {
		t.Errorf("unregistered model must land under unknown: %+v", got[2])
	}
}

func TestGroupProviderHealth_EmptyIsHonestEmpty(t *testing.T) {
	got := groupProviderHealth(nil)
	if got == nil || len(got) != 0 {
		t.Fatalf("grouping no rows = %#v, want empty non-nil slice", got)
	}
}
