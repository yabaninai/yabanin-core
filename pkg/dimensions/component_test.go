package dimensions

// Component validation tests: closed vocabularies, aggregated problems, and a
// negative-control table whose expected problem text is hand-written.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func timeZero() time.Time { return time.Time{} }

func TestPrecision_Validate(t *testing.T) {
	for _, p := range []Precision{PrecisionExact, PrecisionEstimated, PrecisionUnknown} {
		if !p.InClosedSet() {
			t.Errorf("precision %q should be in the closed set", p)
		}
		if err := p.Validate(); err != nil {
			t.Errorf("precision %q: %v", p, err)
		}
	}
	bad := Precision("approximate")
	if bad.InClosedSet() {
		t.Error("approximate should not be in the closed set")
	}
	err := bad.Validate()
	if err == nil || !strings.Contains(err.Error(), `precision must be exact, estimated or unknown, got "approximate"`) {
		t.Errorf("precision error = %v, want closed-set message", err)
	}
}

func TestLifecycle_Validate(t *testing.T) {
	for _, l := range []Lifecycle{LifecycleProvisional, LifecycleFinal, LifecycleCorrected} {
		if !l.InClosedSet() || l.Validate() != nil {
			t.Errorf("lifecycle %q should validate", l)
		}
	}
	err := Lifecycle("revoked").Validate()
	if err == nil || !strings.Contains(err.Error(), `lifecycle must be provisional, final or corrected, got "revoked"`) {
		t.Errorf("lifecycle error = %v, want closed-set message", err)
	}
}

func TestBoundary_Validate(t *testing.T) {
	for _, b := range []Boundary{BoundaryMeasurement, BoundaryAllocation} {
		if !b.InClosedSet() || b.Validate() != nil {
			t.Errorf("boundary %q should validate", b)
		}
	}
	err := Boundary("guess").Validate()
	if err == nil || !strings.Contains(err.Error(), `boundary must be measurement or allocation, got "guess"`) {
		t.Errorf("boundary error = %v, want closed-set message", err)
	}
}

func TestValidate_AggregatesProblems(t *testing.T) {
	err := Component{}.Validate()
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("empty component err = %v, want ValidationError", err)
	}
	if len(ve.Problems) < 10 {
		t.Errorf("problem count = %d, want at least 10", len(ve.Problems))
	}
	for _, want := range []string{
		"component_id is required",
		"meter is required",
		"event_time is required",
		"effective_time is required",
		"precision must be exact",
	} {
		if !strings.Contains(ve.Error(), want) {
			t.Errorf("aggregated error %q missing %q", ve.Error(), want)
		}
	}
}

// assertProblem validates c (after mutate) and fails unless some aggregated
// problem contains want.
func assertProblem(t *testing.T, c Component, mutate func(*Component), want string) {
	t.Helper()
	if mutate != nil {
		mutate(&c)
	}
	var ve *ValidationError
	if !errors.As(c.Validate(), &ve) {
		t.Fatalf("expected a validation problem %q, got none", want)
	}
	for _, p := range ve.Problems {
		if strings.Contains(p, want) {
			return
		}
	}
	t.Fatalf("validation problems %v lack %q", ve.Problems, want)
}

// assertNoProblem validates c (after mutate) and fails if any aggregated
// problem contains unwanted.
func assertNoProblem(t *testing.T, c Component, mutate func(*Component), unwanted string) {
	t.Helper()
	if mutate != nil {
		mutate(&c)
	}
	var ve *ValidationError
	if !errors.As(c.Validate(), &ve) {
		return
	}
	for _, p := range ve.Problems {
		if strings.Contains(p, unwanted) {
			t.Fatalf("validation problems %v should not contain %q", ve.Problems, unwanted)
		}
	}
}

