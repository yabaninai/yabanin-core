package dimensions

// An emission-factor pack is data: grams of CO2e per declared unit, each
// factor with an explicit uncertainty class and an explicit validity
// window. Evaluation is pure and exact. A factor that is missing, expired
// or declared without a value yields an unknown result — never a zero.

import (
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math/big"
	"time"
)

// Bounds on one emission-factor pack. The document bound is the largest
// file the pinned pack reader admits; the factor bound keeps admission's
// pairwise checks small.
const (
	// MaxEmissionPackBytes is the largest pack document ParseEmissionPack admits.
	MaxEmissionPackBytes = 64 << 10
	// MaxEmissionFactors is the largest number of factors one pack declares.
	MaxEmissionFactors = 256
)

// GramsCO2e is the unit of every emission result: a factor's value is
// grams of CO2 equivalent per one of its declared units.
const GramsCO2e = "gCO2e"

// emissionSchema is the one schema version a pack document declares.
const emissionSchema = "emission.factors.v1"

// factorDateLayout is the calendar-date spelling of a validity bound.
const factorDateLayout = "2006-01-02"

// ErrUnrepresentable reports an exact product that needs more fractional
// digits than a Decimal holds; it is never rounded to fit.
var ErrUnrepresentable = errors.New("dimensions: emission result exceeds the fractional-digit limit")

// Uncertainty declares how well a factor's value is known. The set is
// closed: a value outside it is a validation error, never silently dropped.
type Uncertainty string

const (
	// UncertaintyMeasured means the factor's value was measured at its
	// source. This does not make the resulting emission a measurement.
	UncertaintyMeasured Uncertainty = "measured"
	// UncertaintyModeled means the factor's value comes from a model.
	UncertaintyModeled Uncertainty = "modeled"
	// UncertaintyUnknown means no number is reported: the pack declares
	// the factor without a value, or no factor applies.
	UncertaintyUnknown Uncertainty = "unknown"
)

var uncertaintyKinds = map[Uncertainty]struct{}{
	UncertaintyMeasured: {}, UncertaintyModeled: {}, UncertaintyUnknown: {},
}

// InClosedSet reports whether u is one of the defined uncertainty kinds.
func (u Uncertainty) InClosedSet() bool { return inClosedSet(uncertaintyKinds, u) }

// Validate returns an error naming the closed set when u is not one of its kinds.
func (u Uncertainty) Validate() error {
	if !u.InClosedSet() {
		return fmt.Errorf("uncertainty must be measured, modeled or unknown, got %q", string(u))
	}
	return nil
}

// emissionUncertaintyDoc is the JSON shape of one factor's uncertainty: the
// class, and an optional range whose absent sides stay nil.
type emissionUncertaintyDoc struct {
	Class Uncertainty `json:"class"`
	Bounds
}

// emissionFactorDoc is the JSON shape of one factor. Provider is the
// provider or model-family label. Value is absent only for an unknown
// factor; every other member is required.
type emissionFactorDoc struct {
	ID          string                 `json:"factor_id"`
	Version     int32                  `json:"version"`
	Region      string                 `json:"region"`
	Provider    string                 `json:"provider"`
	ValidFrom   string                 `json:"valid_from"`
	ValidTo     string                 `json:"valid_to"`
	Value       *Decimal               `json:"value"`
	Unit        string                 `json:"unit"`
	Uncertainty emissionUncertaintyDoc `json:"uncertainty"`
}

// emissionPackDoc is the JSON shape of a pack. Every member is required
// and an unknown member is refused, so two readings of one document cannot
// disagree about which factors it declares.
type emissionPackDoc struct {
	Schema  string              `json:"schema_version"`
	ID      string              `json:"pack_id"`
	Factors []emissionFactorDoc `json:"factors"`
}

// emissionFactor is one admitted factor. value and bounds are nil for an
// unknown factor; bounds is nil for a quantified factor that states none.
type emissionFactor struct {
	id       string
	version  int32
	region   string
	provider string
	unit     string
	from     time.Time
	to       time.Time
	class    Uncertainty
	value    *Decimal
	bounds   *Bounds
}

