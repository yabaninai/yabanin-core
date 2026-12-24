package toolpolicy

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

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
