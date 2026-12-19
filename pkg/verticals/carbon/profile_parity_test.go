package carbon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
	"github.com/stretchr/testify/require"
)

func TestProfileParityDecisions(t *testing.T) {
	p, legacy := New(), legacyNew()
	defaults := legacyDefaultRules()
	require.Equal(t, defaults, DefaultRules())
	require.Equal(t, policy.ResidencyRule(defaults), p.DefaultRules())
	require.Equal(t, legacy.ID(), p.ID())
	require.Equal(t, legacy.Region(), p.Region())
	require.Equal(t, legacy.Name(), p.Name())
	require.Equal(t, legacy.Description(), p.Description())
	allow := policy.Decision{Allowed: true, Region: "GLOBAL", PackID: "carbon_brsr"}
	deny := policy.Decision{Region: "GLOBAL", PackID: "carbon_brsr", Violations: []string{`model region "US" not allowed`}}
	override := &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}, BlacklistedCountries: []policy.Region{"US"}}
	for _, tc := range []struct {
		region   policy.Region
		override *policy.ResidencyRule
		want     policy.Decision
	}{
		{"US", nil, deny}, {"GLOBAL", nil, allow}, {"US", override, allow},
		{"GLOBAL", override, policy.Decision{Region: "GLOBAL", PackID: "carbon_brsr", Violations: []string{`model region "GLOBAL" not allowed`}}},
		{"US", &policy.ResidencyRule{}, allow},
	} {
		in := policy.EvalContext{ModelRegion: tc.region, UpstreamFamily: "ignored"}
		require.Equal(t, tc.want, legacy.Evaluate(t.Context(), in, tc.override))
		require.Equal(t, tc.want, p.Evaluate(t.Context(), in, tc.override))
	}
	p.SetRules(ResidencyRule(*override))
	legacy.SetRules(ResidencyRule(*override))
	require.Equal(t, legacy.DefaultRules(), p.DefaultRules())
	require.Equal(t, allow, p.Evaluate(t.Context(), policy.EvalContext{ModelRegion: "US"}, nil))
	p.DefaultRules().AllowedJurisdictions[0] = "GLOBAL"
	require.Equal(t, deny, p.Evaluate(t.Context(), policy.EvalContext{ModelRegion: "US"}, nil))
}

func TestProfileParityEstimates(t *testing.T) {
	p, legacy := New(), legacyNew()
	for _, tc := range []struct {
		prompt string
		want   int
	}{{"", 0}, {"abc", 0}, {"éé", 1}} {
		require.Equal(t, tc.want, legacyEstimateTokens(tc.prompt))
		require.Equal(t, tc.want, EstimateTokens(tc.prompt))
	}
	for _, tc := range []struct {
		model string
		units int
		want  float64
	}{{"missing", 0, 50}, {"gpt-4o", 100_000, 5}, {"gpt-4o", -100_000, -5}} {
		require.Equal(t, tc.want, legacy.EstimateGrams(tc.model, tc.units))
		require.Equal(t, tc.want, p.EstimateGrams(tc.model, tc.units))
	}
	for _, rate := range []float64{20, 0, -2} {
		p.SetFactor("gpt-4o", "replacement", rate)
		legacy.SetFactor("gpt-4o", "replacement", rate)
		require.Equal(t, EmissionFactor{"gpt-4o", "replacement", rate}, p.GetFactor("gpt-4o"))
		require.Equal(t, legacy.EstimateGrams("gpt-4o", 100_000), p.EstimateGrams("gpt-4o", 100_000))
	}
	require.Equal(t, 50.0, p.EstimateGrams("gpt-4o", 0))
	require.Equal(t, EmissionFactor{}, p.GetFactor("missing"))
}

