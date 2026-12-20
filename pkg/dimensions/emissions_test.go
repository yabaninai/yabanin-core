package dimensions

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// testEmissionPack is a hand-written pack: a modeled 2025 grid factor with
// a range, its measured 2026 successor, a per-token inference factor, and
// a factor the pack declares without a value.
const testEmissionPack = `{"schema_version":"emission.factors.v1","pack_id":"test.factors","factors":[
{"factor_id":"grid.eu","version":1,"region":"EU","provider":"grid","valid_from":"2025-01-01","valid_to":"2025-12-31","value":"0.276","unit":"kWh","uncertainty":{"class":"modeled","lower":"0.2","upper":"0.4"}},
{"factor_id":"grid.eu","version":2,"region":"EU","provider":"grid","valid_from":"2026-01-01","valid_to":"2026-12-31","value":"0.25","unit":"kWh","uncertainty":{"class":"measured"}},
{"factor_id":"inference.us","version":1,"region":"US","provider":"inference","valid_from":"2026-01-01","valid_to":"2026-12-31","value":"0.00005","unit":"token","uncertainty":{"class":"modeled","lower":"0.00004","upper":"0.00006"}},
{"factor_id":"grid.apac","version":1,"region":"APAC","provider":"grid","valid_from":"2026-01-01","valid_to":"2026-12-31","unit":"kWh","uncertainty":{"class":"unknown"}}
]}`

// testEmissionPackDigest is sha256sum of the exact testEmissionPack bytes.
const testEmissionPackDigest = "fc7908967aa84ebe4298bcd2217ec13032fe94307326c2f88acf029cfb24335a"

// tenthPack converts one unit at a tenth of a gram: 0.1 × 3 is the decimal
// 0.3 that a float64 carrier cannot return.
const tenthPack = `{"schema_version":"emission.factors.v1","pack_id":"tenth","factors":[{"factor_id":"tenth","version":1,"region":"X","provider":"p","valid_from":"2026-01-01","valid_to":"2026-12-31","value":"0.1","unit":"u","uncertainty":{"class":"measured"}}]}`

// wideRangePack states a range far above its value, so a quantity can scale
// the value into the decimal limits and the upper bound out of them.
const wideRangePack = `{"schema_version":"emission.factors.v1","pack_id":"wide","factors":[{"factor_id":"wide","version":1,"region":"X","provider":"p","valid_from":"2026-01-01","valid_to":"2026-12-31","value":"0.001","unit":"u","uncertainty":{"class":"modeled","lower":"0.001","upper":"99999999999999999999999999999999999999"}}]}`

func mustParseEmissionPack(t *testing.T, doc string) EmissionPack {
	t.Helper()
	p, err := ParseEmissionPack([]byte(doc))
	require.NoError(t, err)
	return p
}

// on returns the query for region, provider and unit on a UTC calendar date.
func on(region, provider, unit, date string) EmissionQuery {
	day, err := time.Parse("2006-01-02", date)
	if err != nil {
		panic(err)
	}
	return EmissionQuery{Region: region, Provider: provider, Unit: unit, At: day}
}

// grid2025 is the query the modeled 2025 grid factor answers.
func grid2025() EmissionQuery { return on("EU", "grid", "kWh", "2025-06-15") }