// Each row proves the rule fires (mutate) and that the problem really comes
// from that rule: negate repairs exactly the condition mutate broke, on the
// same record, so the named problem disappears while everything else stays.
func TestValidate_NegativeControls(t *testing.T) {
	tests := []struct {
		name   string
		base   func() Component
		mutate func(*Component)
		negate func(*Component)
		want   string
	}{
		{
			name:   "exact without quantity",
			base:   usdFixture,
			mutate: func(c *Component) { c.Quantity = nil },
			negate: func(c *Component) {
				q := mustParseDecimal("0.02")
				c.Quantity = &q
			},
			want: "quantity is required when precision is exact",
		},
		{
			name: "estimated with neither quantity nor bounds",
			base: energyFixture,
			mutate: func(c *Component) {
				c.Quantity = nil
				c.Bounds = nil
			},
			negate: func(c *Component) { c.Bounds = &Bounds{Lower: decPtr("0.4"), Upper: decPtr("0.6")} },
			want:   "quantity or bounds is required when precision is estimated",
		},
		{
			name: "unknown with quantity",
			base: emissionsFixture,
			mutate: func(c *Component) {
				q := mustParseDecimal("0.5")
				c.Quantity = &q
			},
			negate: func(c *Component) { c.Quantity = nil },
			want:   "quantity must be absent when precision is unknown",
		},
		{
			name: "exact with bounds",
			base: usdFixture,
			mutate: func(c *Component) {
				c.Bounds = &Bounds{Lower: decPtr("0.01"), Upper: decPtr("0.03")}
			},
			negate: func(c *Component) { c.Bounds = nil },
			want:   "bounds are only valid when precision is estimated",
		},
		{
			name: "one-sided bounds lower only",
			base: energyFixture,
			mutate: func(c *Component) {
				c.Bounds = &Bounds{Lower: decPtr("0.4")}
			},
			negate: func(c *Component) { c.Bounds.Upper = decPtr("0.6") },
			want:   "bounds require both lower and upper",
		},
		{
			name: "one-sided bounds upper only",
			base: energyFixture,
			mutate: func(c *Component) {
				c.Bounds = &Bounds{Upper: decPtr("0.6")}
			},
			negate: func(c *Component) { c.Bounds.Lower = decPtr("0.4") },
			want:   "bounds require both lower and upper",
		},
		{
			name: "lower above upper",
			base: energyFixture,
			mutate: func(c *Component) {
				c.Bounds = &Bounds{Lower: decPtr("0.6"), Upper: decPtr("0.4")}
			},
			negate: func(c *Component) { c.Bounds = &Bounds{Lower: decPtr("0.4"), Upper: decPtr("0.6")} },
			want:   "bounds lower must not exceed upper",
		},
		{
			name:   "estimated quantity outside its own bounds",
			base:   energyFixture,
			mutate: func(c *Component) { c.Quantity = decPtr("3") },
			negate: func(c *Component) { c.Quantity = nil },
			want:   "estimated quantity must lie within bounds",
		},
		{
			name:   "missing factor version for exact",
			base:   usdFixture,
			mutate: func(c *Component) { c.FactorVersion = "" },
			negate: func(c *Component) { c.FactorVersion = "pricefile-2026-06" },
			want:   "factor_version is required",
		},
		{
			name:   "missing factor version for estimated",
			base:   energyFixture,
			mutate: func(c *Component) { c.FactorVersion = "" },
			negate: func(c *Component) { c.FactorVersion = "node-meter-calibration-2026-05" },
			want:   "factor_version is required",
		},
		{
			name:   "corrected without lineage",
			base:   usdFixture,
			mutate: func(c *Component) { c.Lifecycle = LifecycleCorrected },
			negate: func(c *Component) {
				c.CorrectsComponentID = "comp-req-0001-x"
				c.CoverageMeters = []string{"money.usd"}
			},
			want: "corrects_component_id is required when lifecycle is corrected",
		},
		{
			name: "corrected self-reference",
			base: usdFixture,
			mutate: func(c *Component) {
				c.Lifecycle = LifecycleCorrected
				c.CorrectsComponentID = c.ComponentID
				c.CoverageMeters = []string{"money.usd"}
			},
			negate: func(c *Component) { c.CorrectsComponentID = "comp-req-0001-x" },
			want:   "corrects_component_id must not equal component_id",
		},
		{
			name: "corrected without coverage meters",
			base: usdFixture,
			mutate: func(c *Component) {
				c.Lifecycle = LifecycleCorrected
				c.CorrectsComponentID = "comp-req-0001-x"
			},
			negate: func(c *Component) { c.CoverageMeters = []string{"money.usd"} },
			want:   "coverage_meters is required when lifecycle is corrected",
		},
		{
			name: "corrected with invalid coverage entry",
			base: usdFixture,
			mutate: func(c *Component) {
				c.Lifecycle = LifecycleCorrected
				c.CorrectsComponentID = "comp-req-0001-x"
				c.CoverageMeters = []string{"money.usd", ""}
			},
			negate: func(c *Component) { c.CoverageMeters = []string{"money.usd"} },
			want:   "coverage_meters[1] is required",
		},
		{
			name: "corrected coverage omits the corrected meter",
			base: usdFixture,
			mutate: func(c *Component) {
				c.Lifecycle = LifecycleCorrected
				c.CorrectsComponentID = "comp-req-0001-x"
				c.CoverageMeters = []string{"energy.it"}
			},
			negate: func(c *Component) { c.CoverageMeters = []string{"money.usd"} },
			want:   "coverage_meters must include the corrected meter",
		},
		{
			name:   "provisional with corrects_component_id",
			base:   usdFixture,
			mutate: func(c *Component) { c.CorrectsComponentID = "comp-req-0001-x" },
			negate: func(c *Component) { c.CorrectsComponentID = "" },
			want:   "corrects_component_id is only valid when lifecycle is corrected",
		},
		{
			name: "final with corrects_component_id",
			base: energyFixture,
			mutate: func(c *Component) {
				c.CorrectsComponentID = "comp-req-0001-x"
			},
			negate: func(c *Component) { c.CorrectsComponentID = "" },
			want:   "corrects_component_id is only valid when lifecycle is corrected",
		},
		{
			name:   "provisional with coverage meters",
			base:   usdFixture,
			mutate: func(c *Component) { c.CoverageMeters = []string{"money.usd"} },
			negate: func(c *Component) { c.CoverageMeters = nil },
			want:   "coverage_meters is only valid when lifecycle is corrected",
		},
		{
			name:   "zero event time",
			base:   usdFixture,
			mutate: func(c *Component) { c.EventTime = timeZero() },
			negate: func(c *Component) { c.EventTime = fixtureTime },
			want:   "event_time is required",
		},
		{
			name:   "zero effective time",
			base:   usdFixture,
			mutate: func(c *Component) { c.EffectiveTime = timeZero() },
			negate: func(c *Component) { c.EffectiveTime = fixtureTime },
			want:   "effective_time is required",
		},
		{
			name:   "identifier over 128 bytes",
			base:   usdFixture,
			mutate: func(c *Component) { c.SourceRef = strings.Repeat("a", 129) },
			negate: func(c *Component) { c.SourceRef = "req-2026-06-01-0001-usd" },
			want:   "source_ref exceeds 128 bytes",
		},
		{
			name:   "identifier not valid UTF-8",
			base:   usdFixture,
			mutate: func(c *Component) { c.SourceRef = "\xff\xfe" },
			negate: func(c *Component) { c.SourceRef = "req-2026-06-01-0001-usd" },
			want:   "source_ref is not valid UTF-8",
		},
		{
			name:   "identifier with control byte",
			base:   usdFixture,
			mutate: func(c *Component) { c.SourceRef = "req\x0001" },
			negate: func(c *Component) { c.SourceRef = "req-2026-06-01-0001-usd" },
			want:   "source_ref must not contain control bytes",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// One record: corrupt it, observe the named problem, repair
			// exactly that condition, observe the problem gone.
			c := tc.base()
			tc.mutate(&c)
			assertProblem(t, c, nil, tc.want)
			tc.negate(&c)
			assertNoProblem(t, c, nil, tc.want)
		})
	}
}