// EmissionPackPin identifies one admitted pack: the id it declares and the
// SHA-256 of the exact bytes it was admitted as.
type EmissionPackPin struct {
	PackID string
	Digest string
}

// EmissionPack is one admitted emission-factor pack: its validated factors
// and the pin of the bytes it was parsed from. Nothing changes it after
// admission, so the same pack over the same query always gives the same
// decimal.
type EmissionPack struct {
	factors []emissionFactor
	pin     EmissionPackPin
}

// ParseEmissionPack admits raw as one emission-factor pack. It decodes
// strictly, validates every factor and the pack as a whole, and binds the
// result to the SHA-256 of exactly these bytes: any other spelling of the
// same factors is another pin.
func ParseEmissionPack(raw []byte) (EmissionPack, error) {
	if len(raw) == 0 || len(raw) > MaxEmissionPackBytes {
		return EmissionPack{}, fmt.Errorf("dimensions: emission pack document must be 1..%d bytes, got %d", MaxEmissionPackBytes, len(raw))
	}
	var doc emissionPackDoc
	if err := json.Unmarshal(raw, &doc, json.RejectUnknownMembers(true)); err != nil {
		return EmissionPack{}, fmt.Errorf("dimensions: emission pack document: %w", err)
	}
	factors, err := doc.admit()
	if err != nil {
		return EmissionPack{}, err
	}
	sum := sha256.Sum256(raw)
	return EmissionPack{factors: factors, pin: EmissionPackPin{PackID: doc.ID, Digest: hex.EncodeToString(sum[:])}}, nil
}

// Pin returns the identity of the exact bytes p was admitted as.
func (p EmissionPack) Pin() EmissionPackPin { return p.pin }

// admit validates the header and every factor, then the factors as a whole.
func (d emissionPackDoc) admit() ([]emissionFactor, error) {
	if d.Schema != emissionSchema {
		return nil, fmt.Errorf("dimensions: schema_version must be %q, got %q", emissionSchema, d.Schema)
	}
	if err := ValidateIdentifier("pack_id", d.ID); err != nil {
		return nil, err
	}
	if len(d.Factors) < 1 || len(d.Factors) > MaxEmissionFactors {
		return nil, fmt.Errorf("dimensions: an emission pack declares 1..%d factors, got %d", MaxEmissionFactors, len(d.Factors))
	}
	factors := make([]emissionFactor, 0, len(d.Factors))
	for i, doc := range d.Factors {
		f, err := doc.admitted()
		if err != nil {
			return nil, fmt.Errorf("dimensions: factor %d: %w", i, err)
		}
		factors = append(factors, f)
	}
	return factors, checkWhole(factors)
}

// checkWhole refuses two factors that would make a citation or a selection
// ambiguous.
func checkWhole(factors []emissionFactor) error {
	for i, a := range factors {
		for _, b := range factors[i+1:] {
			if err := conflictsWith(a, b); err != nil {
				return err
			}
		}
	}
	return nil
}

// conflictsWith reports a (id, version) declared twice — a result cites
// exactly that pair — or two factors answering the same region, provider
// and unit on one day.
func conflictsWith(a, b emissionFactor) error {
	if a.id == b.id && a.version == b.version {
		return fmt.Errorf("dimensions: factor %q version %d is declared twice", a.id, a.version)
	}
	if a.region == b.region && a.provider == b.provider && a.unit == b.unit && !a.to.Before(b.from) && !b.to.Before(a.from) {
		return fmt.Errorf("dimensions: factors %q and %q both cover %s/%s per %s on one day", a.id, b.id, a.region, a.provider, a.unit)
	}
	return nil
}