func TestEmissionPack_EvaluateIsExactAndCarriesProvenance(t *testing.T) {
	p := mustParseEmissionPack(t, testEmissionPack)

	r, err := p.Evaluate(grid2025(), mustParseDecimal("3.5"))
	require.NoError(t, err)
	// 3.5 kWh × 0.276 gCO2e/kWh = 0.966 gCO2e; the range is 3.5 × 0.2 .. 3.5 × 0.4, by hand.
	require.Equal(t, EmissionResult{
		FactorID: "grid.eu", Version: 1, Unit: "gCO2e", Uncertainty: UncertaintyModeled,
		Quantity: decPtr("0.966"), Bounds: &Bounds{Lower: decPtr("0.7"), Upper: decPtr("1.4")},
	}, r)

	// The 2026 successor is measured and states no range.
	r, err = p.Evaluate(on("EU", "grid", "kWh", "2026-06-15"), mustParseDecimal("3.5"))
	require.NoError(t, err)
	require.Equal(t, EmissionResult{
		FactorID: "grid.eu", Version: 2, Unit: "gCO2e", Uncertainty: UncertaintyMeasured, Quantity: decPtr("0.875"),
	}, r)

	// 1,000,000 tokens × 0.00005 gCO2e/token = 50; the range is 40 .. 60.
	r, err = p.Evaluate(on("US", "inference", "token", "2026-03-01"), mustParseDecimal("1000000"))
	require.NoError(t, err)
	require.Equal(t, EmissionResult{
		FactorID: "inference.us", Version: 1, Unit: "gCO2e", Uncertainty: UncertaintyModeled,
		Quantity: decPtr("50"), Bounds: &Bounds{Lower: decPtr("40"), Upper: decPtr("60")},
	}, r)
}

// TestEmissionPack_MissingOrExpiredFactorIsUnknownNeverZero: no factor for
// the region, the provider, the unit or the date answers with an unknown
// result and no number, whatever the quantity — an explicit zero included.
func TestEmissionPack_MissingOrExpiredFactorIsUnknownNeverZero(t *testing.T) {
	p := mustParseEmissionPack(t, testEmissionPack)
	unknown := EmissionResult{Unit: "gCO2e", Uncertainty: UncertaintyUnknown}
	for name, q := range map[string]EmissionQuery{
		"another region":          on("ZZ", "grid", "kWh", "2025-06-15"),
		"another provider":        on("EU", "vendor", "kWh", "2025-06-15"),
		"another unit":            on("EU", "grid", "Wh", "2025-06-15"),
		"before the first factor": on("EU", "grid", "kWh", "2024-12-31"),
		"after the last factor":   on("EU", "grid", "kWh", "2027-01-01"),
	} {
		for _, quantity := range []string{"3.5", "0"} {
			r, err := p.Evaluate(q, mustParseDecimal(quantity))
			require.NoError(t, err, name)
			require.Equal(t, unknown, r, "%s over %s", name, quantity)
		}
	}
	require.Nil(t, unknown.Quantity)
	// A missing factor needs no quantity: the never-set value is an error
	// only under a present factor.
	r, err := p.Evaluate(on("ZZ", "grid", "kWh", "2025-06-15"), Decimal{})
	require.NoError(t, err)
	require.Equal(t, unknown, r)
}

func TestEmissionPack_UnknownFactorCitesItselfWithoutANumber(t *testing.T) {
	p := mustParseEmissionPack(t, testEmissionPack)
	r, err := p.Evaluate(on("APAC", "grid", "kWh", "2026-06-15"), mustParseDecimal("3.5"))
	require.NoError(t, err)
	require.Equal(t, EmissionResult{FactorID: "grid.apac", Version: 1, Unit: "gCO2e", Uncertainty: UncertaintyUnknown}, r)
}

// TestEmissionPack_ValidityWindowIncludesBothDates: a factor applies on its
// first and last calendar date alike, read from the query's UTC date.
func TestEmissionPack_ValidityWindowIncludesBothDates(t *testing.T) {
	p := mustParseEmissionPack(t, testEmissionPack)
	for _, tc := range []struct {
		at      string
		version int32
		want    string
	}{
		{"2025-12-31T23:59:59Z", 1, "0.276"},
		{"2026-01-01T00:00:00Z", 2, "0.25"},
		{"2026-01-01T02:00:00+03:00", 1, "0.276"},
	} {
		at, err := time.Parse(time.RFC3339, tc.at)
		require.NoError(t, err)
		r, err := p.Evaluate(EmissionQuery{Region: "EU", Provider: "grid", Unit: "kWh", At: at}, mustParseDecimal("1"))
		require.NoError(t, err)
		require.Equal(t, tc.want, r.Quantity.String(), tc.at)
		require.Equal(t, tc.version, r.Version, tc.at)
	}
}