func TestValidate_EstimatedAllowsQuantityAndBoundsTogether(t *testing.T) {
	c := energyFixture()
	q := mustParseDecimal("0.5")
	c.Quantity = &q
	if err := c.Validate(); err != nil {
		t.Errorf("estimated with quantity and bounds should validate: %v", err)
	}
}

// A point quantity outside the record's own stated range contradicts the
// estimate; values at either boundary are the range's edge, not outside it.
func TestValidate_EstimatedQuantityMustLieWithinBounds(t *testing.T) {
	for _, outside := range []string{"0.3", "3", "0.7"} {
		c := energyFixture()
		c.Quantity = decPtr(outside)
		assertProblem(t, c, nil, "estimated quantity must lie within bounds")
	}
	for _, inside := range []string{"0.4", "0.5", "0.6"} {
		c := energyFixture()
		c.Quantity = decPtr(inside)
		if err := c.Validate(); err != nil {
			t.Errorf("quantity %s at or between the bounds should validate: %v", inside, err)
		}
	}
}

func TestValidate_AggregatesUnrelatedProblems(t *testing.T) {
	c := usdFixture()
	c.Quantity = nil
	c.EventTime = timeZero()
	var ve *ValidationError
	if !errors.As(c.Validate(), &ve) {
		t.Fatal("expected ValidationError")
	}
	joined := ve.Error()
	for _, want := range []string{"quantity is required when precision is exact", "event_time is required"} {
		if !strings.Contains(joined, want) {
			t.Errorf("aggregated error %q missing %q", joined, want)
		}
	}
	if len(ve.Problems) != 2 {
		t.Errorf("problem count = %d, want 2", len(ve.Problems))
	}
}