func TestProfileParityBudgetRemap(t *testing.T) {
	p, legacy := New(), legacyNew()
	in := verticals.Request{ModelRequested: "gpt-4o", Prompt: strings.Repeat("x", 400_000)}
	for _, tc := range []struct {
		org   string
		limit float64
		want  verticals.Response
	}{
		{"org-a", 1, verticals.Response{Model: "claude-haiku", Prompt: in.Prompt, Metadata: map[string]string{
			"carbon_remapped": "true", "original_model": "claude-haiku", "budget_limit_grams": "1.00", "current_usage_grams": "5.00",
		}}},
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
		require.Equal(t, Budget{LimitGrams: tc.limit}, p.GetBudget(tc.org))
		require.Equal(t, legacy.GetBudget(tc.org), p.GetBudget(tc.org))
	}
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

func TestProfileParitySubstitutionBoundaries(t *testing.T) {
	p, legacy := New(), legacyNew()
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
	for _, model := range []string{"a", "b"} {
		p.SetFactor(model, "ignored", 2)
		legacy.SetFactor(model, "ignored", 2)
	}
	assertAllowedMinimum(t, legacy, in)
	assertAllowedMinimum(t, p, in)
	require.Equal(t, "a", p.preferLowCarbon(in.ModelRequested))
}

func assertAllowedMinimum(t *testing.T, p transformer, in verticals.Request) {
	t.Helper()
	in.Metadata = map[string]string{"keep": "yes"}
	_, got, err := p.Transform(t.Context(), in)
	require.NoError(t, err)
	require.False(t, got.Deny)
	require.Contains(t, []string{"a", "b"}, got.Model)
	require.Equal(t, in.Prompt, got.Prompt)
	require.Equal(t, map[string]string{"keep": "yes", "carbon_remapped": "true", "original_model": got.Model,
		"budget_limit_grams": "1.00", "current_usage_grams": "5.00"}, got.Metadata)
	got.Metadata["write-through"] = "yes"
	require.Equal(t, "yes", in.Metadata["write-through"])
}

func TestProfileParityIsolatedState(t *testing.T) {
	p, legacy := New(), legacyNew()
	fresh := New()
	p.SetFactor("gpt-4o", "changed", -2)
	p.budgets["org-a"] = Budget{LimitGrams: 3, UsedGrams: 2, DaysRemaining: 6}
	legacy.budgets["org-a"] = p.budgets["org-a"]
	p.SetBudget("org-a", 1)
	legacy.SetBudget("org-a", 1)
	require.Equal(t, Budget{LimitGrams: 1}, p.GetBudget("org-a"))
	require.Equal(t, legacy.GetBudget("org-a"), p.GetBudget("org-a"))
	require.Equal(t, Budget{LimitGrams: 1000}, fresh.GetBudget("org-a"))
	for model, factor := range legacy.factors {
		require.Equal(t, factor, fresh.GetFactor(model))
	}
	require.Equal(t, EmissionFactor{"gpt-4o", "openai", 50}, New().GetFactor("gpt-4o"))
	assertTransform(t, fresh, verticals.Request{OrgID: "org-a", ModelRequested: "gpt-4o", Prompt: "text"},
		verticals.Response{Model: "gpt-4o", Prompt: "text"})
}

func TestProfileParityLegacyCostEdges(t *testing.T) {
	p, legacy := New(), legacyNew()
	key := strings.Repeat("k", 513)
	p.SetFactor(key, "", math.Inf(1))
	legacy.SetFactor(key, "", math.Inf(1))
	require.Equal(t, legacy.GetFactor(key), p.GetFactor(key))
	require.True(t, math.IsNaN(p.EstimateGrams(key, 0)))
	p.SetBudget("org", math.Inf(-1))
	legacy.SetBudget("org", math.Inf(-1))
	for _, x := range []interface {
		transformer
		SetFactor(string, string, float64)
		GetBudget(string) Budget
	}{p, legacy} {
		require.Equal(t, Budget{LimitGrams: math.Inf(-1)}, x.GetBudget("org"))
		x.SetFactor("negative", "", -1)
		assertTransform(t, x, verticals.Request{OrgID: "org", ModelRequested: "gpt-4o"},
			verticals.Response{Model: "negative", Metadata: map[string]string{
				"carbon_remapped": "true", "original_model": "negative", "budget_limit_grams": "-Inf", "current_usage_grams": "0.00",
			}})
	}
}

func TestProfileParityReportBytes(t *testing.T) {
	p, legacy := New(), legacyNew()
	p.budgets["org-a"] = Budget{UsedGrams: 12.5}
	p.budgets["org-b"] = Budget{UsedGrams: 7.25}
	maps.Copy(legacy.budgets, p.budgets)
	for _, tc := range []struct{ org, total string }{{"org-a", "0.0000"}, {"", "19.7500"}, {"all", "19.7500"}} {
		assertReportBytes(t, p, legacy, tc.org, tc.total)
	}
	p.budgets["org-a"] = Budget{UsedGrams: 0.03125}
	delete(p.budgets, "org-b")
	legacy.budgets = maps.Clone(p.budgets)
	assertReportBytes(t, p, legacy, "all", "0.0312")
}

func assertReportBytes(t *testing.T, p *Pack, legacy *legacyPack, org, total string) {
	t.Helper()
	want := `{"vertical":"carbon","org_id":"` + org + `","from":"F","until":"U","total_gco2e_grams":` + total + `,"status":"experimental","data":"in_memory_estimates"}`
	before, err := legacy.Report(t.Context(), org, "F", "U", "old")
	require.NoError(t, err)
	require.Equal(t, want, string(before))
	after, err := p.Report(t.Context(), org, "F", "U", "new")
	require.NoError(t, err)
	require.Equal(t, want, string(after))
}

func TestProfileParityNonFiniteReport(t *testing.T) {
	for _, tc := range []struct {
		value float64
		text  string
	}{{math.NaN(), "NaN"}, {math.Inf(1), "+Inf"}, {math.Inf(-1), "-Inf"}} {
		p, legacy := New(), legacyNew()
		p.budgets["org-a"] = Budget{UsedGrams: tc.value}
		maps.Copy(legacy.budgets, p.budgets)
		assertReportBytes(t, p, legacy, "org-a", "0.0000")
		before, oldErr := legacy.Report(t.Context(), "all", "F", "U", "")
		after, err := p.Report(t.Context(), "all", "F", "U", "")
		require.Nil(t, before)
		require.Nil(t, after)
		var oldMarshal, newMarshal *json.MarshalerError
		require.ErrorAs(t, oldErr, &oldMarshal)
		require.ErrorAs(t, err, &newMarshal)
		require.Equal(t, "carbon.reportGrams", newMarshal.Type.String())
		require.EqualError(t, newMarshal.Err, "carbon report total is not finite: "+tc.text)
		require.Equal(t, oldMarshal.Err.Error(), newMarshal.Err.Error())
		require.EqualError(t, err, "json: error calling MarshalJSON for type carbon.reportGrams: carbon report total is not finite: "+tc.text)
	}
}

func TestProfilePinControls(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(os.Getenv("YABANIN_VERTICAL_ASSETS"), ID+".json"))
	require.NoError(t, err)
	dir := t.TempDir()
	path := filepath.Join(dir, ID+".json")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	p, err := Load(dir, shippedDigest)
	require.NoError(t, err)
	require.Equal(t, shippedDigest, p.Digest())
	require.NoError(t, os.Remove(path))
	assertLoadError(t, dir, shippedDigest, profile.ErrUnavailable)
	require.Equal(t, "Carbon Emissions Tracking", p.Name())
	tampered := append(data, ' ')
	require.NoError(t, os.WriteFile(path, tampered, 0o600))
	assertLoadError(t, dir, shippedDigest, profile.ErrDigestMismatch)
	assertLoadError(t, dir, fmt.Sprintf("%x", sha256.Sum256(tampered)), profile.ErrCapability)
	wrong := []byte(strings.Replace(string(data), `"pack_id": "carbon_brsr"`, `"pack_id": "wrong_pack"`, 1))
	require.NotEqual(t, data, wrong)
	require.NoError(t, os.WriteFile(path, wrong, 0o600))
	assertLoadError(t, dir, fmt.Sprintf("%x", sha256.Sum256(wrong)), profile.ErrInvalid)
}

