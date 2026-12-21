package carbon_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/carbon"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// Only the package clause can differ from the legacy pack at 8a0e096b816bc768577ba0a31f5030e5a28e45ed.
func TestLegacyOracleBytes(t *testing.T) {
	data, err := os.ReadFile("legacy_oracle_test.go")
	require.NoError(t, err)
	clause, rest, ok := bytes.Cut(data, []byte("\n"))
	require.True(t, ok)
	require.Equal(t, "package carbon_test", string(clause))
	require.Equal(t, "e3be51a79e875f16cb26bdb82f8a94acbccdc6a101760bd1e0fc80374dccd373",
		fmt.Sprintf("%x", sha256.Sum256(append([]byte("package carbon\n"), rest...))))
}

func TestProfileParityDecisions(t *testing.T) {
	p, legacy := carbon.New(), New()
	require.Equal(t, carbon.ResidencyRule(DefaultRules()), carbon.DefaultRules())
	require.Equal(t, legacy.DefaultRules(), p.DefaultRules())
	require.Equal(t, legacy.ID(), p.ID())
	require.Equal(t, legacy.Region(), p.Region())
	require.Equal(t, legacy.Name(), p.Name())
	require.Equal(t, legacy.Description(), p.Description())
	us := &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}}
	assertDecision(t, p, legacy, "US", nil, `model region "US" not allowed`)
	assertDecision(t, p, legacy, "GLOBAL", nil, "")
	assertDecision(t, p, legacy, "US", us, "")
	assertDecision(t, p, legacy, "GLOBAL", us, `model region "GLOBAL" not allowed`)
}

func TestProfileParityRuleReplacement(t *testing.T) {
	p, legacy := carbon.New(), New()
	rules := ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}, CrossBorderAllowed: true}
	p.SetRules(carbon.ResidencyRule(rules))
	legacy.SetRules(rules)
	require.Equal(t, legacy.DefaultRules(), p.DefaultRules())
	assertDecision(t, p, legacy, "US", nil, "")
	conflict := &policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"GLOBAL"}, AllowedModelFamilies: []string{"other"},
		DataResidency: "US", BlacklistedCountries: []policy.Region{"GLOBAL"},
	}
	assertDecision(t, p, legacy, "US", conflict, `model region "US" not allowed`)
	assertDecision(t, p, legacy, "GLOBAL", conflict, "")
	assertDecision(t, p, legacy, "GLOBAL", &policy.ResidencyRule{}, "")
	assertDecision(t, p, legacy, "GLOBAL", nil, `model region "GLOBAL" not allowed`)
}

type evaluator interface {
	Evaluate(context.Context, policy.EvalContext, *policy.ResidencyRule) policy.Decision
}

func assertDecision(t *testing.T, p, legacy evaluator, region policy.Region, override *policy.ResidencyRule, violation string) {
	t.Helper()
	want := policy.Decision{Allowed: violation == "", Region: "GLOBAL", PackID: "carbon_brsr"}
	if violation != "" {
		want.Violations = []string{violation}
	}
	in := policy.EvalContext{ModelRegion: region, UpstreamFamily: "ignored"}
	require.Equal(t, want, legacy.Evaluate(t.Context(), in, override))
	require.Equal(t, want, p.Evaluate(t.Context(), in, override))
}

func TestProfileParityEstimates(t *testing.T) {
	p, legacy := carbon.New(), New()
	for _, tc := range []struct {
		prompt string
		want   int
	}{{"", 0}, {"abc", 0}, {"éé", 1}} {
		require.Equal(t, tc.want, EstimateTokens(tc.prompt))
		require.Equal(t, tc.want, carbon.EstimateTokens(tc.prompt))
	}
	for _, tc := range []struct {
		model string
		units int
		want  float64
	}{{"missing", 0, 50}, {"gpt-4o", 100_000, 5}} {
		require.InDelta(t, tc.want, legacy.EstimateGrams(tc.model, tc.units), 0)
		require.InDelta(t, tc.want, p.EstimateGrams(tc.model, tc.units), 0)
	}
	require.Equal(t, carbon.EmissionFactor{}, p.GetFactor("missing"))
}