func TestUnmarshal_RejectsJSONNumberQuantity(t *testing.T) {
	var c Component
	err := json.Unmarshal([]byte(`{"quantity": 0.02}`), &c)
	if !errors.Is(err, ErrJSONNumber) {
		t.Errorf("quantity as JSON number err = %v, want ErrJSONNumber", err)
	}
}

func TestUnmarshal_MalformedTimestampFailsAtDecode(t *testing.T) {
	var c Component
	doc := `{"event_id":"evt","event_time":"June 1, 2026 at noon"}`
	err := json.Unmarshal([]byte(doc), &c)
	if err == nil {
		t.Error("malformed RFC3339 timestamp must fail at decode, not validation")
	}
	var ve *ValidationError
	if errors.As(err, &ve) {
		t.Errorf("decode error should not be a ValidationError: %v", err)
	}
}

func TestUnmarshal_OneSidedBoundsJSON(t *testing.T) {
	var c Component
	doc := `{"bounds": {"lower": "0.4"}, "precision": "estimated"}`
	if err := json.Unmarshal([]byte(doc), &c); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if c.Bounds == nil || c.Bounds.Upper != nil {
		t.Fatal("missing upper bound must stay a nil pointer")
	}
	assertProblem(t, c, nil, "bounds require both lower and upper")
}

// A missing bound side must survive a marshal/decode roundtrip as absence:
// serializing the zero Decimal would fabricate a measured zero ("0" reads
// back as a real bound) and the re-decoded record would wrongly validate.
func TestBoundsRoundtrip_PreservesMissingSide(t *testing.T) {
	var c Component
	doc := `{"bounds": {"upper": "0.6"}, "precision": "estimated"}`
	if err := json.Unmarshal([]byte(doc), &c); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if c.Bounds == nil || c.Bounds.Lower != nil {
		t.Fatalf("missing lower bound must stay a nil pointer, got %v", c.Bounds)
	}
	assertProblem(t, c, nil, "bounds require both lower and upper")

	blob := mustMarshal(t, c)
	if strings.Contains(string(blob), `"lower":"0"`) {
		t.Errorf("roundtrip fabricated a measured zero lower bound: %s", blob)
	}
	var rt Component
	if err := json.Unmarshal(blob, &rt); err != nil {
		t.Fatalf("re-decode: %v", err)
	}
	if rt.Bounds == nil || rt.Bounds.Lower != nil {
		t.Errorf("lower bound must still be nil after the roundtrip, got %v", rt.Bounds)
	}
	assertProblem(t, rt, nil, "bounds require both lower and upper")
}

