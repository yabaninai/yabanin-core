package toolpolicy

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type cancellingFreshLoader struct {
	cancel context.CancelFunc
}

func (l cancellingFreshLoader) ListEnabled(context.Context, string) ([]Policy, error) {
	l.cancel()
	return []Policy{pol("exact", "ag-1", "search", ActionAllow, 0)}, nil
}

func TestDecideFreshDoesNotPublishAllowAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	engine := NewEngine(cancellingFreshLoader{cancel}, time.Hour)
	d, err := engine.DecideFresh(ctx, "org-1", "ag-1", "knowledge", "search", nil)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, d.Allowed)
}

func TestDecideFreshUsesCurrentPolicyAndExactGuardRules(t *testing.T) {
	loader := &memLoader{policies: []Policy{
		pol("exact", "ag-1", "search", ActionAllow, 0),
		pol("wide", "*", "*", ActionAllow, 0),
	}}
	engine := NewEngine(loader, time.Hour)
	ctx := t.Context()
	args := json.RawMessage(`{"q":"blocked"}`)
	require.False(t, engine.GuardArgs(ctx, "org-1", "ag-1", "knowledge", "search", args).Denied)
	d, err := engine.DecideFresh(ctx, "org-1", "ag-1", "knowledge", "search", args)
	require.NoError(t, err)
	require.True(t, d.Allowed)
	require.NotEmpty(t, d.Revision)
	slices.Reverse(loader.policies)
	same, err := engine.DecideFresh(ctx, "org-1", "ag-1", "knowledge", "search", args)
	require.NoError(t, err)
	require.Equal(t, d.Revision, same.Revision)
	loader.policies[0].Rules = json.RawMessage(`{"args":{"deny_regex":["blocked"]},"result":{"deny_regex":["private"],"mode":"deny"}}`)
	denied, err := engine.DecideFresh(ctx, "org-1", "ag-1", "knowledge", "search", args)
	require.NoError(t, err)
	require.False(t, denied.Allowed)
	require.NotEqual(t, d.Revision, denied.Revision)
	require.False(t, engine.GuardArgs(ctx, "org-1", "ag-1", "knowledge", "search", args).Denied)
	allowed, err := engine.DecideFresh(ctx, "org-1", "ag-1", "knowledge", "search", nil)
	require.NoError(t, err)
	require.True(t, allowed.Allowed)
	require.Equal(t, denied.Revision, allowed.Revision)
	loader.policies = nil
	require.Equal(t, ResultDeny, allowed.GuardResult(json.RawMessage(`{"content":"private"}`)).Action)
	loader.err = errors.New("loader offline")
	unavailable, err := engine.DecideFresh(ctx, "org-1", "ag-1", "knowledge", "search", nil)
	require.ErrorIs(t, err, loader.err)
	require.False(t, unavailable.Allowed)
}

func TestDecideFreshInvalidRulesFailClosed(t *testing.T) {
	policy := pol("exact", "ag-1", "search", ActionAllow, 0)
	policy.Rules = json.RawMessage(`{"args":{"deny_regex":["["]},"fail":"open"}`)
	engine := NewEngine(&memLoader{policies: []Policy{policy}}, time.Hour)
	d, err := engine.DecideFresh(t.Context(), "org-1", "ag-1", "knowledge", "search", nil)
	require.Error(t, err)
	require.False(t, d.Allowed)
	require.Empty(t, d.Revision)
}

func TestDecideFreshBoundedArgumentNumbers(t *testing.T) {
	// maxArgumentNumber is the 1,024-byte token limit and the ±1,024 exponent
	// limit: an argument number exactly at either bound stays exact, one step
	// beyond fails closed.
	atTokenLimit := strings.Repeat("9", maxArgumentNumber)
	beyondTokenLimit := strings.Repeat("9", maxArgumentNumber+1)
	for _, tc := range []struct {
		name string
		args string
		want any
		err  string
	}{
		{"syntactically broken arguments", `{"q":`,
			nil, "invalid or ambiguous call arguments"},
		{"number token at the byte limit", `{"q":` + atTokenLimit + `}`,
			map[string]any{"q": json.Number(atTokenLimit)}, ""},
		{"number token beyond the byte limit", `{"q":` + beyondTokenLimit + `}`,
			nil, "number exceeds exact evaluation limits"},
		{"bounded number inside an array", `{"q":[1,2]}`,
			map[string]any{"q": []any{json.Number("1"), json.Number("2")}}, ""},
		{"unbounded number inside an array", `{"q":[1e1025]}`,
			nil, "number exceeds exact evaluation limits"},
		{"positive exponent at the limit", `{"q":1e1024}`,
			map[string]any{"q": json.Number("1e1024")}, ""},
		{"positive exponent beyond the limit", `{"q":1e1025}`,
			nil, "number exceeds exact evaluation limits"},
		{"negative exponent at the limit", `{"q":1e-1024}`,
			map[string]any{"q": json.Number("1e-1024")}, ""},
		{"negative exponent beyond the limit", `{"q":1e-1025}`,
			nil, "number exceeds exact evaluation limits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, err := decodeFreshArgs([]byte(tc.args))
			if tc.err != "" {
				require.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, value)
		})
	}
}