// TestEmissionPack_ExplicitZeroQuantityIsAKnownZero: a present factor over
// an explicit zero reports zero — the only way a zero is ever reported.
func TestEmissionPack_ExplicitZeroQuantityIsAKnownZero(t *testing.T) {
	p := mustParseEmissionPack(t, testEmissionPack)
	r, err := p.Evaluate(grid2025(), mustParseDecimal("0"))
	require.NoError(t, err)
	require.Equal(t, "0", r.Quantity.String())
	require.Equal(t, &Bounds{Lower: decPtr("0"), Upper: decPtr("0")}, r.Bounds, "the range scales with the quantity")
	require.Equal(t, UncertaintyModeled, r.Uncertainty)
}

func TestEmissionPack_EvaluateRefusesBadQueriesAndZeroPack(t *testing.T) {
	p := mustParseEmissionPack(t, testEmissionPack)
	good := grid2025()
	for name, bad := range map[string]EmissionQuery{
		"no region":     {Provider: good.Provider, Unit: good.Unit, At: good.At},
		"no provider":   {Region: good.Region, Unit: good.Unit, At: good.At},
		"no unit":       {Region: good.Region, Provider: good.Provider, At: good.At},
		"padded region": {Region: " EU", Provider: good.Provider, Unit: good.Unit, At: good.At},
		"no date":       {Region: good.Region, Provider: good.Provider, Unit: good.Unit},
	} {
		_, err := p.Evaluate(bad, mustParseDecimal("1"))
		require.Error(t, err, name)
	}
	// The struct zero value is a never-set quantity, not an explicit zero.
	_, err := p.Evaluate(good, Decimal{})
	require.ErrorContains(t, err, "quantity is required")
	_, err = (EmissionPack{}).Evaluate(good, mustParseDecimal("1"))
	require.ErrorContains(t, err, "zero EmissionPack")
	require.Equal(t, EmissionPackPin{}, EmissionPack{}.Pin())
}

// TestEmissionPack_EvaluateIsExactWithoutRounding: the literals are by hand,
// and the float controls show a float carrier could not have produced them.
func TestEmissionPack_EvaluateIsExactWithoutRounding(t *testing.T) {
	r, err := mustParseEmissionPack(t, tenthPack).Evaluate(on("X", "p", "u", "2026-06-15"), mustParseDecimal("3"))
	require.NoError(t, err)
	require.Equal(t, "0.3", r.Quantity.String())
	// Runtime float arithmetic, not Go's exact constant folding.
	factor, times := 0.1, 3.0
	require.Equal(t, "0.30000000000000004", strconv.FormatFloat(factor*times, 'f', -1, 64))

	// 9007199254740993 × 0.276 = 2485986994308514.068, by hand.
	r, err = mustParseEmissionPack(t, testEmissionPack).Evaluate(grid2025(), mustParseDecimal("9007199254740993"))
	require.NoError(t, err)
	require.Equal(t, "2485986994308514.068", r.Quantity.String())
	require.Equal(t, "9007199254740992", strconv.FormatFloat(float64(9007199254740993), 'f', 0, 64), "the float carrier has already lost the last digit")
}

// TestEmissionPack_EvaluateRefusesWhatADecimalCannotHold: a product beyond
// 38 significant digits is ErrOverflow, one beyond 18 fractional digits is
// ErrUnrepresentable; neither is rounded.
func TestEmissionPack_EvaluateRefusesWhatADecimalCannotHold(t *testing.T) {
	p := mustParseEmissionPack(t, testEmissionPack)
	// 0.00005 × 10^-18 = 5 × 10^-23.
	_, err := p.Evaluate(on("US", "inference", "token", "2026-03-01"), mustParseDecimal("0.000000000000000001"))
	require.ErrorIs(t, err, ErrUnrepresentable)
	require.NotErrorIs(t, err, ErrOverflow)

	_, err = p.Evaluate(grid2025(), mustParseDecimal("99999999999999999999999999999999999999"))
	require.ErrorIs(t, err, ErrOverflow)
	require.NotErrorIs(t, err, ErrUnrepresentable)
}