func assertLoadError(t *testing.T, dir, digest string, want error) {
	t.Helper()
	p, err := Load(dir, digest)
	require.ErrorIs(t, err, want)
	require.Nil(t, p)
}

func TestProfileMissingShippedAsset(t *testing.T) {
	t.Setenv("YABANIN_VERTICAL_ASSETS", t.TempDir())
	p := New()
	require.Empty(t, p.Digest())
	require.False(t, p.Evaluate(t.Context(), policy.EvalContext{ModelRegion: "GLOBAL"}, nil).Allowed)
	_, resp, err := p.Transform(t.Context(), verticals.Request{})
	require.True(t, resp.Deny)
	require.ErrorIs(t, err, profile.ErrUnavailable)
	data, err := p.Report(t.Context(), "all", "", "", "")
	require.Nil(t, data)
	require.ErrorIs(t, err, profile.ErrUnavailable)
	prior := shippedEstimator
	shippedEstimator = sync.OnceValue(loadShippedEstimator)
	t.Cleanup(func() { shippedEstimator = prior })
	require.PanicsWithError(t, "vertical pack carbon_brsr: vertical profile: file unavailable", func() { EstimateTokens("text") })
}

func TestProfileAssetHostOperators(t *testing.T) {
	p, err := Load("", "")
	require.NoError(t, err)
	for model, want := range legacyNew().factors {
		got, err := p.program.GetFactor(model)
		require.NoError(t, err)
		require.Equal(t, profile.Factor{Key: want.Model, Unit: want.Provider, Rate: want.GramsPer1M}, got)
	}
	b, err := p.program.GetBudget("org-a")
	require.NoError(t, err)
	require.Equal(t, profile.Budget{Limit: 1000}, b)
	grams, err := p.program.Estimate("missing", 0)
	require.NoError(t, err)
	require.Equal(t, 50.0, grams)
	assertAssetSubstitution(t, p)
	assertAssetExport(t, p)
}