func TestDecideFreshRejectsMissingEngineScopeAndArgs(t *testing.T) {
	var missing *Engine
	_, err := missing.DecideFresh(t.Context(), "org-1", "ag-1", "knowledge", "search", nil)
	require.ErrorContains(t, err, "fresh decision requires a loader")

	loader := &memLoader{policies: []Policy{pol("exact", "ag-1", "search", ActionAllow, 0)}}
	engine := NewEngine(loader, time.Hour)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = engine.DecideFresh(ctx, "org-1", "ag-1", "knowledge", "search", nil)
	require.ErrorIs(t, err, context.Canceled)

	_, err = engine.DecideFresh(t.Context(), "org-1", "", "knowledge", "search", nil)
	require.ErrorContains(t, err, "concrete call scope")

	_, err = engine.DecideFresh(t.Context(), "org-1", "ag-1", "knowledge", "search", json.RawMessage(`{"q":`))
	require.ErrorContains(t, err, "invalid or ambiguous call arguments")
}

func TestDecideFreshCompileGuards(t *testing.T) {
	match := func(name, subject, action, org string) Policy {
		return Policy{OrgID: org, Name: name, Subject: subject, Tool: "search",
			Action: action, Priority: 0, Enabled: true}
	}
	ctx := t.Context()

	// A policy that does not match the call is skipped, never compiled.
	skipped := &memLoader{policies: []Policy{
		match("allow", "ag-1", ActionAllow, "org-1"),
		match("other-subject", "someone-else", ActionAllow, "org-1"),
	}}
	d, err := NewEngine(skipped, time.Hour).DecideFresh(ctx, "org-1", "ag-1", "knowledge", "search", nil)
	require.NoError(t, err)
	require.True(t, d.Allowed)

	// A matching policy that belongs to another organization is a
	// configuration error, not a silent mismatch.
	foreign := &memLoader{policies: []Policy{match("foreign", "ag-1", ActionAllow, "org-2")}}
	_, err = NewEngine(foreign, time.Hour).DecideFresh(ctx, "org-1", "ag-1", "knowledge", "search", nil)
	require.ErrorContains(t, err, "invalid matching policy")

	// Two matching policies sharing one name are ambiguous once sorted.
	twins := &memLoader{policies: []Policy{
		match("twin", "ag-1", ActionAllow, "org-1"),
		match("twin", "ag-1", ActionDeny, "org-1"),
	}}
	_, err = NewEngine(twins, time.Hour).DecideFresh(ctx, "org-1", "ag-1", "knowledge", "search", nil)
	require.ErrorContains(t, err, "ambiguous matching policy names")
}

func TestDecideFreshAppliesCredentialModeAndDenies(t *testing.T) {
	ctx := t.Context()

	// A fresh deny decision stays denied and carries its revision.
	deny := &memLoader{policies: []Policy{pol("deny", "ag-1", "search", ActionDeny, 0)}}
	d, err := NewEngine(deny, time.Hour).DecideFresh(ctx, "org-1", "ag-1", "knowledge", "search", nil)
	require.NoError(t, err)
	require.False(t, d.Allowed)
	require.NotEmpty(t, d.Revision)

	// An allow decision surfaces the best matching policy's pinned
	// credential mode.
	service := &memLoader{policies: []Policy{
		{OrgID: "org-1", Name: "service", Subject: "ag-1", Tool: "search",
			Action: ActionAllow, Priority: 0, Enabled: true,
			Rules: json.RawMessage(`{"credential_mode":"service"}`)},
	}}
	d, err = NewEngine(service, time.Hour).DecideFresh(ctx, "org-1", "ag-1", "knowledge", "search", nil)
	require.NoError(t, err)
	require.True(t, d.Allowed)
	require.Equal(t, CredentialModeService, d.CredentialMode)
}

func TestDecideFreshFailsClosedOnUnencodableRules(t *testing.T) {
	// The rule bytes compile but cannot be re-encoded into the decision
	// revision, so the fresh evaluation fails closed instead of deciding
	// from an unreproducible snapshot.
	loader := &memLoader{policies: []Policy{
		{OrgID: "org-1", Name: "corrupt", Subject: "ag-1", Tool: "search",
			Action: ActionAllow, Priority: 0, Enabled: true,
			Rules: json.RawMessage(`{"args":{"deny_regex":["x"]}} trailing bytes`)},
	}}
	d, err := NewEngine(loader, time.Hour).DecideFresh(t.Context(), "org-1", "ag-1", "knowledge", "search", nil)
	require.ErrorContains(t, err, "cannot encode matching policies")
	require.False(t, d.Allowed)
}

func TestDecideFreshArgsDenyRegexFindingCap(t *testing.T) {
	// Deny-regex matches that saturate the per-check finding cap still
	// deny the call and stop scanning instead of buffering unbounded
	// findings.
	loader := &memLoader{policies: []Policy{
		{OrgID: "org-1", Name: "cap", Subject: "ag-1", Tool: "search",
			Action: ActionAllow, Priority: 0, Enabled: true,
			Rules: json.RawMessage(`{"args":{"deny_regex":["x"]}}`)},
	}}
	args := json.RawMessage(`{"q":"` + strings.Repeat("x", maxFindingsPerCheck+8) + `"}`)
	d, err := NewEngine(loader, time.Hour).DecideFresh(t.Context(), "org-1", "ag-1", "knowledge", "search", args)
	require.NoError(t, err)
	require.False(t, d.Allowed)
}
