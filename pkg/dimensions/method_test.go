package dimensions

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// energyMethod converts grid energy to USD through kWh: Wh / 1000 * 0.15.
const energyMethod = `{"method_id":"energy.cost","version":1,"unit":"USD","inputs":[{"name":"compute","meter":"energy.grid","unit":"Wh"}],"steps":[{"id":"kwh","op":"divide","of":["compute"],"by":"1000","unit":"kWh"},{"id":"cost","op":"multiply","of":["kwh"],"by":"0.15","unit":"USD"}],"rounding":"exact","scale":18}`

// twoInputMethod prices two named input meters into one USD total.
const twoInputMethod = `{"method_id":"tokens.cost","version":3,"unit":"USD","inputs":[{"name":"prompt","meter":"tokens.input","unit":"token"},{"name":"completion","meter":"tokens.output","unit":"token"}],"steps":[{"id":"prompt_cost","op":"multiply","of":["prompt"],"by":"0.000002","unit":"USD"},{"id":"completion_cost","op":"multiply","of":["completion"],"by":"0.000008","unit":"USD"},{"id":"total","op":"add","of":["prompt_cost","completion_cost"]}],"rounding":"exact","scale":8}`

// usageMethod applies one constant to a usage count and rounds half up.
const usageMethod = `{"method_id":"usage.cost","version":1,"unit":"USD","inputs":[{"name":"usage","meter":"usage.count","unit":"count"}],"steps":[{"id":"cost","op":"multiply","of":["usage"],"by":"0.00015","unit":"USD"}],"rounding":"half_up","scale":2}`

// energySteps is the ordered-steps member of energyMethod, for replacements
// that rewrite the whole sequence.
const energySteps = `"steps":[{"id":"kwh","op":"divide","of":["compute"],"by":"1000","unit":"kWh"},{"id":"cost","op":"multiply","of":["kwh"],"by":"0.15","unit":"USD"}],`

func mustParseMethod(t *testing.T, doc string) Method {
	t.Helper()
	m, err := ParseMethod([]byte(doc))
	require.NoError(t, err)
	return m
}

// observation is one exact observation of meter and unit.
func observation(t *testing.T, meter, unit, quantity string) Component {
	t.Helper()
	q, err := ParseDecimal(quantity)
	require.NoError(t, err)
	return Component{TenantID: "tenant-1", RequestID: "req-1", Meter: meter, Unit: unit, Precision: PrecisionExact, Quantity: &q}
}

// bound builds the binding of input name to exact observations of one meter.
func bound(t *testing.T, name, meter, unit string, quantities ...string) MethodInputValues {
	t.Helper()
	samples := make([]Component, 0, len(quantities))
	for _, q := range quantities {
		samples = append(samples, observation(t, meter, unit, q))
	}
	return MethodInputValues{Name: name, Samples: samples}
}

// rescale rewrites the rounding and scale of a usage-method variant.
func rescale(doc, rounding string, scale int) string {
	t := strings.NewReplacer(`"rounding":"half_up"`, `"rounding":"`+rounding+`"`, `"scale":2`, `"scale":`+strconv.Itoa(scale))
	return t.Replace(doc)
}

func TestMethod_EvaluateIsExactAndCarriesProvenance(t *testing.T) {
	raw := []byte(energyMethod)
	m := mustParseMethod(t, energyMethod)
	raw[0] = '!'

	r, err := m.Evaluate([]MethodInputValues{bound(t, "compute", "energy.grid", "Wh", "9007199254740993", "0.5")})
	require.NoError(t, err)
	// 9007199254740993.5 Wh / 1000 * 0.15 = 1351079888211.149025 USD, by hand.
	require.Equal(t, "1351079888211.149025", r.Quantity.String())
	require.Equal(t, "USD", r.Unit)
	require.Equal(t, MethodPin{MethodID: "energy.cost", Version: 1, Digest: "c0791228bbea107ad43acbcab7dd35e22e55064725a3f0a80b2892b9ecd60456"}, r.MethodPin)
	require.Equal(t, r.MethodPin, m.Pin())

	// Control: the same arithmetic through float64 drifts, so the literal
	// above cannot come from a float carrier.
	carried := (float64(9007199254740993) + 0.5) / 1000 * 0.15
	require.Equal(t, "1351079888211.148682", strconv.FormatFloat(carried, 'f', 6, 64))
}

