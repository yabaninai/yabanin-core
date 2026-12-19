package carbon

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	if _, ok := os.LookupEnv("YABANIN_VERTICAL_ASSETS"); !ok {
		dir, err := filepath.Abs("../../../packs/verticals")
		if err != nil {
			panic(err)
		}
		if err := os.Setenv("YABANIN_VERTICAL_ASSETS", dir); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

func TestCarbonID(t *testing.T) {
	p := New()
	if p.ID() != ID {
		t.Errorf("expected %s, got %s", ID, p.ID())
	}
}

func TestCarbonDefaultRules(t *testing.T) {
	p := New()
	rules := p.DefaultRules()
	if !rules.CrossBorderAllowed {
		t.Error("carbon pack should allow cross-border by default")
	}
}

func TestCarbonEvaluate(t *testing.T) {
	p := New()
	ctx := context.Background()

	dec := p.Evaluate(ctx, policy.EvalContext{
		ModelRequested: "gpt-4o",
		ModelRegion:    "GLOBAL",
	}, nil)
	if !dec.Allowed {
		t.Errorf("expected allowed, got denied: %s", dec.Reason)
	}
}

func TestCarbonEstimateTokens(t *testing.T) {
	if EstimateTokens("") != 0 {
		t.Error("empty prompt should have 0 tokens")
	}
	got := EstimateTokens("hello world test")
	if got < 1 || got > 20 {
		t.Errorf("unexpected token count: %d", got)
	}
}

func TestCarbonEstimateTokensRecoversAfterAssetRepair(t *testing.T) {
	const asset = ID + ".json"
	data, err := fs.ReadFile(os.DirFS(os.Getenv("YABANIN_VERTICAL_ASSETS")), asset)
	require.NoError(t, err)
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	t.Setenv("YABANIN_VERTICAL_ASSETS", dir)
	prior := shippedEstimator
	shippedEstimator = new(estimatorCache)
	t.Cleanup(func() { shippedEstimator = prior })
	n, err := EstimateTokensChecked("ééabcdx")
	require.Zero(t, n)
	require.ErrorIs(t, err, profile.ErrUnavailable)
	require.EqualError(t, err, "vertical pack carbon_brsr: vertical profile: file unavailable")
	func() {
		defer func() { require.Equal(t, err, recover()) }()
		EstimateTokens("ééabcdx")
	}()
	require.NoError(t, root.WriteFile(asset, data, 0o600))
	n, err = EstimateTokensChecked("ééabcdx")
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.NoError(t, root.Remove(asset))
	require.Equal(t, 2, EstimateTokens("ééabcdx"))
}

func TestCarbonEstimateGrams(t *testing.T) {
	p := New()
	grams := p.EstimateGrams("gpt-4o", 1_000_000)
	if grams != 50.0 {
		t.Errorf("expected 50.0g for 1M tokens, got %.2f", grams)
	}

	grams = p.EstimateGrams("gpt-4o", 100_000)
	if grams != 5.0 {
		t.Errorf("expected 5.0g for 100K tokens, got %.2f", grams)
	}

	// A missing factor is a flat estimate, independent of token count.
	grams = p.EstimateGrams("unknown-model", 1_000_000)
	if grams != 50.0 {
		t.Errorf("expected 50.0g for unknown model, got %.2f", grams)
	}
}

func TestCarbonTransform(t *testing.T) {
	p := New()
	ctx := context.Background()

	// No budget set — should pass through unchanged.
	in := verticals.Request{
		OrgID:          "org-1",
		ModelRequested: "gpt-4o",
		Prompt:         "hello world",
		Metadata:       make(map[string]string),
	}

	_, resp, err := p.Transform(ctx, in)
	if err != nil {
		t.Fatalf("transform error: %v", err)
	}
	if resp.Deny {
		t.Error("carbon transform should not deny")
	}

	// Set a tight budget — should trigger remap.
	p.SetBudget("org-2", 1.0) // 1 gram limit
	in.OrgID = "org-2"
	in.ModelRequested = "gpt-4o"
	in.Prompt = strings.Repeat("x", 400_000) // ~100K tokens → 5g

	_, resp, err = p.Transform(ctx, in)
	if err != nil {
		t.Fatalf("transform error: %v", err)
	}
	if resp.Metadata["carbon_remapped"] != "true" {
		t.Error("expected the tight budget to trigger a remap")
	}

	// Report should produce valid JSON.
	report, err := p.Report(ctx, "org-1", "2024-01-01", "2024-12-31", "saas")
	if err != nil {
		t.Fatalf("report error: %v", err)
	}
	if !strings.Contains(string(report), `"vertical":"carbon"`) {
		t.Error("expected carbon vertical in report")
	}
}

func TestCarbonSetFactor(t *testing.T) {
	p := New()
	p.SetFactor("custom-model", "test-provider", 25.0)

	factor := p.GetFactor("custom-model")
	if factor.GramsPer1M != 25.0 {
		t.Errorf("expected 25.0g, got %.2f", factor.GramsPer1M)
	}
	if factor.Provider != "test-provider" {
		t.Errorf("expected test-provider, got %s", factor.Provider)
	}
}

func TestCarbonPreferLowCarbon(t *testing.T) {
	p := New()
	p.SetBudget("org", 1)
	_, resp, err := p.Transform(t.Context(), verticals.Request{OrgID: "org", ModelRequested: "gpt-4o", Prompt: strings.Repeat("x", 400_000)})
	require.NoError(t, err)
	require.Equal(t, "claude-haiku", resp.Model)
}

// TestCarbonDescription_NoComplianceOrEnforcementClaim pins the pack copy to
// the documented library status (docs/verticals/carbon.md).
func TestCarbonDescription_NoComplianceOrEnforcementClaim(t *testing.T) {
	lower := strings.ToLower(Description)
	for _, banned := range []string{"brsr", "csrd", "enforc"} {
		if strings.Contains(lower, banned) {
			t.Errorf("pack description must not mention %q: %q", banned, Description)
		}
	}
	if !strings.Contains(lower, "estimat") {
		t.Errorf("pack description must state estimates: %q", Description)
	}
	if !strings.Contains(lower, "in-memory") {
		t.Errorf("pack description must state the in-memory library: %q", Description)
	}
	if !strings.Contains(lower, "not a verified emissions inventory") {
		t.Errorf("pack description must deny being a verified emissions inventory: %q", Description)
	}
}

// decodeReport parses a report and fails unless it carries exactly the
// permitted fields, so no compliance or budget member can reappear.
func decodeReport(t *testing.T, report []byte) map[string]any {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(report, &fields); err != nil {
		t.Fatalf("report does not round-trip as JSON: %v\nreport: %s", err, report)
	}
	want := []string{"data", "from", "org_id", "status", "total_gco2e_grams", "until", "vertical"}
	if got := slices.Sorted(maps.Keys(fields)); !slices.Equal(got, want) {
		t.Fatalf("report fields = %v, want exactly %v", got, want)
	}
	return fields
}

// TestCarbonReport_EncodedEnvelopeRoundTrip decodes the report with a
// standard JSON parser: the caller's labels stay values, never syntax.
func TestCarbonReport_EncodedEnvelopeRoundTrip(t *testing.T) {
	p := New()
	SeedBudgetForTest(t, p, "org-a", Budget{LimitGrams: 1000, UsedGrams: 12.5})
	SeedBudgetForTest(t, p, "org-b", Budget{LimitGrams: 1000, UsedGrams: 7.25})

	cases := []struct {
		name      string
		orgID     string
		from      string
		until     string
		wantTotal float64
	}{
		{"aggregate caller sums every stored budget", "all", "2026-01-01", "2026-12-31", 19.75},
		{"empty caller id sums every stored budget", "", "2026-01-01", "2026-12-31", 19.75},
		// A named org is echoed; only the aggregate callers sum the budgets.
		{"quoted labels", `research "west"`, `2026 "Q1"\start`, `2026 "Q4"/end`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report, err := p.Report(context.Background(), tc.orgID, tc.from, tc.until, "saas")
			if err != nil {
				t.Fatalf("report error: %v", err)
			}
			fields := decodeReport(t, report)
			for key, want := range map[string]any{
				"vertical": "carbon", "org_id": tc.orgID, "from": tc.from, "until": tc.until,
				"total_gco2e_grams": tc.wantTotal, "status": "experimental", "data": "in_memory_estimates",
			} {
				if fields[key] != want {
					t.Errorf("%s = %#v, want %#v", key, fields[key], want)
				}
			}
		})
	}
}