// An explicit zero lower bound is a meaningful measured value and must stay
// a real zero through a roundtrip, not decay into a nil "absent" side.
func TestBoundsRoundtrip_ExplicitZeroStaysZero(t *testing.T) {
	var c Component
	doc := `{"bounds": {"lower": "0", "upper": "0.6"}, "precision": "estimated"}`
	if err := json.Unmarshal([]byte(doc), &c); err != nil {
		t.Fatalf("decode: %v", err)
	}
	assertNoProblem(t, c, nil, "bounds")
	assertZeroLower(t, c)
	var rt Component
	if err := json.Unmarshal(mustMarshal(t, c), &rt); err != nil {
		t.Fatalf("re-decode: %v", err)
	}
	assertZeroLower(t, rt)
}

func assertZeroLower(t *testing.T, c Component) {
	t.Helper()
	if c.Bounds == nil || c.Bounds.Lower == nil {
		t.Fatalf("bounds = %v, want an explicit zero lower bound", c.Bounds)
	}
	if got := c.Bounds.Lower.String(); got != "0" {
		t.Errorf("lower bound = %s, want explicit 0", got)
	}
}

func TestDeliveryKey(t *testing.T) {
	got := usdFixture().DeliveryKey()
	want := "tenant-acme\x00evt-2026-06-01-0001"
	if got != want {
		t.Errorf("DeliveryKey() = %q, want %q", got, want)
	}
	if credits := creditsFixture().DeliveryKey(); credits != got {
		t.Errorf("credits key = %q; same tenant+event must dedup across meters", credits)
	}
}

func TestSumExact(t *testing.T) {
	tests := []struct {
		name      string
		component func() Component
		meter     string
		unit      string
		want      string
		wantErr   string
	}{
		{
			name:      "single exact usd component",
			component: usdFixture,
			meter:     "money.usd", unit: "USD",
			want: "0.02",
		},
		{
			name:      "second exact usd component",
			component: correctionSuccessorFixture,
			meter:     "money.usd", unit: "USD",
			want: "0.03",
		},
		{
			name: "estimated component is not summed silently",
			component: func() Component {
				c := energyFixture()
				c.Meter, c.Unit = "money.usd", "USD"
				return c
			},
			meter: "money.usd", unit: "USD",
			wantErr: `precision "estimated" is not exact`,
		},
		{
			name:      "foreign unit is not summed",
			component: usdFixture,
			meter:     "money.usd", unit: "EUR",
			wantErr: "does not match",
		},
		{
			name: "exact component without quantity is not summed as zero",
			component: func() Component {
				c := usdFixture()
				c.Quantity = nil
				return c
			},
			meter: "money.usd", unit: "USD",
			wantErr: "has no quantity",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SumExact([]Component{tc.component()}, tc.meter, tc.unit)
			switch {
			case tc.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("err = %v, want containing %q", err, tc.wantErr)
				}
			case err != nil:
				t.Errorf("unexpected error: %v", err)
			case got.String() != tc.want:
				t.Errorf("sum = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestSumExact_MultipleComponentsAndEmpty(t *testing.T) {
	total, err := SumExact([]Component{usdFixture(), correctionSuccessorFixture()}, "money.usd", "USD")
	if err != nil {
		t.Fatalf("sum of two exact usd components: %v", err)
	}
	if total.String() != "0.05" {
		t.Errorf("total = %s, want 0.05", total)
	}
	empty, err := SumExact(nil, "money.usd", "USD")
	if err != nil || empty.String() != "0" {
		t.Errorf("empty sum = %s, %v; want 0, nil", empty, err)
	}
}

func TestSumExact_OverflowPropagates(t *testing.T) {
	nines := mustParseDecimal(strings.Repeat("9", 38))
	c := usdFixture()
	c.Quantity = &nines
	_, err := SumExact([]Component{c, c}, "money.usd", "USD")
	if !errors.Is(err, ErrOverflow) {
		t.Errorf("overflow err = %v, want ErrOverflow", err)
	}
}

func TestValidateIdentifier_AcceptsExactValues(t *testing.T) {
	for _, s := range []string{"energy.grid", "Wh", "grid energy", "a\u00a0b", strings.Repeat("m", maxIDBytes)} {
		if err := ValidateIdentifier("meter", s); err != nil {
			t.Errorf("ValidateIdentifier(meter, %q) = %v, want nil: whitespace is only refused at the edges", s, err)
		}
	}
}

func TestValidateIdentifier_KeepsTheBaseRule(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{"empty", "", "meter is required"},
		{"too long", strings.Repeat("m", maxIDBytes+1), "meter exceeds 128 bytes"},
		{"invalid UTF-8", "\xff", "meter is not valid UTF-8"},
		{"control byte", "grid\tmeter", "meter must not contain control bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateIdentifier("meter", tc.value)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ValidateIdentifier(meter, %q) = %v, want %q", tc.value, err, tc.want)
			}
		})
	}
}