func TestMethod_EvaluateAddsNamedInputsInAnyBindingOrder(t *testing.T) {
	m := mustParseMethod(t, twoInputMethod)
	prompt := bound(t, "prompt", "tokens.input", "token", "1500", "500")
	completion := bound(t, "completion", "tokens.output", "token", "250")

	for _, order := range [][]MethodInputValues{{prompt, completion}, {completion, prompt}} {
		r, err := m.Evaluate(order)
		require.NoError(t, err)
		// 2000 tokens * 0.000002 + 250 tokens * 0.000008 = 0.004 + 0.002 USD.
		require.Equal(t, "0.006", r.Quantity.String())
		require.Equal(t, "USD", r.Unit)
		require.EqualValues(t, 3, r.Version)
		require.Equal(t, "134fe272b4967ab305236520cb34421bf06fd42afc05b8021e9f0647241b915d", r.Digest)
	}
	require.Equal(t, "1500", prompt.Samples[0].Quantity.String(), "evaluation never rewrites its observations")
}

func TestMethod_EvaluateRoundsHalfUp(t *testing.T) {
	usage, err := ParseMethod([]byte(usageMethod))
	require.NoError(t, err)
	// usage * 0.00015 at scale 2; 100 is the tie 0.015 and rounds away from zero.
	for _, tc := range []struct{ usage, want string }{
		{"100", "0.02"}, {"130", "0.02"}, {"136", "0.02"}, {"140", "0.02"}, {"99", "0.01"}, {"0", "0"},
	} {
		r, err := usage.Evaluate([]MethodInputValues{bound(t, "usage", "usage.count", "count", tc.usage)})
		require.NoError(t, err, tc.usage)
		require.Equal(t, tc.want, r.Quantity.String(), tc.usage)
	}

	// Division at scale 1 by 8: 0.125 rounds down, 0.375 and 0.875 up.
	byEight := mustParseMethod(t, strings.NewReplacer(`"op":"multiply"`, `"op":"divide"`, `"by":"0.00015"`, `"by":"8"`, `"scale":2`, `"scale":1`).Replace(usageMethod))
	for _, tc := range []struct{ usage, want string }{{"1", "0.1"}, {"3", "0.4"}, {"7", "0.9"}} {
		r, err := byEight.Evaluate([]MethodInputValues{bound(t, "usage", "usage.count", "count", tc.usage)})
		require.NoError(t, err, tc.usage)
		require.Equal(t, tc.want, r.Quantity.String(), tc.usage)
	}

	// Each step lands at the method scale: 1 / 3 = 0.3333, and 0.3333 * 3 = 0.9999.
	third := mustParseMethod(t, `{"method_id":"usage.third","version":1,"unit":"USD","inputs":[{"name":"usage","meter":"usage.count","unit":"count"}],"steps":[{"id":"share","op":"divide","of":["usage"],"by":"3","unit":"USD"},{"id":"back","op":"multiply","of":["share"],"by":"3","unit":"USD"}],"rounding":"half_up","scale":4}`)
	back, err := third.Evaluate([]MethodInputValues{bound(t, "usage", "usage.count", "count", "1")})
	require.NoError(t, err)
	require.Equal(t, "0.9999", back.Quantity.String())
}