func assertAssetSubstitution(t *testing.T, p *Pack) {
	t.Helper()
	require.NoError(t, p.program.SetBudget("org-a", profile.Budget{Limit: 1}))
	prompt := strings.Repeat("x", 400_000)
	in := verticals.Request{OrgID: "org-a", ModelRequested: "gpt-4o", Prompt: prompt}
	assertTransform(t, p.revision, in, verticals.Response{Model: "claude-haiku", Prompt: prompt, Metadata: map[string]string{
		"carbon_remapped": "true", "original_model": "claude-haiku", "budget_limit_grams": "1.00", "current_usage_grams": "5.00",
	}})
}

func assertAssetExport(t *testing.T, p *Pack) {
	t.Helper()
	require.NoError(t, p.program.SetBudget("org-a", profile.Budget{Usage: 12.5}))
	require.NoError(t, p.program.SetBudget("org-b", profile.Budget{Usage: 7.25}))
	got, err := p.program.Report("all", "F", "U", profile.ReportOptions{AllowAggregate: true})
	require.NoError(t, err)
	require.Equal(t, `{"vertical":"carbon","org_id":"all","from":"F","until":"U","total_gco2e_grams":19.7500,"status":"experimental","data":"in_memory_estimates"}`, string(got))
}

// The oracle is independent of the shipped profile and host operators.
const (
	legacyID          = "carbon_brsr"
	legacyRegionName  = policy.Region("GLOBAL")
	legacyPackName    = "Carbon Emissions Tracking"
	legacyDescription = "Carbon emission estimates and model-selection helpers: estimates gCO2e per request from an in-memory factor library and prefers lower-carbon models when estimated usage would exceed an in-memory budget. Estimates only — not a verified emissions inventory and not a compliance capability."
)

