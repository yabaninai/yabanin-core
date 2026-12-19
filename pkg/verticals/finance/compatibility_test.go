package finance_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/finance"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

func TestFinanceSetRulesStoresCopy(t *testing.T) {
	p, old := finance.New(), New()
	input := finance.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"IN"}, AllowedModelFamilies: []string{"openai"},
		BlacklistedCountries: []policy.Region{"US"},
	}
	p.SetRules(input)
	old.SetRules(ResidencyRule(input))
	input.AllowedJurisdictions[0] = "CN"
	input.AllowedModelFamilies[0] = "other"
	input.BlacklistedCountries[0] = "IN"
	require.Equal(t, policy.ResidencyRule(input), old.DefaultRules())
	require.Equal(t, policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"IN"}, AllowedModelFamilies: []string{"openai"},
		BlacklistedCountries: []policy.Region{"US"},
	}, p.DefaultRules())
}

func TestFinanceDefaultRulesReturnsCopy(t *testing.T) {
	p, old := finance.New(), New()
	for _, tc := range []struct {
		name string
		read func() policy.ResidencyRule
		rule *policy.ResidencyRule
	}{
		{"shipped method", p.DefaultRules, nil},
		{"shipped function", func() policy.ResidencyRule { return policy.ResidencyRule(finance.DefaultRules()) }, nil},
		{"instance override", p.DefaultRules, &policy.ResidencyRule{
			AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"custom"}, BlacklistedCountries: []policy.Region{"IN"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := policy.ResidencyRule(DefaultRules())
			if tc.rule != nil {
				want = *tc.rule
				p.SetRules(finance.ResidencyRule(want))
			}
			got := tc.read()
			got.AllowedJurisdictions[0] = "CN"
			got.AllowedModelFamilies[0] = "other"
			if tc.rule != nil {
				got.BlacklistedCountries[0] = "CA"
			}
			require.Equal(t, want, tc.read())
		})
	}
	legacyRules := old.DefaultRules()
	legacyRules.AllowedJurisdictions[0] = "CN"
	legacyRules.AllowedModelFamilies[0] = "other"
	require.Equal(t, legacyRules, old.DefaultRules())
}

func TestFinanceZeroValueUnavailable(t *testing.T) {
	assertUnavailable(t, &finance.Pack{})

	old := &Pack{}
	require.Equal(t, policy.ResidencyRule{}, old.DefaultRules())
	require.True(t, old.IsModelAllowed("model"))
	require.True(t, old.Evaluate(t.Context(), policy.EvalContext{}, nil).Allowed)
	require.Panics(t, func() { old.AddToAllowList("model") })
	in := verticals.Request{ModelRequested: "model", Prompt: "portfolio", Metadata: map[string]string{}}
	require.Panics(t, func() { _, _, _ = old.Transform(t.Context(), in) })
	require.Equal(t, approvalFlags(), in.Metadata)
}

func assertUnavailable(t *testing.T, p *finance.Pack) {
	t.Helper()
	require.Equal(t, finance.ID, p.ID())
	require.Equal(t, finance.RegionName, p.Region())
	require.Empty(t, p.Name())
	require.Empty(t, p.Description())
	require.Equal(t, policy.ResidencyRule{}, p.DefaultRules())
	p.SetRules(finance.ResidencyRule{DataResidency: "IN"})
	require.Equal(t, policy.ResidencyRule{}, p.DefaultRules())
	require.False(t, p.IsModelAllowed("model"))
	p.AddToAllowList("model")
	require.False(t, p.IsModelAllowed("model"))
	for _, override := range []*policy.ResidencyRule{nil, {}} {
		require.False(t, p.Evaluate(t.Context(), policy.EvalContext{}, override).Allowed)
	}
	for _, prompt := range []string{"hello", "portfolio"} {
		in := verticals.Request{ModelRequested: "model", Prompt: prompt, Metadata: map[string]string{"keep": "yes"}}
		ctx, out, err := p.Transform(t.Context(), in)
		require.Error(t, err)
		require.Same(t, t.Context(), ctx)
		require.Equal(t, verticals.Response{Deny: true}, out)
		require.Equal(t, map[string]string{"keep": "yes"}, in.Metadata)
	}
	report, err := p.Report(t.Context(), "org", "", "", "saas")
	require.Error(t, err)
	require.Nil(t, report)
}

func TestFinanceProfileLowercaseScanBudget(t *testing.T) {
	p := finance.New()
	require.Equal(t, "\u2C65", strings.ToLower("\u023A"))
	for _, tc := range []struct {
		name, model string
		repeats     int
		wantErr     error
		wantCount   string
	}{
		{"over scan limit", "too-long", 520_000, profile.ErrLimit, "0"},
		{"under scan limit", "allowed", 500_000, nil, "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// U+023A is two UTF-8 bytes; its lowercase U+2C65 is three.
			prompt := strings.Repeat("\u023A", tc.repeats) + " BASEL"
			in := verticals.Request{ModelRequested: tc.model, Prompt: prompt, Metadata: map[string]string{"keep": "yes"}}
			require.LessOrEqual(t, len(prompt)+len(tc.model), 1<<20)
			_, got, err := p.Transform(t.Context(), in)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Equal(t, verticals.Response{Deny: true}, got)
				require.Equal(t, map[string]string{"keep": "yes"}, in.Metadata)
			} else {
				require.NoError(t, err)
				want := map[string]string{"keep": "yes", "requires_approval": "true", "regulatory_decision": "true"}
				require.Equal(t, verticals.Response{Model: tc.model, Prompt: prompt, Metadata: want}, got)
				require.Equal(t, want, in.Metadata)
			}
			report, err := p.Report(t.Context(), "", "", "", "")
			require.NoError(t, err)
			require.Equal(t, `{"vertical":"finance","org_id":"","from":"","until":"","compliance":"rbi","pending_approvals":`+tc.wantCount+`}`, string(report))
		})
	}
}