func TestMethod_EvaluateExactRoundingRefusesLoss(t *testing.T) {
	product := func(scale int) Method {
		return mustParseMethod(t, rescale(usageMethod, "exact", scale))
	}
	quotient := func(by string, scale int) Method {
		return mustParseMethod(t, strings.NewReplacer(`"op":"multiply"`, `"op":"divide"`, `"by":"0.00015"`, `"by":"`+by+`"`, `"rounding":"half_up"`, `"rounding":"exact"`, `"scale":2`, `"scale":`+strconv.Itoa(scale)).Replace(usageMethod))
	}
	for _, tc := range []struct {
		name  string
		m     Method
		usage string
		want  string
	}{
		{"representable product", product(3), "100", "0.015"},
		{"product beyond the scale", product(2), "100", ""},
		{"non-terminating quotient", quotient("3", 18), "1", ""},
		{"terminating quotient", quotient("4", 2), "10", "2.5"},
		{"quotient beyond the scale", quotient("8", 2), "1", ""},
	} {
		r, err := tc.m.Evaluate([]MethodInputValues{bound(t, "usage", "usage.count", "count", tc.usage)})
		if tc.want == "" {
			require.ErrorIs(t, err, ErrInexact, tc.name)
			continue
		}
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, r.Quantity.String(), tc.name)
	}
}

func TestMethod_EvaluateRefusesPrecisionOverflow(t *testing.T) {
	wide := mustParseMethod(t, strings.Replace(energyMethod, `"by":"0.15"`, `"by":"99999999999999999999999999999999999999"`, 1))
	_, err := wide.Evaluate([]MethodInputValues{bound(t, "compute", "energy.grid", "Wh", "100000")})
	require.ErrorIs(t, err, ErrOverflow)

	// Two 38-digit operands that sum to 10^38 carry 39 significant digits.
	sum := mustParseMethod(t, `{"method_id":"usage.sum","version":1,"unit":"count","inputs":[{"name":"a","meter":"a","unit":"count"},{"name":"b","meter":"b","unit":"count"}],"steps":[{"id":"total","op":"add","of":["a","b"]}],"rounding":"exact","scale":0}`)
	_, err = sum.Evaluate([]MethodInputValues{
		bound(t, "a", "a", "count", "99999999999999999999999999999999999999"),
		bound(t, "b", "b", "count", "1"),
	})
	require.ErrorIs(t, err, ErrOverflow)
	require.NotErrorIs(t, err, ErrInexact)
}

// TestMethod_EvaluateHoldsTheSignificantDigitBoundary: 38 significant
// digits is the widest result a step admits, for a product and a quotient
// alike; one more is ErrOverflow, never a rounded value.
func TestMethod_EvaluateHoldsTheSignificantDigitBoundary(t *testing.T) {
	const widest = "99999999999999999999999999999999999999" // 38 nines
	scaled := func(op, by string) Method {
		doc := `{"method_id":"usage.wide","version":1,"unit":"count","inputs":[{"name":"usage","meter":"usage.count","unit":"count"}],"steps":[{"id":"scaled","op":"` + op + `","of":["usage"],"by":"` + by + `","unit":"count"}],"rounding":"exact","scale":0}`
		m, err := ParseMethod([]byte(doc))
		require.NoError(t, err)
		return m
	}
	for _, tc := range []struct {
		name, op, by, want string
	}{
		{"a 38-digit product", opMultiply, "1", widest},
		{"a 38-digit quotient", opDivide, "1", widest},
		{"a 39-digit product", opMultiply, "10", ""},
		{"a 39-digit quotient", opDivide, "0.1", ""},
		{"a 39-digit quotient by a half", opDivide, "0.5", ""},
	} {
		r, err := scaled(tc.op, tc.by).Evaluate([]MethodInputValues{bound(t, "usage", "usage.count", "count", widest)})
		if tc.want == "" {
			require.ErrorIs(t, err, ErrOverflow, tc.name)
			require.NotErrorIs(t, err, ErrInexact, tc.name)
			continue
		}
		require.NoError(t, err, tc.name)
		require.Equal(t, tc.want, r.Quantity.String(), tc.name)
	}
}