func legacyDefaultRules() ResidencyRule {
	return ResidencyRule{
		AllowedJurisdictions: []policy.Region{"GLOBAL"},
		AllowedModelFamilies: []string{"openai", "anthropic", "google", "sovereign_sg", "open_weights"},
		DataResidency:        "GLOBAL",
		CrossBorderAllowed:   true,
		BlacklistedCountries: nil,
	}
}

type legacyPack struct {
	mu      sync.RWMutex
	rule    ResidencyRule
	factors map[string]EmissionFactor // model_name -> factor
	budgets map[string]Budget         // orgID -> budget
}

func legacyNew() *legacyPack {
	p := &legacyPack{
		rule:    legacyDefaultRules(),
		factors: make(map[string]EmissionFactor),
		budgets: make(map[string]Budget),
	}
	// Seed with representative emission factors (gCO2e per 1M tokens).
	seed := []EmissionFactor{
		{"gpt-4o", "openai", 50.0},
		{"gpt-4o-mini", "openai", 16.0},
		{"claude-sonnet-4", "anthropic", 35.0},
		{"claude-haiku", "anthropic", 12.0},
		{"gemini-pro", "google", 25.0},
		{"llama-3-70b", "open_weights", 80.0},
		{"mistral-large", "openai", 45.0},
	}
	for _, f := range seed {
		p.factors[f.Model] = f
	}
	return p
}

func (p *legacyPack) ID() string { return legacyID }

func (p *legacyPack) Region() policy.Region { return legacyRegionName }

func (p *legacyPack) Name() string { return legacyPackName }

func (p *legacyPack) Description() string { return legacyDescription }

func (p *legacyPack) DefaultRules() policy.ResidencyRule {
	r := p.rule
	return policy.ResidencyRule{
		AllowedJurisdictions: r.AllowedJurisdictions,
		AllowedModelFamilies: r.AllowedModelFamilies,
		DataResidency:        r.DataResidency,
		CrossBorderAllowed:   r.CrossBorderAllowed,
		BlacklistedCountries: r.BlacklistedCountries,
	}
}

func (p *legacyPack) SetRules(r ResidencyRule) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rule = r
}

func (p *legacyPack) Evaluate(_ context.Context, in policy.EvalContext, overrideRules *policy.ResidencyRule) policy.Decision {
	rule := p.rule
	if overrideRules != nil {
		rule = ResidencyRule{
			AllowedJurisdictions: overrideRules.AllowedJurisdictions,
			AllowedModelFamilies: overrideRules.AllowedModelFamilies,
			DataResidency:        overrideRules.DataResidency,
			CrossBorderAllowed:   overrideRules.CrossBorderAllowed,
			BlacklistedCountries: overrideRules.BlacklistedCountries,
		}
	}

	var violations []string
	if len(rule.AllowedJurisdictions) > 0 && !policy.RegionIn(in.ModelRegion, rule.AllowedJurisdictions) {
		violations = append(violations, fmt.Sprintf("model region %q not allowed", in.ModelRegion))
	}

	return policy.Decision{
		Allowed:    len(violations) == 0,
		Region:     legacyRegionName,
		PackID:     legacyID,
		Reason:     "",
		Violations: violations,
	}
}

func (p *legacyPack) SetFactor(model, provider string, gramsPer1M float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.factors[model] = EmissionFactor{Model: model, Provider: provider, GramsPer1M: gramsPer1M}
}

func (p *legacyPack) GetFactor(model string) EmissionFactor {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.factors[model]
}

