package dimensions

import (
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math/big"
)

// Bounds on one method document. They keep a method small enough to read
// and recompute by hand; the document bound is the bound of its stored column.
const (
	// MaxMethodDocumentBytes is the largest method document ParseMethod admits.
	MaxMethodDocumentBytes = 8192
	// MaxMethodInputs is the largest number of named inputs a method declares.
	MaxMethodInputs = 16
	// MaxMethodSteps is the largest number of ordered steps a method runs.
	MaxMethodSteps = 32
	// MaxMethodObservations is the largest number of observations one evaluation binds.
	MaxMethodObservations = 64
)

// ErrInexact reports a step whose result needs more fractional digits than
// the method scale under exact rounding. It is never rounded silently.
var ErrInexact = errors.New("dimensions: step result is not exact at the method scale")

// The closed step vocabulary. A step adds named values, or multiplies or
// divides one named value by an exact decimal constant. There is no
// quantity-times-quantity and no loop, so every intermediate value is a
// decimal an operator can recompute by hand.
const (
	opAdd      = "add"
	opMultiply = "multiply"
	opDivide   = "divide"
)

// roundingExact refuses a result the scale cannot hold; roundingHalfUp
// rounds the surplus away from zero.
const (
	roundingExact  = "exact"
	roundingHalfUp = "half_up"
)

// methodInput names one input quantity. Every observation bound to the name
// carries exactly this meter and unit: a method converts only the unit of
// its results, never the unit of what it measures.
type methodInput struct {
	Name  string `json:"name"`
	Meter string `json:"meter"`
	Unit  string `json:"unit"`
}

// methodStep is one ordered step. Of names the values it reads: inputs or
// the results of earlier steps. By and Unit belong to multiply and divide
// only: By is the exact constant and Unit the unit of the result.
type methodStep struct {
	ID   string   `json:"id"`
	Op   string   `json:"op"`
	Of   []string `json:"of"`
	By   *Decimal `json:"by"`
	Unit *string  `json:"unit"`
}

// methodDocument is the JSON shape of a method. Every member is required
// and an unknown member is refused, so two readings of one document cannot
// disagree about what the method does.
type methodDocument struct {
	ID       string        `json:"method_id"`
	Version  int32         `json:"version"`
	Unit     string        `json:"unit"`
	Inputs   []methodInput `json:"inputs"`
	Steps    []methodStep  `json:"steps"`
	Rounding string        `json:"rounding"`
	Scale    *int          `json:"scale"`
}

// MethodPin identifies one admitted method version: the id and version the
// document declares, and the SHA-256 of the exact bytes it was admitted as.
type MethodPin struct {
	MethodID string
	Version  int32
	Digest   string
}

// Method is one admitted calculation method: its validated document and the
// pin of the bytes it was parsed from. Nothing changes it after admission,
// so the same method over the same observations always gives the same decimal.
type Method struct {
	doc methodDocument
	pin MethodPin
}

// MethodInputValues binds the observations of one named input. Their order
// carries no meaning: a method reads each input as one exact sum.
type MethodInputValues struct {
	Name    string
	Samples []Component
}

// MethodResult is the decimal one evaluation produced, with the unit the
// method declares and the provenance of the method version that produced it.
type MethodResult struct {
	MethodPin
	Quantity Decimal
	Unit     string
}

// ParseMethod admits raw as one method document. It decodes strictly,
// validates the whole grammar, and binds the result to the SHA-256 of exactly
// these bytes: the same bytes are the same pin, and any other spelling — even
// of an equivalent document — is another pin.
func ParseMethod(raw []byte) (Method, error) {
	if len(raw) == 0 || len(raw) > MaxMethodDocumentBytes {
		return Method{}, fmt.Errorf("dimensions: method document must be 1..%d bytes, got %d", MaxMethodDocumentBytes, len(raw))
	}
	var doc methodDocument
	if err := json.Unmarshal(raw, &doc, json.RejectUnknownMembers(true)); err != nil {
		return Method{}, fmt.Errorf("dimensions: method document: %w", err)
	}
	if err := doc.validate(); err != nil {
		return Method{}, err
	}
	sum := sha256.Sum256(raw)
	pin := MethodPin{MethodID: doc.ID, Version: doc.Version, Digest: hex.EncodeToString(sum[:])}
	return Method{doc: doc, pin: pin}, nil
}