// TestEmissionPack_ARangeBeyondTheLimitsYieldsNoPartialResult: the value's
// product fits and the upper bound's does not — 0.001 × 1000 = 1 while the
// 38-digit bound × 1000 has 41 digits, and 0.001999999999999999 × 0.5 needs
// 19 fractional digits. No partial quantity or range is returned.
func TestEmissionPack_ARangeBeyondTheLimitsYieldsNoPartialResult(t *testing.T) {
	const bound = `"upper":"99999999999999999999999999999999999999"`
	for _, tc := range []struct {
		name, upper, quantity string
		want, other           error
	}{
		{"upper bound past 38 digits", bound, "1000", ErrOverflow, ErrUnrepresentable},
		{"upper bound past 18 fractional digits", `"upper":"0.001999999999999999"`, "0.5", ErrUnrepresentable, ErrOverflow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := mustParseEmissionPack(t, strings.Replace(wideRangePack, bound, tc.upper, 1))
			r, err := p.Evaluate(on("X", "p", "u", "2026-06-15"), mustParseDecimal(tc.quantity))
			require.ErrorIs(t, err, tc.want)
			require.NotErrorIs(t, err, tc.other)
			require.Equal(t, EmissionResult{}, r)
		})
	}
}

func TestParseEmissionPack_PinBindsTheExactBytes(t *testing.T) {
	p := mustParseEmissionPack(t, testEmissionPack)
	require.Equal(t, EmissionPackPin{PackID: "test.factors", Digest: testEmissionPackDigest}, p.Pin())

	// The same meaning spelled with one more space is other bytes.
	respaced := mustParseEmissionPack(t, strings.Replace(testEmissionPack, `"pack_id":"test.factors",`, `"pack_id":"test.factors", `, 1))
	require.Equal(t, p.Pin().PackID, respaced.Pin().PackID)
	require.NotEqual(t, p.Pin().Digest, respaced.Pin().Digest)
}

// TestParseEmissionPack_AdmitsTheBoundaries: a value on its own bound, a
// value equal to a bound, and a document of exactly the byte bound are
// admitted.
func TestParseEmissionPack_AdmitsTheBoundaries(t *testing.T) {
	onBound := strings.Replace(testEmissionPack, `"lower":"0.2","upper":"0.4"`, `"lower":"0.276","upper":"0.4"`, 1)
	p, err := ParseEmissionPack([]byte(onBound))
	require.NoError(t, err, "a value on its own lower bound lies within its range")
	r, err := p.Evaluate(grid2025(), mustParseDecimal("1"))
	require.NoError(t, err)
	require.Equal(t, &Bounds{Lower: decPtr("0.276"), Upper: decPtr("0.4")}, r.Bounds)

	atBound, err := ParseEmissionPack([]byte(strings.Repeat(" ", MaxEmissionPackBytes-len(testEmissionPack)) + testEmissionPack))
	require.NoError(t, err)
	require.Equal(t, "test.factors", atBound.Pin().PackID, "a document of exactly the byte bound is admitted")
	require.Equal(t, 65536, MaxEmissionPackBytes, "the packfile read bound is 64 KiB")

	many, err := ParseEmissionPack([]byte(manyFactors(MaxEmissionFactors)))
	require.NoError(t, err, "the factor-count bound is admitted")
	require.Len(t, many.factors, MaxEmissionFactors)
}