func (p *legacyPack) SetBudget(orgID string, limitGrams float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.budgets[orgID] = Budget{LimitGrams: limitGrams, UsedGrams: 0}
}

func (p *legacyPack) GetBudget(orgID string) Budget {
	p.mu.RLock()
	defer p.mu.RUnlock()
	b, ok := p.budgets[orgID]
	if !ok {
		return Budget{LimitGrams: 1000} // default 1kg/month
	}
	return b
}

func legacyEstimateTokens(prompt string) int {
	// Rough heuristic: ~4 chars per token for English text.
	if len(prompt) == 0 {
		return 0
	}
	return len(prompt) / 4
}

func (p *legacyPack) EstimateGrams(model string, tokens int) float64 {
	f := p.GetFactor(model)
	if f.GramsPer1M <= 0 {
		return 50.0 // default fallback
	}
	return f.GramsPer1M * float64(tokens) / 1_000_000.0
}

func (p *legacyPack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	tokens := legacyEstimateTokens(in.Prompt)
	grams := p.EstimateGrams(in.ModelRequested, tokens)

	budget := p.GetBudget(in.OrgID)
	if budget.UsedGrams+grams > budget.LimitGrams {
		// Budget exceeded — remap to lower-carbon model.
		lowCarbon := p.preferLowCarbon(in.ModelRequested)
		if lowCarbon != "" {
			in.ModelRequested = lowCarbon
			if in.Metadata == nil {
				in.Metadata = make(map[string]string)
			}
			in.Metadata["carbon_remapped"] = "true"
			in.Metadata["original_model"] = in.ModelRequested // keep track before swap below
			in.Metadata["budget_limit_grams"] = fmt.Sprintf("%.2f", budget.LimitGrams)
			in.Metadata["current_usage_grams"] = fmt.Sprintf("%.2f", budget.UsedGrams+grams)
		}
	}

	resp := verticals.Response{
		Model:    in.ModelRequested,
		Prompt:   in.Prompt,
		Metadata: in.Metadata,
	}
	return ctx, resp, nil
}

func (p *legacyPack) preferLowCarbon(currentModel string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()

	current := p.factors[currentModel]
	if current.GramsPer1M <= 0 {
		current.GramsPer1M = 50.0 // default
	}

	best := ""
	bestGrams := math.MaxFloat64
	for modelName, factor := range p.factors {
		if modelName == currentModel {
			continue
		}
		if factor.GramsPer1M < bestGrams && factor.GramsPer1M < current.GramsPer1M*0.7 {
			best = modelName
			bestGrams = factor.GramsPer1M
		}
	}
	return best
}

type legacyReportEnvelope struct {
	Vertical   string            `json:"vertical"`
	OrgID      string            `json:"org_id"`
	From       string            `json:"from"`
	Until      string            `json:"until"`
	TotalGrams legacyReportGrams `json:"total_gco2e_grams"`
	Status     string            `json:"status"`
	Data       string            `json:"data"`
}

type legacyReportGrams float64

func (g legacyReportGrams) MarshalJSON() ([]byte, error) {
	if math.IsNaN(float64(g)) || math.IsInf(float64(g), 0) {
		return nil, fmt.Errorf("carbon report total is not finite: %v", float64(g))
	}
	return []byte(strconv.FormatFloat(float64(g), 'f', 4, 64)), nil
}

func (p *legacyPack) Report(_ context.Context, orgID string, from, until string, mode string) ([]byte, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	totalGrams := 0.0

	for _, budget := range p.budgets {
		if orgID == "" || orgID == "all" {
			totalGrams += budget.UsedGrams
		}
	}

	return json.Marshal(legacyReportEnvelope{
		Vertical:   "carbon",
		OrgID:      orgID,
		From:       from,
		Until:      until,
		TotalGrams: legacyReportGrams(totalGrams),
		Status:     "experimental",
		Data:       "in_memory_estimates",
	})
}

var _ verticals.Vertical = (*legacyPack)(nil)