// Pin returns the identity of the exact bytes m was admitted as.
func (m Method) Pin() MethodPin { return m.pin }

// Evaluate runs the steps in document order over the bound observations and
// returns the last step's decimal with the method's provenance. Every step
// lands at the method scale: half_up rounds a surplus away from zero and
// exact refuses it with ErrInexact. A value beyond 38 significant digits is
// ErrOverflow and is never rounded to fit.
func (m Method) Evaluate(inputs []MethodInputValues) (MethodResult, error) {
	if len(m.doc.Steps) == 0 {
		return MethodResult{}, errors.New("dimensions: zero Method is not an admitted document")
	}
	values, err := m.doc.inputValues(inputs)
	if err != nil {
		return MethodResult{}, err
	}
	for _, step := range m.doc.Steps {
		v, err := step.evaluate(m.doc, values)
		if err != nil {
			return MethodResult{}, err
		}
		values[step.ID] = v
	}
	last := m.doc.Steps[len(m.doc.Steps)-1]
	return MethodResult{MethodPin: m.pin, Quantity: values[last.ID], Unit: m.doc.Unit}, nil
}

func (d methodDocument) validate() error {
	if err := d.validateHeader(); err != nil {
		return err
	}
	if err := d.validateInputs(); err != nil {
		return err
	}
	return d.validateSteps()
}

func (d methodDocument) validateHeader() error {
	for _, f := range []struct{ kind, value string }{{"method_id", d.ID}, {"unit", d.Unit}} {
		if err := ValidateIdentifier(f.kind, f.value); err != nil {
			return err
		}
	}
	if d.Version < 1 {
		return errors.New("dimensions: method version must be positive")
	}
	if d.Rounding != roundingExact && d.Rounding != roundingHalfUp {
		return fmt.Errorf("dimensions: rounding must be %q or %q, got %q", roundingExact, roundingHalfUp, d.Rounding)
	}
	if err := d.validateScale(); err != nil {
		return err
	}
	return nil
}

// validateScale keeps every step's result inside the fractional-digit limit
// of every decimal the package admits.
func (d methodDocument) validateScale() error {
	if d.Scale == nil || *d.Scale < 0 || *d.Scale > maxFractionalDigits {
		return fmt.Errorf("dimensions: scale is required and must be 0..%d", maxFractionalDigits)
	}
	return nil
}

func (d methodDocument) validateInputs() error {
	if len(d.Inputs) < 1 || len(d.Inputs) > MaxMethodInputs {
		return fmt.Errorf("dimensions: method requires 1..%d inputs, got %d", MaxMethodInputs, len(d.Inputs))
	}
	names := make(map[string]struct{}, len(d.Inputs))
	for i, in := range d.Inputs {
		if err := in.validate(); err != nil {
			return fmt.Errorf("dimensions: input %d: %w", i, err)
		}
		if _, dup := names[in.Name]; dup {
			return fmt.Errorf("dimensions: input name %q is declared twice", in.Name)
		}
		names[in.Name] = struct{}{}
	}
	return nil
}

func (in methodInput) validate() error {
	for _, f := range []struct{ kind, value string }{{"name", in.Name}, {"meter", in.Meter}, {"unit", in.Unit}} {
		if err := ValidateIdentifier(f.kind, f.value); err != nil {
			return err
		}
	}
	return nil
}