// TestParseEmissionPack_Refuses: every case is refused for its own named
// reason, not by an accident of the rewrite. A decoder error is matched on
// its JSON kind and Go type: encoding/json/v2 on the pinned toolchain
// alternates between "cannot unmarshal" and "unable to unmarshal" per process.
func TestParseEmissionPack_Refuses(t *testing.T) {
	firstWindow := `"valid_from":"2025-01-01","valid_to":"2025-12-31"`
	firstBounds := `"class":"modeled","lower":"0.2","upper":"0.4"`
	for _, tc := range []struct{ name, old, want, why string }{
		{"unknown pack member", `"pack_id":"test.factors",`, `"pack_id":"test.factors","note":"x",`, `unknown object member name "note"`},
		{"duplicate pack member", `"pack_id":"test.factors",`, `"pack_id":"test.factors","pack_id":"test.factors",`, `duplicate object member name "pack_id"`},
		{"unknown factor member", `"unit":"kWh","uncertainty":{"class":"modeled"`, `"unit":"kWh","model":"gpt-4","uncertainty":{"class":"modeled"`, `unknown object member name "model"`},
		{"unknown uncertainty member", `"class":"measured"}}`, `"class":"measured","sd":"0.1"}}`, `unknown object member name "sd"`},
		{"missing schema version", `"schema_version":"emission.factors.v1",`, ``, `schema_version must be "emission.factors.v1", got ""`},
		{"other schema version", `"emission.factors.v1"`, `"emission.factors.v2"`, `got "emission.factors.v2"`},
		{"missing pack id", `"pack_id":"test.factors",`, ``, `pack_id is required`},
		{"padded pack id", `"pack_id":"test.factors"`, `"pack_id":"test.factors "`, `must not begin or end with whitespace`},
		{"missing factor id", `{"factor_id":"grid.eu","version":1,`, `{"version":1,`, `factor 0: factor_id is required`},
		{"empty region", `"region":"EU","provider":"grid","valid_from":"2025-01-01"`, `"region":"","provider":"grid","valid_from":"2025-01-01"`, `factor 0: region is required`},
		{"padded provider", `"provider":"grid","valid_from":"2025-01-01"`, `"provider":"grid ","valid_from":"2025-01-01"`, `provider must not begin or end with whitespace`},
		{"missing unit", `"value":"0.276","unit":"kWh"`, `"value":"0.276"`, `factor 0: unit is required`},
		{"zero version", `"version":1,"region":"EU"`, `"version":0,"region":"EU"`, `factor version must be positive`},
		{"fractional version", `"version":1,"region":"EU"`, `"version":1.5,"region":"EU"`, `JSON number 1.5 into Go int32`},
		{"text version", `"version":1,"region":"EU"`, `"version":"1","region":"EU"`, `JSON string into Go int32`},
		{"month past December", firstWindow, `"valid_from":"2025-13-01","valid_to":"2025-12-31"`, `valid_from must be a calendar date as YYYY-MM-DD, got "2025-13-01"`},
		{"single-digit month", firstWindow, `"valid_from":"2025-1-1","valid_to":"2025-12-31"`, `got "2025-1-1"`},
		{"slashes", firstWindow, `"valid_from":"2025/01/01","valid_to":"2025-12-31"`, `got "2025/01/01"`},
		{"impossible day", firstWindow, `"valid_from":"2025-02-30","valid_to":"2025-12-31"`, `got "2025-02-30"`},
		{"an instant for a date", firstWindow, `"valid_from":"2025-01-01","valid_to":"2025-12-31T00:00:00Z"`, `valid_to must be a calendar date`},
		{"missing valid to", firstWindow + `,`, `"valid_from":"2025-01-01",`, `valid_to must be a calendar date as YYYY-MM-DD, got ""`},
		{"valid to before valid from", firstWindow, `"valid_from":"2025-01-01","valid_to":"2024-12-31"`, `valid_to must not precede valid_from`},
		{"missing value", `"value":"0.276",`, ``, `factor carries a positive value`},
		{"zero value", `"value":"0.276"`, `"value":"0"`, `factor carries a positive value`},
		{"zero with zeros value", `"value":"0.276"`, `"value":"0.000"`, `factor carries a positive value`},
		{"value as a number", `"value":"0.276"`, `"value":0.276`, `must be a quoted JSON string`},
		{"value with exponent", `"value":"0.276"`, `"value":"2.76e-1"`, `malformed decimal quantity`},
		{"negative value", `"value":"0.276"`, `"value":"-0.276"`, `malformed decimal quantity`},
		{"value past 18 fractional digits", `"value":"0.276"`, `"value":"0.0000000000000000001"`, `more than 18 fractional digits`},
		{"value past 38 digits", `"value":"0.276"`, `"value":"123456789012345678901234567890123456789"`, `more than 38 significant digits`},
		{"unknown class", `"class":"modeled"`, `"class":"guessed"`, `uncertainty must be measured, modeled or unknown, got "guessed"`},
		{"missing uncertainty", `"unit":"kWh","uncertainty":{"class":"modeled","lower":"0.2","upper":"0.4"}}`, `"unit":"kWh"}`, `uncertainty must be measured, modeled or unknown, got ""`},
		{"lower bound only", firstBounds, `"class":"modeled","lower":"0.2"`, `factor bounds require both lower and upper`},
		{"upper bound only", firstBounds, `"class":"modeled","upper":"0.4"`, `factor bounds require both lower and upper`},
		{"inverted bounds", firstBounds, `"class":"modeled","lower":"0.4","upper":"0.2"`, `factor bounds lower must not exceed upper`},
		{"value outside its bounds", firstBounds, `"class":"modeled","lower":"0.3","upper":"0.4"`, `factor value must lie within its bounds`},
		{"unknown class with a value", `"unit":"kWh","uncertainty":{"class":"unknown"}}`, `"unit":"kWh","value":"0.3","uncertainty":{"class":"unknown"}}`, `factor 3: an unknown factor carries neither a value nor bounds`},
		{"unknown class with bounds", `"uncertainty":{"class":"unknown"}}`, `"uncertainty":{"class":"unknown","lower":"0.2","upper":"0.4"}}`, `factor 3: an unknown factor carries neither a value nor bounds`},
		{"factor declared twice", `{"factor_id":"inference.us","version":1,`, `{"factor_id":"grid.eu","version":1,`, `factor "grid.eu" version 1 is declared twice`},
		{"overlapping windows", `{"factor_id":"inference.us","version":1,"region":"US","provider":"inference","valid_from":"2026-01-01","valid_to":"2026-12-31","value":"0.00005","unit":"token"`, `{"factor_id":"grid.eu.other","version":1,"region":"EU","provider":"grid","valid_from":"2025-06-01","valid_to":"2026-06-30","value":"0.00005","unit":"kWh"`, `factors "grid.eu" and "grid.eu.other" both cover EU/grid per kWh on one day`},
		{"trailing content", "\n]}", "\n]} {}", `after top-level value`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Contains(t, testEmissionPack, tc.old, "the refused spelling must exist before it is rewritten")
			p, err := ParseEmissionPack([]byte(strings.Replace(testEmissionPack, tc.old, tc.want, 1)))
			require.ErrorContains(t, err, tc.why)
			require.Equal(t, EmissionPack{}, p, "a refused document yields no pack")
		})
	}
}

