package carbon_test

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/carbon"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

func TestProfilePinControls(t *testing.T) {
	data := shippedCarbonAsset(t)
	pin := fmt.Sprintf("%x", sha256.Sum256(data))
	root := tempCarbonAssets(t)
	require.NoError(t, root.WriteFile(ID+".json", data, 0o600))
	p, err := carbon.Load(root.Name(), pin)
	require.NoError(t, err)
	require.NotImplements(t, (*interface{ Digest() string })(nil), p)
	require.NoError(t, root.Remove(ID+".json"))
	assertLoadError(t, root.Name(), pin, profile.ErrUnavailable)
	require.InDelta(t, 5.0, p.EstimateGrams("gpt-4o", 100_000), 0)
	tampered := []byte(strings.Replace(string(data), `"experimental"`, `"Experimental"`, 1))
	require.NotEqual(t, data, tampered)
	require.NoError(t, root.WriteFile(ID+".json", tampered, 0o600))
	assertLoadError(t, root.Name(), pin, profile.ErrDigestMismatch)
	wrong := []byte(strings.Replace(string(data), `"pack_id": "carbon_brsr"`, `"pack_id": "wrong_pack"`, 1))
	require.NotEqual(t, data, wrong)
	require.NoError(t, root.WriteFile(ID+".json", wrong, 0o600))
	assertLoadError(t, root.Name(), fmt.Sprintf("%x", sha256.Sum256(wrong)), profile.ErrInvalid)
}

func shippedCarbonAsset(t *testing.T) []byte {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS(os.Getenv("YABANIN_VERTICAL_ASSETS")), ID+".json")
	require.NoError(t, err)
	return data
}

func tempCarbonAssets(t *testing.T) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	return root
}

func assertLoadError(t *testing.T, dir, digest string, want error) {
	t.Helper()
	p, err := carbon.Load(dir, digest)
	require.ErrorIs(t, err, want)
	require.Nil(t, p)
}

func TestExplicitPinRunsSelectedAsset(t *testing.T) {
	data := shippedCarbonAsset(t)
	changed := strings.NewReplacer(`"pack_version": "1"`, `"pack_version": "2"`,
		`"divisor": 4`, `"divisor": 2`, `"default_limit": 1000`, `"default_limit": 10`,
		`"fallback": 50`, `"fallback": 12`, `"experimental"`, `"explicit_pin"`).Replace(string(data))
	root := tempCarbonAssets(t)
	require.NoError(t, root.WriteFile(ID+".json", []byte(changed), 0o600))
	p, err := carbon.Load(root.Name(), fmt.Sprintf("%x", sha256.Sum256([]byte(changed))))
	require.NoError(t, err)
	require.Equal(t, carbon.Budget{LimitGrams: 10}, p.GetBudget("org"))
	require.InDelta(t, 12.0, p.EstimateGrams("missing", 0), 0)
	p.SetBudget("org", 1)
	prompt := strings.Repeat("x", 200_000)
	assertTransform(t, p, verticals.Request{OrgID: "org", ModelRequested: "gpt-4o", Prompt: prompt},
		verticals.Response{Model: "claude-haiku", Prompt: prompt, Metadata: remapMetadata("claude-haiku")})
	report, err := p.Report(t.Context(), "org", "F", "U", "")
	require.NoError(t, err)
	const want = `{"vertical":"carbon","org_id":"org","from":"F","until":"U","total_gco2e_grams":0.0000,"status":"explicit_pin","data":"in_memory_estimates"}`
	if got := string(report); got != want {
		t.Fatalf("report = %q, want %q", got, want)
	}
	require.Equal(t, 1, carbon.EstimateTokens("abcd"))
}

func TestExplicitPinRequiresCostProgram(t *testing.T) {
	data := shippedCarbonAsset(t)
	header, _, ok := strings.Cut(string(data), `"program":`)
	require.True(t, ok)
	withoutCost := []byte(header + `"program":{"version":1,"requires":{"local_operators":{"min_major":1,"max_major":1}},
	"evaluate":{"reason":"empty","checks":[]},"transform":{"metadata_init":"on_write","steps":[]},
	"report":{"encoding":"json_v1","fields":[{"name":"test","kind":"number","value":1}]}}}`)
	root := tempCarbonAssets(t)
	require.NoError(t, root.WriteFile(ID+".json", withoutCost, 0o600))
	assertLoadError(t, root.Name(), fmt.Sprintf("%x", sha256.Sum256(withoutCost)), profile.ErrCapability)
}