// TestCarbonReport_TotalKeepsFourDecimals pins the precision the report
// publishes: the total is always exactly four decimal places, whatever
// width the in-memory float carries.
func TestCarbonReport_TotalKeepsFourDecimals(t *testing.T) {
	cases := []struct {
		name  string
		usage float64
		want  string
	}{
		{"six decimal places", 0.123456, "0.1235"},
		// 1/32 is exactly representable, a true halfway case that
		// four-decimal rounding resolves to even.
		{"exact halfway case", 0.03125, "0.0312"},
		{"trailing zeros kept", 19.75, "19.7500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := New()
			SeedBudgetForTest(t, p, "org-fine", Budget{LimitGrams: 1000, UsedGrams: tc.usage})

			report, err := p.Report(context.Background(), "all", "2026-01-01", "2026-01-31", "saas")
			if err != nil {
				t.Fatalf("report error: %v", err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(report, &fields); err != nil {
				t.Fatalf("report does not round-trip as JSON: %v\nreport: %s", err, report)
			}
			if got := string(fields["total_gco2e_grams"]); got != tc.want {
				t.Errorf("total_gco2e_grams = %s, want the four-decimal number %s", got, tc.want)
			}
		})
	}
}

func TestCarbonReport_RefusesNonFiniteTotal(t *testing.T) {
	p := New()
	b := Budget{LimitGrams: 1000, UsedGrams: math.MaxFloat64}
	for _, org := range []string{"org-a", "org-b"} {
		SeedBudgetForTest(t, p, org, b)
	}
	for _, org := range []string{"", "all"} {
		report, err := p.Report(t.Context(), org, "F", "U", "saas")
		require.Nil(t, report)
		var marshalErr *json.MarshalerError
		require.ErrorAs(t, err, &marshalErr)
		require.Equal(t, reflect.Float64, marshalErr.Type.Kind())
		require.EqualError(t, err, "json: error calling MarshalJSON for type carbon.reportGrams: carbon report total is not finite: +Inf")
	}
	for _, org := range []string{"org-a", "org-b"} {
		data, err := p.Report(t.Context(), org, "F", "U", "saas")
		require.NoError(t, err)
		total, ok := decodeReport(t, data)["total_gco2e_grams"].(float64)
		require.True(t, ok, "report total must be a JSON number")
		require.InDelta(t, 0.0, total, 0)
		require.Equal(t, b, p.GetBudget(org))
	}
}

func TestCarbonReport_RejectsNonFiniteUsageAtInjection(t *testing.T) {
	for _, usage := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		t.Run(fmt.Sprint(usage), func(t *testing.T) {
			p := New()
			p.SetBudget("org", 1)
			require.ErrorIs(t, p.program.SetBudget("org", profile.Budget{Usage: usage}), profile.ErrNumeric)
			require.Equal(t, Budget{LimitGrams: 1}, p.GetBudget("org"))
		})
	}
}