func TestValidateIdentifier_RefusesEdgeWhitespace(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"leading space", " Wh"},
		{"trailing space", "Wh "},
		{"whitespace only", "   "},
		{"single space", " "},
		{"leading no-break space", "\u00a0Wh"},
		{"trailing no-break space", "Wh\u00a0"},
		{"leading next line", "\u0085Wh"},
		{"ideographic space only", "\u3000"},
		{"max length ending in a space", strings.Repeat("m", maxIDBytes-1) + " "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateIdentifier("unit", tc.value)
			if err == nil || !strings.Contains(err.Error(), "unit must not begin or end with whitespace") {
				t.Errorf("ValidateIdentifier(unit, %q) = %v, want the edge-whitespace refusal", tc.value, err)
			}
		})
	}
}

// TestComponent_CSVExternalIDIsStoredIdentityNotDeliveryMember: the ID is
// validated by the identifier rule the CSV import files a row under, and it
// is no member of the component's JSON form, so a delivery cannot assign it.
func TestComponent_CSVExternalIDIsStoredIdentityNotDeliveryMember(t *testing.T) {
	assertNoProblem(t, usdFixture(), func(c *Component) { c.CSVExternalID = "delivery-41" }, "csv_external_id")
	assertProblem(t, usdFixture(), func(c *Component) { c.CSVExternalID = " delivery-41" },
		`csv_external_id must not begin or end with whitespace, got " delivery-41"`)
	assertProblem(t, usdFixture(), func(c *Component) { c.CSVExternalID = strings.Repeat("d", maxIDBytes+1) },
		"csv_external_id exceeds 128 bytes")

	wire, err := json.Marshal(func() Component { c := usdFixture(); c.CSVExternalID = "delivery-41"; return c }())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(wire), "csv_external_id") || strings.Contains(string(wire), "delivery-41") {
		t.Errorf("the component's JSON form must not carry the stored CSV identity: %s", wire)
	}
}

func TestJSONRepresentableInstant_MatchesWhatEncodingJSONWrites(t *testing.T) {
	for _, tc := range []struct {
		name    string
		instant string
		want    bool
	}{
		{"the first instant of year 0000", "0000-01-01T00:00:00Z", true},
		{"the last instant of year 9999", "9999-12-31T23:59:59.999999999Z", true},
		{"the last instant of year 0000 behind an offset", "0000-01-01T01:00:00+01:00", true},
		{"the second before year 0000", "0000-01-01T00:59:59+01:00", false},
		{"the second after year 9999", "9999-12-31T19:00:00-05:00", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at, err := time.Parse(time.RFC3339Nano, tc.instant)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.instant, err)
			}
			if got := JSONRepresentableInstant(at); got != tc.want {
				t.Errorf("JSONRepresentableInstant(%s) = %v, want %v", tc.instant, got, tc.want)
			}
			// encoding/json is the oracle: the rule must agree with it.
			if _, err := json.Marshal(at.UTC()); (err == nil) != tc.want {
				t.Errorf("json.Marshal(UTC(%s)) error = %v, want encodable = %v", tc.instant, err, tc.want)
			}
		})
	}
}

