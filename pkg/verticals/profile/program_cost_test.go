package profile_test

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

const resourceProgram = `"program":{"version":1,"requires":{"local_operators":{"min_major":1,"max_major":2},"cost_records":{"min_major":1,"max_major":1}},"estimate":{"field":"model_requested","divisor":2,"scale":10,"default_limit":30,"fallback":7,"rows":[{"key":"large","unit":"ticks","rate":20},{"key":"small","unit":"ticks","rate":4}]},
"evaluate":{"reason":"empty","checks":[]},"transform":{"metadata_init":"on_write","steps":[{"op":"substitute_if_over","fraction":0.5,"missing_current":12,"metadata":[{"name":"changed","kind":"string","value":"yes"},{"name":"chosen","kind":"model"},{"name":"used","kind":"usage","decimals":2},{"name":"cap","kind":"limit","decimals":1}]}]},
"report":{"encoding":"json_v1","fields":[{"name":"begin","kind":"arg","arg":"from"},{"name":"end","kind":"arg","arg":"until"},{"name":"stock","kind":"sum_usage","aggregate":true,"decimals":3}]}}}`

func resourceDoc() string {
	header, _, _ := strings.Cut(inventory, `"program":`)
	return header + resourceProgram
}

func TestResourceRecords(t *testing.T) {
	r, err := loadExample(t, resourceDoc()).Program()
	require.NoError(t, err)
	f, err := r.GetFactor("large")
	require.NoError(t, err)
	require.Equal(t, profile.Factor{Key: "large", Unit: "ticks", Rate: 20}, f)
	f, err = r.GetFactor("missing")
	require.NoError(t, err)
	require.Equal(t, profile.Factor{}, f)
	b, err := r.GetBudget("a")
	require.NoError(t, err)
	require.Equal(t, profile.Budget{Limit: 30}, b)
	require.Error(t, r.SetBudget("a", profile.Budget{Limit: -1, Usage: 3, Remaining: -4}))
	require.NoError(t, r.SetBudget("a", profile.Budget{Remaining: 6}))
	b, err = r.GetBudget("a")
	require.NoError(t, err)
	require.Equal(t, profile.Budget{Remaining: 6}, b)
	require.ErrorIs(t, r.SetFactor(profile.Factor{Key: "small", Rate: -2}), profile.ErrNumeric)
	require.ErrorIs(t, r.SetFactor(profile.Factor{Rate: 1}), profile.ErrInvalid)
	f, err = r.GetFactor("small")
	require.NoError(t, err)
	require.Equal(t, profile.Factor{Key: "small", Unit: "ticks", Rate: 4}, f)
	units, err := r.EstimateUnits("界ab")
	require.NoError(t, err)
	require.Equal(t, 2, units)
	for _, tc := range []struct {
		key   string
		units int
		want  float64
	}{{"large", 2, 4}, {"large", 0, 0}, {"missing", 99, 7}, {"small", 0, 0}} {
		got, err := r.Estimate(tc.key, tc.units)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
}

func TestResourceSelection(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		usage, rate float64
		want        []string
		used        string
	}{
		{"at limit", "large", 26, 4, []string{"large"}, ""}, {"above limit tied minimum", "large", 26.1, 4, []string{"small"}, "30.10"},
		{"missing current", "absent", 26, 5, []string{"small"}, "33.00"}, {"fraction boundary", "large", 29, 10, []string{"large"}, ""}, {"zero", "large", 29, 0, []string{"large"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := loadExample(t, resourceDoc())
			r, err := p.Program()
			require.NoError(t, err)
			require.NoError(t, r.SetBudget("a", profile.Budget{Usage: tc.usage, Limit: 30}))
			for _, key := range []string{"tiny", "small"} {
				require.NoError(t, r.SetFactor(profile.Factor{Key: key, Rate: tc.rate}))
			}
			_, out, err := p.Transform(t.Context(), verticals.Request{OrgID: "a", ModelRequested: tc.model, Prompt: "界ab"})
			require.NoError(t, err)
			require.Contains(t, tc.want, out.Model)
			require.Equal(t, "界ab", out.Prompt)
			if tc.used == "" {
				require.Nil(t, out.Metadata)
			} else {
				require.Equal(t, map[string]string{"chosen": out.Model, "cap": "30.0", "used": tc.used, "changed": "yes"}, out.Metadata)
			}
		})
	}
}