func TestMethod_EvaluateRefusesIncompatibleObservations(t *testing.T) {
	m := mustParseMethod(t, energyMethod)
	for name, alter := range map[string]func(*Component){
		"unit":             func(c *Component) { c.Unit = "J" },
		"meter":            func(c *Component) { c.Meter = "gas.volume" },
		"estimated":        func(c *Component) { c.Precision = PrecisionEstimated },
		"unknown":          func(c *Component) { c.Precision = PrecisionUnknown },
		"missing quantity": func(c *Component) { c.Quantity = nil },
		"other request":    func(c *Component) { c.RequestID = "req-2" },
		"other tenant":     func(c *Component) { c.TenantID = "tenant-2" },
		"other task":       func(c *Component) { c.TaskID = "task-2" },
	} {
		binding := bound(t, "compute", "energy.grid", "Wh", "1", "2")
		alter(&binding.Samples[1])
		_, err := m.Evaluate([]MethodInputValues{binding})
		require.Error(t, err, name)
	}
}

func TestMethod_EvaluateRefusesBadBindings(t *testing.T) {
	m := mustParseMethod(t, twoInputMethod)
	prompt := bound(t, "prompt", "tokens.input", "token", "1")
	completion := bound(t, "completion", "tokens.output", "token", "2")
	for name, bindings := range map[string][]MethodInputValues{
		"missing input":    {prompt},
		"unknown input":    {prompt, {Name: "cached", Samples: completion.Samples}},
		"duplicated input": {prompt, {Name: "prompt", Samples: prompt.Samples}},
		"no observations":  {prompt, {Name: "completion"}},
		"none bound":       nil,
	} {
		_, err := m.Evaluate(bindings)
		require.Error(t, err, name)
	}

	many := func(name, meter string, n int) MethodInputValues {
		b := MethodInputValues{Name: name}
		for i := 0; i < n; i++ {
			b.Samples = append(b.Samples, observation(t, meter, "token", "1"))
		}
		return b
	}
	_, err := m.Evaluate([]MethodInputValues{many("prompt", "tokens.input", 32), many("completion", "tokens.output", 32)})
	require.NoError(t, err, "64 observations is the bound")
	r, err := m.Evaluate([]MethodInputValues{many("prompt", "tokens.input", 32), many("completion", "tokens.output", 33)})
	require.Error(t, err, "65 observations")
	require.Equal(t, MethodResult{}, r)
}

func TestMethod_ZeroValueIsRefused(t *testing.T) {
	_, err := (Method{}).Evaluate([]MethodInputValues{{Name: "prompt", Samples: []Component{observation(t, "tokens.input", "token", "1")}}})
	require.Error(t, err)
	require.Equal(t, MethodPin{}, Method{}.Pin())
}

func TestParseMethod_PinBindsTheExactBytes(t *testing.T) {
	first := mustParseMethod(t, energyMethod)
	require.Equal(t, MethodPin{MethodID: "energy.cost", Version: 1, Digest: "c0791228bbea107ad43acbcab7dd35e22e55064725a3f0a80b2892b9ecd60456"}, first.Pin())
	require.Equal(t, first.Pin(), mustParseMethod(t, energyMethod).Pin(), "the same bytes are the same method")

	// The same meaning spelled with one more space is other bytes.
	respaced := mustParseMethod(t, strings.Replace(energyMethod, `"version":1,`, `"version":1, `, 1))
	require.Equal(t, first.Pin().MethodID, respaced.Pin().MethodID)
	require.NotEqual(t, first.Pin().Digest, respaced.Pin().Digest)

	bumped := mustParseMethod(t, strings.Replace(energyMethod, `"version":1,`, `"version":2,`, 1))
	require.EqualValues(t, 2, bumped.Pin().Version)
	require.NotEqual(t, first.Pin().Digest, bumped.Pin().Digest)
}

// TestMethod_ReplayingTheStoredDocumentRepeatsTheDecimal: a later
// application re-reads the stored bytes. It must land on the same decimal
// as the first one, written here independently of both evaluations.
func TestMethod_ReplayingTheStoredDocumentRepeatsTheDecimal(t *testing.T) {
	stored := []byte(energyMethod)
	bindings := []MethodInputValues{bound(t, "compute", "energy.grid", "Wh", "9007199254740993", "0.5")}

	admitted, err := mustParseMethod(t, string(stored)).Evaluate(bindings)
	require.NoError(t, err)
	reloaded, err := mustParseMethod(t, string(stored)).Evaluate(bindings)
	require.NoError(t, err)

	require.Equal(t, "1351079888211.149025", admitted.Quantity.String())
	require.Equal(t, "9007199254740993", bindings[0].Samples[0].Quantity.String())
	require.Equal(t, admitted, reloaded)
}