func TestValidateJSONInstants_NamesEachFieldOutsideTheJSONYears(t *testing.T) {
	before, err := time.Parse(time.RFC3339Nano, "0000-01-01T00:59:59+01:00")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	inside, err := time.Parse(time.RFC3339Nano, "2026-11-24T10:15:30Z")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for _, tc := range []struct {
		name string
		c    Component
		want string
	}{
		{"event_time", Component{EventTime: before, EffectiveTime: inside}, "event_time must fall in the years 0000 to 9999 of the UTC calendar"},
		{"effective_time", Component{EventTime: inside, EffectiveTime: before}, "effective_time must fall in the years 0000 to 9999 of the UTC calendar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.c.ValidateJSONInstants()
			var invalid *ValidationError
			if !errors.As(err, &invalid) || len(invalid.Problems) != 1 || invalid.Problems[0] != tc.want {
				t.Errorf("ValidateJSONInstants() = %v, want one problem %q", err, tc.want)
			}
		})
	}
	if err := (Component{EventTime: inside, EffectiveTime: inside}).ValidateJSONInstants(); err != nil {
		t.Errorf("instants inside the JSON years must pass, got %v", err)
	}
}

func TestValidate_KeepsTheWiderStorageDomain(t *testing.T) {
	// The JSON read-back rule is deliberately not part of the component
	// contract: a caller of the plain store may persist an instant that a
	// JSON reader cannot send back.
	outside, err := time.Parse(time.RFC3339Nano, "9999-12-31T19:00:00-05:00")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	quantity, err := ParseDecimal("1")
	if err != nil {
		t.Fatalf("parse decimal: %v", err)
	}
	c := Component{
		ComponentID: "comp-energy", EventID: "evt-1", RequestID: "req-1", TenantID: "tenant-a",
		Meter: "energy.grid", Unit: "Wh", Quantity: &quantity,
		SourceKind: "telemetry", SourceRef: "node-meter", Method: "meter-read", FactorVersion: "ef-v1",
		EventTime: outside, EffectiveTime: outside,
		Boundary: BoundaryMeasurement, Precision: PrecisionExact, Lifecycle: LifecycleProvisional,
	}
	if err := c.Validate(); err != nil {
		t.Errorf("Validate() = %v, want nil: the storage contract is wider than the JSON rule", err)
	}
	if err := c.ValidateJSONInstants(); err == nil {
		t.Error("ValidateJSONInstants() = nil, want the read-back refusal")
	}
}

func TestValidateWireInstant_LosslessProfileOnly(t *testing.T) {
	for _, accepted := range []string{
		"2026-11-24T10:15:30Z", "2026-11-24T10:15:30.5Z", "2026-11-24T10:15:30.123456789Z",
		"2026-11-24T11:15:30.123456789+01:00", "2026-11-23T10:00:00+14:00", "2026-11-25T12:00:00-12:00",
		"0000-01-01T00:00:00Z", "9999-12-31T23:59:59.999999999Z",
	} {
		if err := ValidateWireInstant("event_time", accepted); err != nil {
			t.Errorf("ValidateWireInstant(%q) = %v, want nil", accepted, err)
		}
		if _, err := time.Parse(time.RFC3339Nano, accepted); err != nil {
			t.Errorf("%q must stay parseable: %v", accepted, err)
		}
	}
	for _, refused := range []string{
		"2026-11-24T10:15:30.1234567891Z", "2026-11-24T10:15:30,5Z", "2026-11-24t10:15:30Z",
		"2026-11-24T10:15:30+24:00", "2026-11-24T10:15:30+23:60", "2026-11-24T10:15:30-24:00",
		"2026-11-24T10:15:30+01:60", "2026-11-24T1:00:00Z", "2026-11-24 10:15:30Z", "2026-11-24T10:15:30",
	} {
		err := ValidateWireInstant("event_time", refused)
		if err == nil || !strings.Contains(err.Error(), "event_time must be an RFC3339 timestamp") {
			t.Errorf("ValidateWireInstant(%q) = %v, want the profile refusal", refused, err)
		}
	}
}