func TestZeroValueFailsClosedWithAssetPresent(t *testing.T) {
	_, err := carbon.Load("", "")
	require.NoError(t, err)
	assertUnavailable(t, &carbon.Pack{})
	assertUnavailable(t, nil)
}

func TestMissingAssetFailsClosed(t *testing.T) {
	assets := os.Getenv("YABANIN_VERTICAL_ASSETS")
	t.Setenv("YABANIN_VERTICAL_ASSETS", t.TempDir())
	p := carbon.New()
	require.Equal(t, carbon.ResidencyRule{}, carbon.DefaultRules())
	assertUnavailable(t, p)
	assertLoadError(t, "", "", profile.ErrUnavailable)
	t.Setenv("YABANIN_VERTICAL_ASSETS", assets)
	_, err := carbon.Load("", "")
	require.NoError(t, err)
	assertUnavailable(t, p)
}

func assertUnavailable(t *testing.T, p *carbon.Pack) {
	t.Helper()
	require.Equal(t, "carbon_brsr", p.ID())
	require.Equal(t, policy.Region("GLOBAL"), p.Region())
	require.Empty(t, p.Name())
	require.Empty(t, p.Description())
	p.SetRules(carbon.ResidencyRule{AllowedJurisdictions: []policy.Region{"GLOBAL"}, CrossBorderAllowed: true})
	require.Equal(t, policy.ResidencyRule{}, p.DefaultRules())
	decision := p.Evaluate(t.Context(), policy.EvalContext{ModelRegion: "GLOBAL"}, &policy.ResidencyRule{})
	in := verticals.Request{ModelRequested: "gpt-4o", Metadata: map[string]string{"keep": "yes"}}
	ctx, resp, err := p.Transform(t.Context(), in)
	require.ErrorIs(t, err, profile.ErrUnavailable)
	require.Same(t, t.Context(), ctx)
	require.Equal(t, verticals.Response{Deny: true, DenyReason: err.Error()}, resp)
	require.Equal(t, policy.Decision{PackID: "carbon_brsr", Region: "GLOBAL", Reason: err.Error()}, decision)
	require.Equal(t, map[string]string{"keep": "yes"}, in.Metadata)
	data, err := p.Report(t.Context(), "all", "", "", "")
	require.Nil(t, data)
	require.ErrorIs(t, err, profile.ErrUnavailable)
	assertUnavailableCostHelpers(t, p, err)
}

func assertUnavailableCostHelpers(t *testing.T, p *carbon.Pack, want error) {
	t.Helper()
	require.Equal(t, want, p.SetFactorChecked("model", "", 1))
	require.Equal(t, want, p.SetBudgetChecked("org", 1))
	factor, err := p.GetFactorChecked("model")
	require.Zero(t, factor)
	require.Equal(t, want, err)
	budget, err := p.GetBudgetChecked("org")
	require.Zero(t, budget)
	require.Equal(t, want, err)
	grams, err := p.EstimateGramsChecked("model", 1)
	require.Zero(t, grams)
	require.Equal(t, want, err)
	require.PanicsWithValue(t, want, func() { p.SetFactor("model", "", 1) })
	require.PanicsWithValue(t, want, func() { p.SetBudget("org", 1) })
	require.PanicsWithValue(t, want, func() { p.GetFactor("model") })
	require.PanicsWithValue(t, want, func() { p.GetBudget("org") })
	require.PanicsWithValue(t, want, func() { p.EstimateGrams("model", 1) })
}

func TestProfileRulesCopySlices(t *testing.T) {
	p := carbon.New()
	ship := carbon.DefaultRules()
	ship.AllowedJurisdictions[0] = "US"
	require.Equal(t, []policy.Region{"GLOBAL"}, carbon.DefaultRules().AllowedJurisdictions)
	in := carbon.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"test"}, BlacklistedCountries: []policy.Region{"CA"}}
	p.SetRules(in)
	in.AllowedJurisdictions[0], in.AllowedModelFamilies[0], in.BlacklistedCountries[0] = "XY", "changed", "XY"
	out := p.DefaultRules()
	out.AllowedJurisdictions[0], out.AllowedModelFamilies[0], out.BlacklistedCountries[0] = "ZZ", "changed again", "ZZ"
	require.Equal(t, policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"test"}, BlacklistedCountries: []policy.Region{"CA"}}, p.DefaultRules())
}