func TestResourceReport(t *testing.T) {
	p := loadExample(t, resourceDoc())
	r, err := p.Program()
	require.NoError(t, err)
	require.NoError(t, r.SetBudget("a", profile.Budget{Usage: 1.25}))
	require.ErrorIs(t, r.SetBudget("b", profile.Budget{Usage: -0.5}), profile.ErrNumeric)
	require.ErrorIs(t, r.SetBudget("b", profile.Budget{Limit: -1}), profile.ErrNumeric)
	for _, tc := range []struct{ org, want string }{{"a", "1.250"}, {"b", "0.000"}, {"all", "0.000"}, {"", "0.000"}} {
		out, err := p.Report(t.Context(), tc.org, "<", `"`, "")
		require.NoError(t, err)
		require.Equal(t, `{"begin":"\u003c","end":"\"","stock":`+tc.want+`}`, string(out))
	}
	out, err := r.Report("all", "", "", profile.ReportOptions{AllowAggregate: true})
	require.NoError(t, err)
	require.Equal(t, `{"begin":"","end":"","stock":1.250}`, string(out))
	local, err := loadExample(t, strings.Replace(resourceDoc(), `"aggregate":true`, `"aggregate":false`, 1)).Program()
	require.NoError(t, err)
	require.NoError(t, local.SetBudget("other", profile.Budget{Usage: 9}))
	out, err = local.Report("all", "", "", profile.ReportOptions{AllowAggregate: true})
	require.NoError(t, err)
	require.Equal(t, `{"begin":"","end":"","stock":0.000}`, string(out))
	for _, v := range []float64{math.Inf(1), math.NaN()} {
		require.Error(t, r.SetBudget("a", profile.Budget{Usage: v}))
		require.Error(t, r.SetBudget("a", profile.Budget{Limit: v}))
		require.Error(t, r.SetFactor(profile.Factor{Key: "large", Rate: v}))
	}
}

func TestPinnedNumericOperands(t *testing.T) {
	for _, field := range []string{`"fallback":7`, `"rate":4`, `"default_limit":30`, `"missing_current":12`} {
		key, _, _ := strings.Cut(field, ":")
		for _, value := range []string{"-1", "1e999"} {
			dir := t.TempDir()
			pin := writeProfile(t, dir, strings.Replace(resourceDoc(), field, key+":"+value, 1))
			_, err := profile.Load(dir, "example.local", "GLOBAL", pin)
			require.ErrorIs(t, err, profile.ErrNumeric, field)
			require.ErrorIs(t, err, profile.ErrInvalid)
		}
	}
}

func TestPinnedDivisorRequiresPositiveInt(t *testing.T) {
	for _, value := range []string{"-1", "0", "1.5", "9223372036854775808", "1e999"} {
		dir := t.TempDir()
		pin := writeProfile(t, dir, strings.Replace(resourceDoc(), `"divisor":2`, `"divisor":`+value, 1))
		_, err := profile.Load(dir, "example.local", "GLOBAL", pin)
		require.ErrorIs(t, err, profile.ErrNumeric, value)
		require.ErrorIs(t, err, profile.ErrInvalid)
	}
}

func TestNumericRollback(t *testing.T) {
	p := loadExample(t, resourceDoc())
	r, err := p.Program()
	require.NoError(t, err)
	_, err = r.Estimate("unknown", -1)
	require.Error(t, err)
	require.NoError(t, r.SetFactor(profile.Factor{Key: "large", Rate: math.MaxFloat64}))
	_, err = r.Estimate("large", 2)
	require.Error(t, err)
	in := verticals.Request{Prompt: "abcd", ModelRequested: "large", Metadata: map[string]string{"old": "yes"}}
	_, out, err := p.Transform(t.Context(), in)
	require.Error(t, err)
	require.Empty(t, out.Prompt)
	require.Equal(t, map[string]string{"old": "yes"}, in.Metadata)
}

func TestSelectorSumReport(t *testing.T) {
	raw := strings.Replace(resourceDoc(), `"kind":"sum_usage","aggregate":true,"decimals":3`, `"kind":"sum","keys":["","all"],"default":"0.0000"`, 1)
	p, err := loadExample(t, raw).Program()
	require.NoError(t, err)
	require.NoError(t, p.SetBudget("one", profile.Budget{Usage: 1.25}))
	require.NoError(t, p.SetBudget("two", profile.Budget{Usage: 2.5}))
	for _, org := range []string{"", "all"} {
		out, err := p.Report(org, "", "", profile.ReportOptions{AllowAggregate: true})
		require.NoError(t, err)
		require.Equal(t, `{"begin":"","end":"","stock":3.7500}`, string(out))
		_, err = p.Report(org, "", "", profile.ReportOptions{})
		require.ErrorIs(t, err, profile.ErrScope)
	}
	out, err := p.Report("one", "", "", profile.ReportOptions{})
	require.NoError(t, err)
	require.Equal(t, `{"begin":"","end":"","stock":0.0000}`, string(out))
	for _, org := range []string{"one", "two"} {
		require.NoError(t, p.SetBudget(org, profile.Budget{Usage: math.MaxFloat64}))
	}
	out, err = p.Report("all", "", "", profile.ReportOptions{AllowAggregate: true})
	require.Nil(t, out)
	require.ErrorIs(t, err, profile.ErrNumeric)
	require.ErrorContains(t, err, "+Inf")
	rejectVariant(t, raw, `"0.0000"`, `"0,1"`)
}