// validateSteps checks each step where it stands. A step reads only the
// inputs and the steps before it, so the data flow is one straight line:
// there is no loop, and nothing declared is left unread.
func (d methodDocument) validateSteps() error {
	if len(d.Steps) < 1 || len(d.Steps) > MaxMethodSteps {
		return fmt.Errorf("dimensions: method requires 1..%d steps, got %d", MaxMethodSteps, len(d.Steps))
	}
	units := d.declaredUnits()
	read := map[string]int{}
	for _, step := range d.Steps {
		unit, err := step.unit(units)
		if err != nil {
			return err
		}
		units[step.ID] = unit
		for _, name := range step.Of {
			read[name]++
		}
	}
	last := d.Steps[len(d.Steps)-1]
	if units[last.ID] != d.Unit {
		return fmt.Errorf("dimensions: step %q produces %q, not the method unit %q", last.ID, units[last.ID], d.Unit)
	}
	return d.requireRead(read)
}

// declaredUnits maps each input name to the unit of its value.
func (d methodDocument) declaredUnits() map[string]string {
	units := make(map[string]string, len(d.Inputs)+len(d.Steps))
	for _, in := range d.Inputs {
		units[in.Name] = in.Unit
	}
	return units
}

// requireRead refuses an input, or a step that is not the result, that no
// step reads: a member that cannot change the result only misleads a reader.
func (d methodDocument) requireRead(read map[string]int) error {
	names := make([]string, 0, len(d.Inputs)+len(d.Steps))
	for _, in := range d.Inputs {
		names = append(names, in.Name)
	}
	for _, step := range d.Steps[:len(d.Steps)-1] {
		names = append(names, step.ID)
	}
	for _, name := range names {
		if read[name] == 0 {
			return fmt.Errorf("dimensions: %q is declared but never read", name)
		}
	}
	return nil
}

// unit returns the unit of the step's result. defined holds every name the
// step may read, with the unit of its value.
func (s methodStep) unit(defined map[string]string) (string, error) {
	if err := ValidateIdentifier("step id", s.ID); err != nil {
		return "", err
	}
	if _, exists := defined[s.ID]; exists {
		return "", fmt.Errorf("dimensions: step %q redefines an input or an earlier step", s.ID)
	}
	switch s.Op {
	case opAdd:
		return s.sumUnit(defined)
	case opMultiply, opDivide:
		return s.scaledUnit(defined)
	}
	return "", fmt.Errorf("dimensions: step %q: op must be add, multiply or divide, got %q", s.ID, s.Op)
}

// sumUnit: a sum has the unit of its terms, so every term must share it.
func (s methodStep) sumUnit(defined map[string]string) (string, error) {
	if s.By != nil || s.Unit != nil {
		return "", fmt.Errorf("dimensions: step %q: add takes neither a constant nor a unit", s.ID)
	}
	if len(s.Of) < 2 {
		return "", fmt.Errorf("dimensions: step %q: add requires at least two operands", s.ID)
	}
	unit, err := operandUnit(s, defined, s.Of[0])
	if err != nil {
		return "", err
	}
	for _, name := range s.Of[1:] {
		next, err := operandUnit(s, defined, name)
		if err != nil {
			return "", err
		}
		if next != unit {
			return "", fmt.Errorf("dimensions: step %q: cannot add %q and %q", s.ID, unit, next)
		}
	}
	return unit, nil
}

// scaledUnit: the constant turns the operand's unit into Unit — a price, a
// tariff or a share — so a conversion is one explicit step.
func (s methodStep) scaledUnit(defined map[string]string) (string, error) {
	if s.Unit == nil {
		return "", fmt.Errorf("dimensions: step %q: %s requires the unit of its result", s.ID, s.Op)
	}
	if err := ValidateIdentifier("unit", *s.Unit); err != nil {
		return "", err
	}
	if len(s.Of) != 1 {
		return "", fmt.Errorf("dimensions: step %q: %s takes exactly one operand", s.ID, s.Op)
	}
	if _, err := operandUnit(s, defined, s.Of[0]); err != nil {
		return "", err
	}
	if s.By == nil {
		return "", fmt.Errorf("dimensions: step %q: %s requires an exact decimal constant", s.ID, s.Op)
	}
	if s.Op == opDivide && IsZero(*s.By) {
		return "", fmt.Errorf("dimensions: step %q: the divisor must be positive", s.ID)
	}
	return *s.Unit, nil
}