func TestProfileValueCopySharesStateButNewAndLoadAreIndependent(t *testing.T) {
	p := carbon.New()
	loaded, err := carbon.Load("", "")
	require.NoError(t, err)
	copy := *p
	copy.SetRules(carbon.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}})
	require.NoError(t, copy.SetFactorChecked("custom", "test", 2))
	require.NoError(t, copy.SetBudgetChecked("org", 3))
	require.Equal(t, []policy.Region{"US"}, p.DefaultRules().AllowedJurisdictions)
	factor, err := p.GetFactorChecked("custom")
	require.NoError(t, err)
	require.Equal(t, carbon.EmissionFactor{Model: "custom", Provider: "test", GramsPer1M: 2}, factor)
	budget, err := p.GetBudgetChecked("org")
	require.NoError(t, err)
	require.Equal(t, carbon.Budget{LimitGrams: 3}, budget)
	for _, fresh := range []*carbon.Pack{loaded, carbon.New()} {
		require.Equal(t, []policy.Region{"GLOBAL"}, fresh.DefaultRules().AllowedJurisdictions)
		factor, err := fresh.GetFactorChecked("custom")
		require.NoError(t, err)
		require.Zero(t, factor)
		budget, err := fresh.GetBudgetChecked("org")
		require.NoError(t, err)
		require.Equal(t, carbon.Budget{LimitGrams: 1000}, budget)
	}
}

func TestProfilePositiveAndDeterministicCandidates(t *testing.T) {
	p, legacy := carbon.New(), New()
	for _, model := range []string{"b", "a", "zero"} {
		rate := 2.0
		if model == "zero" {
			rate = 0
		}
		p.SetFactor(model, "test", rate)
		legacy.SetFactor(model, "test", rate)
	}
	p.SetBudget("org-a", 1)
	legacy.SetBudget("org-a", 1)
	in := verticals.Request{OrgID: "org-a", ModelRequested: "gpt-4o", Prompt: strings.Repeat("x", 400_000)}
	assertTransform(t, legacy, in, verticals.Response{Model: "zero", Prompt: in.Prompt, Metadata: remapMetadata("zero")})
	for range 16 {
		assertTransform(t, p, in, verticals.Response{Model: "a", Prompt: in.Prompt, Metadata: remapMetadata("a")})
	}
}

func TestProfileInvalidNumericInputIsAtomic(t *testing.T) {
	p := carbon.New()
	p.SetBudget("org-a", 1)
	before := p.GetFactor("gpt-4o")
	for _, v := range []float64{-1, math.NaN(), math.Inf(1), math.Inf(-1)} {
		t.Run(fmt.Sprint(v), func(t *testing.T) {
			require.ErrorIs(t, p.SetFactorChecked("gpt-4o", "changed", v), profile.ErrNumeric)
			require.ErrorIs(t, p.SetBudgetChecked("org-a", v), profile.ErrNumeric)
			require.PanicsWithValue(t, profile.ErrNumeric, func() { p.SetFactor("gpt-4o", "changed", v) })
			require.PanicsWithValue(t, profile.ErrNumeric, func() { p.SetBudget("org-a", v) })
			require.Equal(t, before, p.GetFactor("gpt-4o"))
			require.Equal(t, carbon.Budget{LimitGrams: 1}, p.GetBudget("org-a"))
		})
	}
	require.ErrorIs(t, p.SetFactorChecked("", "test", 1), profile.ErrNumeric)
	require.PanicsWithValue(t, profile.ErrNumeric, func() { p.SetFactor("", "test", 1) })
	factor, err := p.GetFactorChecked("")
	require.Zero(t, factor)
	require.ErrorIs(t, err, profile.ErrNumeric)
	require.PanicsWithValue(t, profile.ErrNumeric, func() { p.GetFactor("") })
}

