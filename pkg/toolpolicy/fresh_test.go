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
		{"number token at the byte limit", `{"q":` + atTokenLimit + `}`,
			map[string]any{"q": json.Number(atTokenLimit)}, ""},
		{"number token beyond the byte limit", `{"q":` + beyondTokenLimit + `}`,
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