func operandUnit(s methodStep, defined map[string]string, name string) (string, error) {
	unit, ok := defined[name]
	if !ok {
		return "", fmt.Errorf("dimensions: step %q: %q is not an input or an earlier step", s.ID, name)
	}
	return unit, nil
}

// inputValues returns the sum of the observations bound to each declared
// input, keyed by input name.
func (d methodDocument) inputValues(bindings []MethodInputValues) (map[string]Decimal, error) {
	ordered, err := d.matchBindings(bindings)
	if err != nil {
		return nil, err
	}
	return sumBindings(ordered)
}

// boundInput is one declared input with the observations bound to it.
type boundInput struct {
	input   methodInput
	samples []Component
}

// matchBindings pairs every declared input with its binding, in declaration
// order, so evaluation does not depend on the order the caller listed.
func (d methodDocument) matchBindings(bindings []MethodInputValues) ([]boundInput, error) {
	byName, err := indexBindings(d.ID, d.Inputs, bindings)
	if err != nil {
		return nil, err
	}
	ordered := make([]boundInput, 0, len(d.Inputs))
	for _, in := range d.Inputs {
		b, ok := byName[in.Name]
		if !ok {
			return nil, fmt.Errorf("dimensions: input %q of method %q is not bound", in.Name, d.ID)
		}
		ordered = append(ordered, boundInput{input: in, samples: b.Samples})
	}
	return ordered, nil
}

// indexBindings keys the bindings by input name, refusing a name the method
// does not declare and a name bound more than once.
func indexBindings(id string, inputs []methodInput, bindings []MethodInputValues) (map[string]MethodInputValues, error) {
	declared := make(map[string]struct{}, len(inputs))
	for _, in := range inputs {
		declared[in.Name] = struct{}{}
	}
	byName := make(map[string]MethodInputValues, len(bindings))
	for _, b := range bindings {
		if _, ok := declared[b.Name]; !ok {
			return nil, fmt.Errorf("dimensions: method %q has no input %q", id, b.Name)
		}
		if _, dup := byName[b.Name]; dup {
			return nil, fmt.Errorf("dimensions: input %q is bound twice", b.Name)
		}
		byName[b.Name] = b
	}
	return byName, nil
}

// observationScope is what every observation of one evaluation shares:
// one result describes one request of one tenant.
type observationScope struct{ tenant, request, task string }

func scopeOf(c Component) observationScope {
	return observationScope{c.TenantID, c.RequestID, c.TaskID}
}

// sumBindings sums each input's observations. They must be exact
// observations of the input's own meter and unit, at least one per input
// and at most MaxMethodObservations in total.
func sumBindings(ordered []boundInput) (map[string]Decimal, error) {
	values := make(map[string]Decimal, len(ordered))
	var scope observationScope
	seen := 0
	for _, b := range ordered {
		if len(b.samples) < 1 || seen+len(b.samples) > MaxMethodObservations {
			return nil, fmt.Errorf("dimensions: input %q: one evaluation binds 1..%d observations", b.input.Name, MaxMethodObservations)
		}
		if !sharedScope(b.samples, seen == 0, &scope) {
			return nil, errors.New("dimensions: observations of one evaluation must share tenant, request and task")
		}
		seen += len(b.samples)
		sum, err := SumExact(b.samples, b.input.Meter, b.input.Unit)
		if err != nil {
			return nil, err
		}
		values[b.input.Name] = sum
	}
	return values, nil
}