func TestProfileParityFactorOverwrite(t *testing.T) {
	p, legacy := carbon.New(), New()
	for _, tc := range []struct{ rate, grams float64 }{{20, 2}, {0, 50}} {
		p.SetFactor("gpt-4o", "replacement", tc.rate)
		legacy.SetFactor("gpt-4o", "replacement", tc.rate)
		require.Equal(t, carbon.EmissionFactor{Model: "gpt-4o", Provider: "replacement", GramsPer1M: tc.rate}, p.GetFactor("gpt-4o"))
		require.InDelta(t, tc.grams, legacy.EstimateGrams("gpt-4o", 100_000), 0)
		require.InDelta(t, tc.grams, p.EstimateGrams("gpt-4o", 100_000), 0)
	}
	require.InDelta(t, 50.0, p.EstimateGrams("gpt-4o", 0), 0)
}

func TestProfileParityBudgetRemap(t *testing.T) {
	p, legacy := carbon.New(), New()
	in := verticals.Request{ModelRequested: "gpt-4o", Prompt: strings.Repeat("x", 400_000)}
	for _, tc := range []struct {
		org   string
		limit float64
		want  verticals.Response
	}{
		{"org-a", 1, verticals.Response{Model: "claude-haiku", Prompt: in.Prompt, Metadata: remapMetadata("claude-haiku")}},
		{"org-b", 1000, verticals.Response{Model: "gpt-4o", Prompt: in.Prompt}},
		{"org-a", 5, verticals.Response{Model: "gpt-4o", Prompt: in.Prompt}},
	} {
		in.OrgID = tc.org
		if tc.org == "org-a" {
			p.SetBudget(tc.org, tc.limit)
			legacy.SetBudget(tc.org, tc.limit)
		}
		assertTransform(t, legacy, in, tc.want)
		assertTransform(t, p, in, tc.want)
		require.Equal(t, carbon.Budget{LimitGrams: tc.limit}, p.GetBudget(tc.org))
		require.Equal(t, carbon.Budget(legacy.GetBudget(tc.org)), p.GetBudget(tc.org))
	}
}

func remapMetadata(model string) map[string]string {
	return map[string]string{"carbon_remapped": "true", "original_model": model, "budget_limit_grams": "1.00", "current_usage_grams": "5.00"}
}

type transformer interface {
	Transform(context.Context, verticals.Request) (context.Context, verticals.Response, error)
}

func assertTransform(t *testing.T, p transformer, in verticals.Request, want verticals.Response) {
	t.Helper()
	ctx := t.Context()
	gotCtx, got, err := p.Transform(ctx, in)
	require.NoError(t, err)
	require.Same(t, ctx, gotCtx)
	require.Equal(t, want, got)
}

func TestProfileParityNoEligibleAlternative(t *testing.T) {
	p, legacy := carbon.New(), New()
	p.SetBudget("org-a", 1)
	legacy.SetBudget("org-a", 1)
	for model, f := range legacy.factors {
		if model != "gpt-4o" {
			p.SetFactor(model, f.Provider, 35)
			legacy.SetFactor(model, f.Provider, 35)
		}
	}
	in := verticals.Request{OrgID: "org-a", ModelRequested: "gpt-4o", Prompt: strings.Repeat("x", 400_000)}
	want := verticals.Response{Model: in.ModelRequested, Prompt: in.Prompt}
	assertTransform(t, legacy, in, want)
	assertTransform(t, p, in, want)
}

func TestProfileParityMissingCurrentFactor(t *testing.T) {
	p, legacy := carbon.New(), New()
	p.SetBudget("org-a", 1)
	legacy.SetBudget("org-a", 1)
	in := verticals.Request{OrgID: "org-a", ModelRequested: "missing"}
	metadata := remapMetadata("claude-haiku")
	metadata["current_usage_grams"] = "50.00"
	want := verticals.Response{Model: "claude-haiku", Metadata: metadata}
	assertTransform(t, legacy, in, want)
	assertTransform(t, p, in, want)
}