func TestParseMethod_Refuses(t *testing.T) {
	for _, tc := range []struct{ name, doc, old, want string }{
		{"model name", energyMethod, `"version":1,`, `"version":1,"model":"gpt-4",`},
		{"unknown input member", energyMethod, `"unit":"Wh"}]`, `"unit":"Wh","scale":1}]`},
		{"unknown step member", energyMethod, `"by":"1000",`, `"by":"1000","loop":3,`},
		{"duplicate member", energyMethod, `"version":1,`, `"version":1,"version":2,`},
		{"missing method id", energyMethod, `"method_id":"energy.cost",`, ``},
		{"missing version", energyMethod, `"version":1,`, ``},
		{"zero version", energyMethod, `"version":1,`, `"version":0,`},
		{"fractional version", energyMethod, `"version":1,`, `"version":1.5,`},
		{"text version", energyMethod, `"version":1,`, `"version":"1",`},
		{"padded method unit", energyMethod, `"unit":"USD","inputs"`, `"unit":" USD","inputs"`},
		{"unknown rounding", energyMethod, `"rounding":"exact"`, `"rounding":"bankers"`},
		{"missing rounding", energyMethod, `"rounding":"exact",`, ``},
		{"missing scale", energyMethod, `,"scale":18}`, `}`},
		{"scale above 18", energyMethod, `"scale":18`, `"scale":19`},
		{"negative scale", energyMethod, `"scale":18`, `"scale":-1`},
		{"text scale", energyMethod, `"scale":18`, `"scale":"18"`},
		{"missing inputs", energyMethod, `"inputs":[{"name":"compute","meter":"energy.grid","unit":"Wh"}],`, ``},
		{"no inputs", energyMethod, `"inputs":[`, `"inputs":[],`},
		{"padded input meter", energyMethod, `"meter":"energy.grid"`, `"meter":"energy.grid "`},
		{"missing steps", energyMethod, energySteps, ``},
		{"no steps", energyMethod, energySteps, `"steps":[],`},
		{"step without operands", energyMethod, `"of":["compute"],`, ``},
		{"empty step id", energyMethod, `"id":"kwh"`, `"id":""`},
		{"unknown operand", energyMethod, `"of":["kwh"]`, `"of":["joules"]`},
		{"step shadows an input", energyMethod, `"id":"kwh"`, `"id":"compute"`},
		{"duplicate step id", energyMethod, `"id":"cost"`, `"id":"kwh"`},
		{"unknown op", energyMethod, `"op":"divide"`, `"op":"power"`},
		{"constant missing", energyMethod, `"by":"1000",`, ``},
		{"constant null", energyMethod, `"by":"1000"`, `"by":null`},
		{"constant as a number", energyMethod, `"by":"1000"`, `"by":1000`},
		{"constant with exponent", energyMethod, `"by":"1000"`, `"by":"1e3"`},
		{"negative constant", energyMethod, `"by":"1000"`, `"by":"-1"`},
		{"constant past 18 fractional digits", energyMethod, `"by":"1000"`, `"by":"0.0000000000000000001"`},
		{"constant past 38 digits", energyMethod, `"by":"0.15"`, `"by":"123456789012345678901234567890123456789"`},
		{"two operands for a constant", energyMethod, `"of":["compute"]`, `"of":["compute","kwh"]`},
		{"constant step without unit", energyMethod, `"by":"1000","unit":"kWh"`, `"by":"1000"`},
		{"empty step unit", energyMethod, `"unit":"kWh"`, `"unit":""`},
		{"divide by zero", energyMethod, `"by":"1000"`, `"by":"0"`},
		{"divide by zero with zeros", energyMethod, `"by":"1000"`, `"by":"0.000"`},
		{"result is not the method unit", energyMethod, `"by":"0.15","unit":"USD"}`, `"by":"0.15","unit":"EUR"}`},
		{"trailing content", energyMethod, `"scale":18}`, `"scale":18} {}`},
		{"duplicate input name", twoInputMethod, `"name":"completion"`, `"name":"prompt"`},
		{"add of one operand", twoInputMethod, `"of":["prompt_cost","completion_cost"]`, `"of":["prompt_cost"]`},
		{"add with a constant", twoInputMethod, `"op":"add","of":[`, `"op":"add","by":"2","of":[`},
		{"add with a unit", twoInputMethod, `"op":"add","of":[`, `"op":"add","unit":"USD","of":[`},
		{"add of unlike units", twoInputMethod, `"of":["prompt_cost","completion_cost"]`, `"of":["prompt_cost","prompt"]`},
		{"add of a later step", twoInputMethod, `"of":["prompt"]`, `"of":["total"]`},
		{"add of itself", twoInputMethod, `"of":["prompt_cost","completion_cost"]`, `"of":["total","completion_cost"]`},
		{"input never read", twoInputMethod, `"of":["completion"]`, `"of":["prompt"]`},
		{"step never read", energyMethod, `"of":["kwh"]`, `"of":["compute"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Contains(t, tc.doc, tc.old, "the refused spelling must exist before it is rewritten")
			doc := strings.Replace(tc.doc, tc.old, tc.want, 1)
			m, err := ParseMethod([]byte(doc))
			require.Error(t, err)
			require.Equal(t, Method{}, m, "a refused document yields no method")
		})
	}
}

func TestParseMethod_RefusesOversizedDocuments(t *testing.T) {
	for name, doc := range map[string]string{
		"no bytes":   "",
		"null":       "null",
		"an array":   "[]",
		"17 inputs":  chainMethod(17, 1),
		"33 steps":   chainMethod(1, 33),
		"8193 bytes": strings.Repeat(" ", MaxMethodDocumentBytes-len(energyMethod)+1) + energyMethod,
	} {
		_, err := ParseMethod([]byte(doc))
		require.Error(t, err, name)
	}

	// The bounds themselves are admitted: one more byte would not be.
	require.Equal(t, 8192, MaxMethodDocumentBytes, "the SQL document bound is 8192 bytes")
	atBound, err := ParseMethod([]byte(strings.Repeat(" ", MaxMethodDocumentBytes-len(energyMethod)) + energyMethod))
	require.NoError(t, err)
	require.Equal(t, "chain", mustParseMethod(t, chainMethod(16, 1)).Pin().MethodID)
	require.Equal(t, "chain", mustParseMethod(t, chainMethod(1, 32)).Pin().MethodID)
	require.NotEqual(t, Method{}, atBound)
}

// chainMethod declares inputs in0.. and steps s0.. that read every input and
// double once per further step; every value keeps the unit u.
func chainMethod(inputs, steps int) string {
	names := make([]string, inputs)
	members := make([]string, inputs)
	for i := range names {
		names[i] = fmt.Sprintf(`"in%d"`, i)
		members[i] = fmt.Sprintf(`{"name":"in%d","meter":"m%d","unit":"u"}`, i, i)
	}
	chain := []string{`{"id":"s0","op":"multiply","of":["in0"],"by":"2","unit":"u"}`}
	if inputs > 1 {
		chain[0] = fmt.Sprintf(`{"id":"s0","op":"add","of":[%s]}`, strings.Join(names, ","))
	}
	for i := 1; i < steps; i++ {
		chain = append(chain, fmt.Sprintf(`{"id":"s%d","op":"multiply","of":["s%d"],"by":"2","unit":"u"}`, i, i-1))
	}
	return `{"method_id":"chain","version":1,"unit":"u","inputs":[` + strings.Join(members, ",") +
		`],"steps":[` + strings.Join(chain, ",") + `],"rounding":"exact","scale":0}`
}