func TestParseEmissionPack_RefusesWholeDocuments(t *testing.T) {
	const header = `{"schema_version":"emission.factors.v1","pack_id":"test.factors"`
	for _, tc := range []struct{ name, doc, why string }{
		{"no bytes", "", `must be 1..65536 bytes, got 0`},
		{"one byte too many", strings.Repeat(" ", MaxEmissionPackBytes) + testEmissionPack, `must be 1..65536 bytes, got 66408`},
		{"null", "null", `schema_version must be "emission.factors.v1", got ""`},
		{"an array", "[]", `JSON array into Go dimensions.emissionPackDoc`},
		{"no factors", header + `,"factors":[]}`, `declares 1..256 factors, got 0`},
		{"missing factors", header + `}`, `declares 1..256 factors, got 0`},
		{"null factors", header + `,"factors":null}`, `declares 1..256 factors, got 0`},
		{"a null factor", header + `,"factors":[null]}`, `factor 0: factor_id is required`},
		{"257 factors", manyFactors(MaxEmissionFactors + 1), `declares 1..256 factors, got 257`},
	} {
		p, err := ParseEmissionPack([]byte(tc.doc))
		require.ErrorContains(t, err, tc.why, tc.name)
		require.Equal(t, EmissionPack{}, p, tc.name)
	}
}