// admitted converts one factor document into its validated form.
func (d emissionFactorDoc) admitted() (emissionFactor, error) {
	for _, f := range []struct{ kind, value string }{
		{"factor_id", d.ID}, {"region", d.Region}, {"provider", d.Provider}, {"unit", d.Unit},
	} {
		if err := ValidateIdentifier(f.kind, f.value); err != nil {
			return emissionFactor{}, err
		}
	}
	if d.Version < 1 {
		return emissionFactor{}, errors.New("factor version must be positive")
	}
	from, err := parseFactorDate("valid_from", d.ValidFrom)
	if err != nil {
		return emissionFactor{}, err
	}
	to, err := parseFactorDate("valid_to", d.ValidTo)
	if err != nil {
		return emissionFactor{}, err
	}
	if to.Before(from) {
		return emissionFactor{}, errors.New("valid_to must not precede valid_from")
	}
	v, class, err := d.Uncertainty.admit(d.Value)
	if err != nil {
		return emissionFactor{}, err
	}
	return emissionFactor{
		id: d.ID, version: d.Version, region: d.Region, provider: d.Provider, unit: d.Unit,
		from: from, to: to, class: class, value: v.value, bounds: v.bounds,
	}, nil
}

// parseFactorDate admits one calendar date. The round trip refuses the
// looser spellings Go's parser accepts on its own.
func parseFactorDate(kind, s string) (time.Time, error) {
	d, err := time.Parse(factorDateLayout, s)
	if err != nil || d.Format(factorDateLayout) != s {
		return time.Time{}, fmt.Errorf("%s must be a calendar date as YYYY-MM-DD, got %q", kind, s)
	}
	return d, nil
}

// emissionValue is what a quantified factor carries.
type emissionValue struct {
	value  *Decimal
	bounds *Bounds
}

// admit checks the class against value: an unknown factor carries neither
// a value nor bounds; any other carries a positive value and, when it
// states bounds, a complete ordered range that contains the value.
func (u emissionUncertaintyDoc) admit(value *Decimal) (emissionValue, Uncertainty, error) {
	if err := u.Class.Validate(); err != nil {
		return emissionValue{}, "", err
	}
	if u.Class == UncertaintyUnknown {
		if err := u.refuseQuantified(value); err != nil {
			return emissionValue{}, "", err
		}
		return emissionValue{}, u.Class, nil
	}
	if value == nil || IsZero(*value) {
		return emissionValue{}, "", errors.New("a measured or modeled factor carries a positive value")
	}
	bounds, stated, err := u.ranged(*value)
	if err != nil {
		return emissionValue{}, "", err
	}
	if !stated {
		return emissionValue{value: value}, u.Class, nil
	}
	return emissionValue{value: value, bounds: &bounds}, u.Class, nil
}

// refuseQuantified reports a value or a bound on an unknown factor.
func (u emissionUncertaintyDoc) refuseQuantified(value *Decimal) error {
	if value != nil || u.Lower != nil || u.Upper != nil {
		return errors.New("an unknown factor carries neither a value nor bounds")
	}
	return nil
}

// ranged returns the stated range and whether the factor states one.
func (u emissionUncertaintyDoc) ranged(value Decimal) (Bounds, bool, error) {
	switch {
	case u.Lower == nil && u.Upper == nil:
		return Bounds{}, false, nil
	case u.Lower == nil || u.Upper == nil:
		return Bounds{}, false, errors.New("factor bounds require both lower and upper")
	}
	b := Bounds{Lower: u.Lower, Upper: u.Upper}
	if Compare(*b.Lower, *b.Upper) > 0 {
		return Bounds{}, false, errors.New("factor bounds lower must not exceed upper")
	}
	if Compare(*b.Lower, value) > 0 || Compare(value, *b.Upper) > 0 {
		return Bounds{}, false, errors.New("factor value must lie within its bounds")
	}
	return b, true, nil
}

// EmissionQuery names the factor an evaluation needs: the region and the
// provider or model-family label the emissions are attributed to, the unit
// of the quantity, and the instant whose UTC calendar date the factor must
// be valid on. Labels match exactly.
type EmissionQuery struct {
	Region   string
	Provider string
	Unit     string
	At       time.Time
}

// EmissionResult is what one evaluation produced: the factor it applied —
// its id and version — the uncertainty class it declared, the exact grams
// CO2e and, when the factor states bounds, the range the same quantity
// scales them to. An unknown result carries neither Quantity nor Bounds: a
// missing or expired factor is never reported as zero.
type EmissionResult struct {
	FactorID    string
	Version     int32
	Unit        string
	Uncertainty Uncertainty
	Quantity    *Decimal
	Bounds      *Bounds
}