func TestProfileEmptyModelUsesPinnedFallback(t *testing.T) {
	const pin = "2469bdc934cdac84d862acf85963889db00adf924d9209a3f1953b6b0f24f012"
	dir := os.Getenv("YABANIN_VERTICAL_ASSETS")
	p, err := carbon.Load(dir, pin)
	require.NoError(t, err)
	raw, err := profile.Load(dir, "carbon_brsr", "GLOBAL", pin)
	require.NoError(t, err)
	program, err := raw.Program()
	require.NoError(t, err)
	legacy := New()
	p.SetBudget("org-a", 1)
	legacy.SetBudget("org-a", 1)
	require.NoError(t, program.SetBudget("org-a", profile.Budget{Limit: 1}))
	in := verticals.Request{OrgID: "org-a", Prompt: "text"}
	metadata := remapMetadata("claude-haiku")
	metadata["current_usage_grams"] = "50.00"
	want := verticals.Response{Model: "claude-haiku", Prompt: "text", Metadata: metadata}
	assertTransform(t, legacy, in, want)
	assertTransform(t, p, in, want)
	got, counts, err := program.TransformWithCounts(t.Context(), in)
	require.NoError(t, err)
	require.Empty(t, counts)
	require.Equal(t, want, got)
}

func TestProfileParityExistingMetadata(t *testing.T) {
	p, legacy := carbon.New(), New()
	p.SetBudget("org-a", 1)
	legacy.SetBudget("org-a", 1)
	for _, pack := range []transformer{legacy, p} {
		in := verticals.Request{OrgID: "org-a", ModelRequested: "gpt-4o", Prompt: strings.Repeat("x", 400_000),
			Metadata: map[string]string{"keep": "yes", "original_model": "old"}}
		want := remapMetadata("claude-haiku")
		want["keep"] = "yes"
		assertTransform(t, pack, in, verticals.Response{Model: "claude-haiku", Prompt: in.Prompt, Metadata: want})
		require.Equal(t, want, in.Metadata)
	}
}

func TestProfileParityBudgetReset(t *testing.T) {
	p, legacy := carbon.New(), New()
	legacy.budgets["org-a"] = Budget{LimitGrams: 3, UsedGrams: 2, DaysRemaining: 6}
	carbon.SeedBudgetForTest(t, p, "org-a", carbon.Budget(legacy.budgets["org-a"]))
	require.Equal(t, carbon.Budget(legacy.GetBudget("org-a")), p.GetBudget("org-a"))
	p.SetBudget("org-a", 1)
	legacy.SetBudget("org-a", 1)
	require.Equal(t, carbon.Budget{LimitGrams: 1}, p.GetBudget("org-a"))
	require.Equal(t, carbon.Budget(legacy.GetBudget("org-a")), p.GetBudget("org-a"))
}

func TestProfileParityIsolatedState(t *testing.T) {
	p, fresh, legacy := carbon.New(), carbon.New(), New()
	p.SetBudget("org-a", 1)
	p.SetFactor("gpt-4o", "changed", 0)
	require.Equal(t, carbon.Budget{LimitGrams: 1000}, fresh.GetBudget("org-a"))
	require.InDelta(t, 0.0, p.GetFactor("gpt-4o").GramsPer1M, 0)
	for model, factor := range legacy.factors {
		require.Equal(t, carbon.EmissionFactor(factor), fresh.GetFactor(model))
		require.Equal(t, carbon.EmissionFactor(factor), carbon.New().GetFactor(model))
	}
}