func TestProfileInvalidEstimateAndTransform(t *testing.T) {
	p := carbon.New()
	p.SetFactor("overflow", "test", math.MaxFloat64)
	for _, tc := range []struct {
		model string
		units int
	}{{"missing", -1}, {"gpt-4o", -1}, {"", 0}, {"overflow", 2}} {
		g, err := p.EstimateGramsChecked(tc.model, tc.units)
		require.Zero(t, g)
		require.ErrorIs(t, err, profile.ErrNumeric)
		require.PanicsWithValue(t, profile.ErrNumeric, func() { p.EstimateGrams(tc.model, tc.units) })
	}
	in := verticals.Request{OrgID: "org-a", ModelRequested: "overflow", Prompt: "abcdefgh", Metadata: map[string]string{"keep": "yes"}}
	_, resp, err := p.Transform(t.Context(), in)
	require.ErrorIs(t, err, profile.ErrNumeric)
	require.True(t, resp.Deny)
	require.Equal(t, map[string]string{"keep": "yes"}, in.Metadata)
	require.Equal(t, carbon.Budget{LimitGrams: 1000}, p.GetBudget("org-a"))
}

func TestProfileTransformTextBound(t *testing.T) {
	p := carbon.New()
	in := verticals.Request{OrgID: "org", ModelRequested: "gpt-4o", SystemPrompt: "é"}
	in.Prompt = strings.Repeat("x", (1<<20)-len(in.OrgID)-len(in.ModelRequested)-len(in.SystemPrompt))
	assertTransform(t, p, in, verticals.Response{Model: in.ModelRequested, Prompt: in.Prompt})
	in.Prompt += "x"
	_, resp, err := p.Transform(t.Context(), in)
	require.True(t, resp.Deny)
	require.ErrorIs(t, err, profile.ErrLimit)
	require.Equal(t, (1<<18)+1, carbon.EstimateTokens(strings.Repeat("x", (1<<20)+4)))
}

func TestProfileRecordByteBounds(t *testing.T) {
	p := carbon.New()
	key := strings.Repeat("é", 256)
	require.NoError(t, p.SetFactorChecked(key, key, 1))
	require.NoError(t, p.SetBudgetChecked(key, 2))
	require.ErrorIs(t, p.SetFactorChecked(key+"x", "provider", 1), profile.ErrLimit)
	require.ErrorIs(t, p.SetFactorChecked(key, key+"x", 3), profile.ErrLimit)
	require.ErrorIs(t, p.SetBudgetChecked(key+"x", 3), profile.ErrLimit)
	require.Equal(t, carbon.EmissionFactor{Model: key, Provider: key, GramsPer1M: 1}, p.GetFactor(key))
	require.Equal(t, carbon.Budget{LimitGrams: 2}, p.GetBudget(key))
	require.Equal(t, carbon.EmissionFactor{}, p.GetFactor(key+"x"))
	require.Equal(t, carbon.Budget{LimitGrams: 1000}, p.GetBudget(key+"x"))
}

func TestProfileFactorRecordCap(t *testing.T) {
	p := carbon.New()
	for i := range 1024 - 7 {
		require.NoError(t, p.SetFactorChecked(fmt.Sprintf("test-%d", i), "test", 1))
	}
	require.ErrorIs(t, p.SetFactorChecked("one-over", "test", 1), profile.ErrLimit)
	require.NoError(t, p.SetFactorChecked("gpt-4o", "changed", 2))
	require.Equal(t, carbon.EmissionFactor{Model: "gpt-4o", Provider: "changed", GramsPer1M: 2}, p.GetFactor("gpt-4o"))
	require.Equal(t, carbon.EmissionFactor{}, p.GetFactor("one-over"))
}

func TestProfileBudgetRecordCap(t *testing.T) {
	p := carbon.New()
	for i := range 1024 {
		require.NoError(t, p.SetBudgetChecked(fmt.Sprintf("test-%d", i), 1))
	}
	require.ErrorIs(t, p.SetBudgetChecked("one-over", 1), profile.ErrLimit)
	require.NoError(t, p.SetBudgetChecked("test-0", 2))
	require.Equal(t, carbon.Budget{LimitGrams: 2}, p.GetBudget("test-0"))
	require.Equal(t, carbon.Budget{LimitGrams: 1000}, p.GetBudget("one-over"))
}