// manyFactors declares n measured factors, each in its own region, so none
// shares a key with another.
func manyFactors(n int) string {
	factors := make([]string, n)
	for i := range factors {
		factors[i] = `{"factor_id":"f` + strconv.Itoa(i) + `","version":1,"region":"r` + strconv.Itoa(i) +
			`","provider":"p","valid_from":"2026-01-01","valid_to":"2026-12-31","value":"1","unit":"u","uncertainty":{"class":"measured"}}`
	}
	return `{"schema_version":"emission.factors.v1","pack_id":"many","factors":[` + strings.Join(factors, ",") + `]}`
}

// writePack writes doc under the shipped file name in dir and returns the
// SHA-256 of exactly those bytes, as an operator pinning a replacement would.
func writePack(t *testing.T, dir, doc string) string {
	t.Helper()
	packRoot, packErr := os.OpenRoot(dir)
	require.NoError(t, packErr)
	defer func() { _ = packRoot.Close() }()
	require.NoError(t, packRoot.WriteFile(ShippedEmissionPackID+".json", []byte(doc), 0o600))
	sum := sha256.Sum256([]byte(doc))
	return hex.EncodeToString(sum[:])
}

func shippedEmissionDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs("../../packs/emissions")
	require.NoError(t, err)
	return dir
}

// TestLoadShippedEmissionPack_ShippedBytesMatchThePin: the asset under
// packs/emissions is read against the compiled-in pin, in place and through
// the relocation variable; its decimals are the literals of the test pack.
func TestLoadShippedEmissionPack_ShippedBytesMatchThePin(t *testing.T) {
	p, err := LoadShippedEmissionPack(shippedEmissionDir(t), ShippedEmissionPackDigest)
	require.NoError(t, err)
	require.Equal(t, EmissionPackPin{PackID: ShippedEmissionPackID, Digest: ShippedEmissionPackDigest}, p.Pin())

	t.Setenv(emissionAssetsEnv, shippedEmissionDir(t))
	relocated, err := LoadShippedEmissionPack("", "")
	require.NoError(t, err)
	require.Equal(t, p.Pin(), relocated.Pin())

	r, err := p.Evaluate(grid2025(), mustParseDecimal("3.5"))
	require.NoError(t, err)
	require.Equal(t, EmissionResult{
		FactorID: "synthetic.grid.energy", Version: 1, Unit: "gCO2e", Uncertainty: UncertaintyModeled,
		Quantity: decPtr("0.966"), Bounds: &Bounds{Lower: decPtr("0.7"), Upper: decPtr("1.4")},
	}, r)
}

// TestLoadShippedEmissionPack_RelocatedDirectoryStillPinned: through the
// relocation variable the shipped pin still applies. One changed byte is
// refused although the document still parses as the shipped pack.
func TestLoadShippedEmissionPack_RelocatedDirectoryStillPinned(t *testing.T) {
	shipped, err := os.ReadFile(filepath.Join(shippedEmissionDir(t), ShippedEmissionPackID+".json"))
	require.NoError(t, err)
	tampered := append([]byte{}, shipped...)
	tampered[len(tampered)-1] = ' '
	admitted, err := ParseEmissionPack(tampered)
	require.NoError(t, err, "the changed copy is still the shipped pack, only its bytes differ")
	require.Equal(t, ShippedEmissionPackID, admitted.Pin().PackID)

	dir := t.TempDir()
	writePack(t, dir, string(tampered))
	t.Setenv(emissionAssetsEnv, dir)
	p, err := LoadShippedEmissionPack("", "")
	require.ErrorIs(t, err, ErrEmissionPackDigest)
	require.Equal(t, EmissionPack{}, p)
}