// Evaluate applies the factor that q selects to quantity and returns the
// exact grams CO2e with the factor's provenance. No factor for the region,
// provider, unit or date — expired, not yet valid or never declared — and
// a factor the pack declares as unknown both yield an unknown result with
// no numeric total. A product beyond 38 significant digits is ErrOverflow
// and one beyond 18 fractional digits is ErrUnrepresentable; neither is
// rounded.
func (p EmissionPack) Evaluate(q EmissionQuery, quantity Decimal) (EmissionResult, error) {
	if p.pin.Digest == "" {
		return EmissionResult{}, errors.New("dimensions: zero EmissionPack is not an admitted document")
	}
	if err := q.validate(); err != nil {
		return EmissionResult{}, err
	}
	f, found := p.factorFor(q)
	if !found || f.class == UncertaintyUnknown {
		return f.unknownResult(found), nil
	}
	if quantity.digits == "" {
		return EmissionResult{}, errors.New("dimensions: quantity is required: an absent quantity is unknown, never zero")
	}
	return f.apply(quantity)
}

func (q EmissionQuery) validate() error {
	for _, f := range []struct{ kind, value string }{{"region", q.Region}, {"provider", q.Provider}, {"unit", q.Unit}} {
		if err := ValidateIdentifier(f.kind, f.value); err != nil {
			return err
		}
	}
	if q.At.IsZero() {
		return errors.New("dimensions: at is required: the factor is selected by its validity on that date")
	}
	return nil
}

// factorFor returns the factor that answers q on the UTC calendar date of
// q.At, inclusive of both its dates.
func (p EmissionPack) factorFor(q EmissionQuery) (emissionFactor, bool) {
	day := utcDay(q.At)
	for _, f := range p.factors {
		if f.region == q.Region && f.provider == q.Provider && f.unit == q.Unit && !day.Before(f.from) && !day.After(f.to) {
			return f, true
		}
	}
	return emissionFactor{}, false
}

// utcDay truncates t to its UTC calendar date, the granularity of a
// factor's validity window.
func utcDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// unknownResult is the result that reports no number. found tells whether
// the pack declares the factor: declared, the result cites it.
func (f emissionFactor) unknownResult(found bool) EmissionResult {
	r := EmissionResult{Unit: GramsCO2e, Uncertainty: UncertaintyUnknown}
	if found {
		r.FactorID, r.Version = f.id, f.version
	}
	return r
}

// apply scales the factor's value, and its range when it states one, by
// quantity.
func (f emissionFactor) apply(quantity Decimal) (EmissionResult, error) {
	total, err := mulExact(*f.value, quantity)
	if err != nil {
		return EmissionResult{}, err
	}
	r := EmissionResult{FactorID: f.id, Version: f.version, Unit: GramsCO2e, Uncertainty: f.class, Quantity: &total}
	if f.bounds == nil {
		return r, nil
	}
	bounds, err := f.scaleBounds(quantity)
	if err != nil {
		return EmissionResult{}, err
	}
	r.Bounds = &bounds
	return r, nil
}

func (f emissionFactor) scaleBounds(quantity Decimal) (Bounds, error) {
	lower, err := mulExact(*f.bounds.Lower, quantity)
	if err != nil {
		return Bounds{}, err
	}
	upper, err := mulExact(*f.bounds.Upper, quantity)
	if err != nil {
		return Bounds{}, err
	}
	return Bounds{Lower: &lower, Upper: &upper}, nil
}

// mulExact returns a×b exactly. A product beyond 38 significant digits is
// ErrOverflow and one that needs more than 18 fractional digits is
// ErrUnrepresentable; neither is rounded to fit.
func mulExact(a, b Decimal) (Decimal, error) {
	coef := new(big.Int).Mul(digitsOf(a), digitsOf(b))
	out := newDecimal(coef.String(), a.scale+b.scale)
	if out.significantDigits() > maxSignificantDigits {
		return Decimal{}, fmt.Errorf("%w: %s × %s", ErrOverflow, a, b)
	}
	if out.scale > maxFractionalDigits {
		return Decimal{}, fmt.Errorf("%w: %s × %s", ErrUnrepresentable, a, b)
	}
	return out, nil
}