// sharedScope records the scope of the first observation in *scope when
// first is set, and reports whether every observation shares that scope.
func sharedScope(samples []Component, first bool, scope *observationScope) bool {
	for _, c := range samples {
		s := scopeOf(c)
		if first {
			*scope, first = s, false
		} else if s != *scope {
			return false
		}
	}
	return true
}

// evaluate returns the step's result at the method scale. Admission has
// already checked every name and constant the step uses.
func (s methodStep) evaluate(d methodDocument, values map[string]Decimal) (Decimal, error) {
	var v Decimal
	var err error
	switch s.Op {
	case opAdd:
		v, err = addValues(s.Of, values)
	case opMultiply:
		v, err = mulRounded(values[s.Of[0]], *s.By, *d.Scale, d.Rounding)
	case opDivide:
		v, err = divRounded(values[s.Of[0]], *s.By, *d.Scale, d.Rounding)
	default:
		err = fmt.Errorf("unknown op %q", s.Op)
	}
	if err != nil {
		return Decimal{}, fmt.Errorf("dimensions: step %q: %w", s.ID, err)
	}
	return v, nil
}

// addValues adds the named values from the left; Add reports an overflow.
func addValues(names []string, values map[string]Decimal) (Decimal, error) {
	total := values[names[0]]
	for _, name := range names[1:] {
		sum, err := Add(total, values[name])
		if err != nil {
			return Decimal{}, err
		}
		total = sum
	}
	return total, nil
}

var (
	bigOne = big.NewInt(1)
	bigTen = big.NewInt(10)
)

// mulRounded returns a×by at the method scale.
func mulRounded(a, by Decimal, scale int, rounding string) (Decimal, error) {
	coef := new(big.Int).Mul(digitsOf(a), digitsOf(by))
	// excess is the number of fractional digits beyond the scale.
	excess := a.scale + by.scale - scale
	if excess < 0 {
		coef.Mul(coef, pow10(-excess))
		excess = 0
	}
	kept, rest := new(big.Int), new(big.Int)
	kept.QuoRem(coef, pow10(excess), rest)
	return roundAtScale(kept, rest, pow10(excess), scale, rounding)
}

// divRounded returns a/by at the method scale; by is positive.
func divRounded(a, by Decimal, scale int, rounding string) (Decimal, error) {
	num, den := digitsOf(a), digitsOf(by)
	// The quotient is taken after scaling the numerator, so the remainder is
	// the fraction below the last kept digit.
	shift := scale + by.scale - a.scale
	if shift >= 0 {
		num.Mul(num, pow10(shift))
	} else {
		den.Mul(den, pow10(-shift))
	}
	kept, rest := new(big.Int), new(big.Int)
	kept.QuoRem(num, den, rest)
	return roundAtScale(kept, rest, den, scale, rounding)
}

// roundAtScale turns kept×10^-scale, plus the fraction rest/den it dropped,
// into the step's decimal. exact refuses any dropped fraction; half_up
// raises the last kept digit from one half upward.
func roundAtScale(kept, rest, den *big.Int, scale int, rounding string) (Decimal, error) {
	if rest.Sign() != 0 {
		if rounding == roundingExact {
			return Decimal{}, ErrInexact
		}
		if new(big.Int).Lsh(rest, 1).Cmp(den) >= 0 {
			kept.Add(kept, bigOne)
		}
	}
	out := newDecimal(kept.String(), scale)
	if out.significantDigits() > maxSignificantDigits {
		return Decimal{}, fmt.Errorf("%w: step result %s", ErrOverflow, out)
	}
	return out, nil
}

// digitsOf returns the integer coefficient of d: d = coefficient × 10^-scale.
func digitsOf(d Decimal) *big.Int {
	if IsZero(d) {
		return new(big.Int)
	}
	n, _ := new(big.Int).SetString(d.digits, 10)
	return n
}

func pow10(n int) *big.Int {
	return new(big.Int).Exp(bigTen, big.NewInt(int64(n)), nil)
}