func TestLoadShippedEmissionPack_UnavailableWithoutTheAsset(t *testing.T) {
	_, err := LoadShippedEmissionPack(t.TempDir(), ShippedEmissionPackDigest)
	require.ErrorIs(t, err, ErrEmissionPackUnavailable)

	t.Setenv(emissionAssetsEnv, t.TempDir())
	p, err := LoadShippedEmissionPack("", "")
	require.ErrorIs(t, err, ErrEmissionPackUnavailable)
	require.Equal(t, EmissionPack{}, p)
}

// TestLoadShippedEmissionPack_OverrideRefusedWhenItWidensScope: an
// operator replacement must come pinned, and must answer for the shipped
// pack — never for another one.
func TestLoadShippedEmissionPack_OverrideRefusedWhenItWidensScope(t *testing.T) {
	dir := t.TempDir()
	otherDigest := writePack(t, dir, testEmissionPack)

	for name, pair := range map[string][2]string{
		"directory without a pin": {dir, ""},
		"pin without a directory": {"", otherDigest},
		"another pack's bytes":    {dir, otherDigest},
	} {
		_, err := LoadShippedEmissionPack(pair[0], pair[1])
		require.ErrorIs(t, err, ErrEmissionPackScope, name)
	}

	for name, digest := range map[string]string{
		"a wrong pin":      strings.Repeat("0", 64),
		"a malformed pin":  "sha256:oops",
		"an uppercase pin": strings.ToUpper(otherDigest),
		"the shipped pin":  ShippedEmissionPackDigest,
	} {
		_, err := LoadShippedEmissionPack(dir, digest)
		require.ErrorIs(t, err, ErrEmissionPackDigest, name)
	}
	_, err := LoadShippedEmissionPack(filepath.Join(dir, "nowhere"), otherDigest)
	require.ErrorIs(t, err, ErrEmissionPackUnavailable)
}

// TestLoadShippedEmissionPack_OverrideMayReplaceTheValues: a pinned
// replacement that answers for the shipped pack is admitted with its own
// values; the same bytes changed no longer match the pin.
func TestLoadShippedEmissionPack_OverrideMayReplaceTheValues(t *testing.T) {
	replacement := strings.Replace(testEmissionPack, `"value":"0.276"`, `"value":"0.3"`, 1)
	replacement = strings.Replace(replacement, `"pack_id":"test.factors"`, `"pack_id":"`+ShippedEmissionPackID+`"`, 1)
	dir := t.TempDir()
	digest := writePack(t, dir, replacement)

	p, err := LoadShippedEmissionPack(dir, digest)
	require.NoError(t, err)
	require.Equal(t, EmissionPackPin{PackID: ShippedEmissionPackID, Digest: digest}, p.Pin())
	r, err := p.Evaluate(grid2025(), mustParseDecimal("3.5"))
	require.NoError(t, err)
	require.Equal(t, "1.05", r.Quantity.String(), "the replacement's values answer, not the shipped ones")

	// The same document with one more space is other bytes.
	writePack(t, dir, replacement+" ")
	_, err = LoadShippedEmissionPack(dir, digest)
	require.ErrorIs(t, err, ErrEmissionPackDigest)
}

func TestShippedEmissionDirectory(t *testing.T) {
	dir := shippedEmissionDirectory(func(string) (string, bool) { return "/opt/assets", true }, func() (string, error) {
		return "/usr/local/bin/yabanin", nil
	})
	require.Equal(t, "/opt/assets", dir)

	dir = shippedEmissionDirectory(func(string) (string, bool) { return "", false }, func() (string, error) {
		return "/usr/local/bin/yabanin", nil
	})
	require.Equal(t, filepath.Join("/usr/local/bin", "packs", "emissions"), dir)

	dir = shippedEmissionDirectory(func(string) (string, bool) { return "", false }, func() (string, error) {
		return "", errors.New("no executable")
	})
	require.Empty(t, dir)
}