func TestProfileParityReportBytes(t *testing.T) {
	p, legacy := carbon.New(), New()
	assertReportBytes(t, p, legacy, "org-a", "0.0000")
	for org, usage := range map[string]float64{"org-a": 12.5, "org-b": 7.25} {
		legacy.budgets[org] = Budget{UsedGrams: usage}
		carbon.SeedBudgetForTest(t, p, org, carbon.Budget{UsedGrams: usage})
	}
	assertReportBytes(t, p, legacy, "org-a", "0.0000")
	assertReportBytes(t, p, legacy, "", "19.7500")
	assertReportBytes(t, p, legacy, "all", "19.7500")
	legacy.budgets["org-a"] = Budget{UsedGrams: 0.03125}
	legacy.SetBudget("org-b", 0)
	carbon.SeedBudgetForTest(t, p, "org-a", carbon.Budget{UsedGrams: 0.03125})
	p.SetBudget("org-b", 0)
	assertReportBytes(t, p, legacy, "", "0.0312")
	assertReportBytes(t, p, legacy, "all", "0.0312")
}

func assertReportBytes(t *testing.T, p *carbon.Pack, legacy *Pack, org, total string) {
	t.Helper()
	want := `{"vertical":"carbon","org_id":"` + org + `","from":"F","until":"U","total_gco2e_grams":` + total + `,"status":"experimental","data":"in_memory_estimates"}`
	for _, mode := range []string{"saas", "onprem"} {
		before, err := legacy.Report(t.Context(), org, "F", "U", mode)
		require.NoError(t, err)
		require.Equal(t, want, string(before))
		after, err := p.Report(t.Context(), org, "F", "U", mode)
		require.NoError(t, err)
		require.Equal(t, want, string(after))
	}
}

func TestProfileReportAccumulatesBySortedBudgetKey(t *testing.T) {
	for _, tc := range []struct {
		largeKey, total string
	}{
		{"a", "9007199254740992.0000"}, // Each trailing 1 rounds away at 2^53.
		{"z", "9007199254740994.0000"}, // 1 + 1 is exact before adding 2^53.
	} {
		t.Run(tc.largeKey, func(t *testing.T) {
			p := carbon.New()
			// Usage is injected because the public carbon API cannot increment it.
			carbon.SeedBudgetForTest(t, p, "b", carbon.Budget{UsedGrams: 1})
			carbon.SeedBudgetForTest(t, p, tc.largeKey, carbon.Budget{UsedGrams: 1 << 53})
			carbon.SeedBudgetForTest(t, p, "c", carbon.Budget{UsedGrams: 1})
			want := `{"vertical":"carbon","org_id":"all","from":"F","until":"U","total_gco2e_grams":` + tc.total + `,"status":"experimental","data":"in_memory_estimates"}`
			for range 16 {
				got, err := p.Report(t.Context(), "all", "F", "U", "")
				require.NoError(t, err)
				require.Equal(t, want, string(got))
			}
		})
	}
}

func TestProfileParityNonFiniteReport(t *testing.T) {
	for _, tc := range []struct {
		value float64
		text  string
	}{{math.NaN(), "NaN"}, {math.Inf(1), "+Inf"}, {math.Inf(-1), "-Inf"}} {
		t.Run(tc.text, func(t *testing.T) {
			legacy := New()
			legacy.budgets["org-a"] = Budget{UsedGrams: tc.value}
			before, oldErr := legacy.Report(t.Context(), "all", "F", "U", "")
			require.Nil(t, before)
			var oldMarshal *json.MarshalerError
			require.ErrorAs(t, oldErr, &oldMarshal)
			err := carbon.AdaptReportErrorForTest(tc.value)
			var newMarshal *json.MarshalerError
			require.ErrorAs(t, err, &newMarshal)
			// The v2-backed oracle encoder can surface a pointer to the legacy marshaler type.
			oldType := oldMarshal.Type
			if oldType.Kind() == reflect.Pointer {
				oldType = oldType.Elem()
			}
			require.Equal(t, reflect.Float64, oldType.Kind())
			require.Equal(t, reflect.Float64, newMarshal.Type.Kind())
			require.Equal(t, "carbon.reportGrams", newMarshal.Type.String())
			require.EqualError(t, newMarshal.Err, "carbon report total is not finite: "+tc.text)
			require.Equal(t, oldMarshal.Err.Error(), newMarshal.Err.Error())
			require.EqualError(t, err, "json: error calling MarshalJSON for type carbon.reportGrams: carbon report total is not finite: "+tc.text)
		})
	}
}
