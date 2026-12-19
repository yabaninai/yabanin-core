package profile

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ErrNumeric reports an invalid cost operand or a non-finite calculation result.
var ErrNumeric = errors.New("vertical profile: invalid numeric operand or result")

func finite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

func nonnegative(x float64) bool { return finite(x) && x >= 0 }

// Inspect raw numbers before struct decoding loses the distinction between overflow and a malformed field.
func validateNumbers(raw jsontext.Value, names ...string) error {
	var fields map[string]jsontext.Value
	if strict(raw, &fields) != nil {
		return ErrInvalid
	}
	for _, name := range names {
		v := fields[name]
		if v.Kind() != '0' {
			continue
		}
		if !validOperand(name, string(v)) {
			return fmt.Errorf("%w: %s: %w", ErrInvalid, name, ErrNumeric)
		}
	}
	return nil
}

func validOperand(name, value string) bool {
	if name == "divisor" {
		n, err := strconv.Atoi(value)
		return err == nil && n > 0
	}
	x, err := strconv.ParseFloat(value, 64)
	return err == nil && nonnegative(x)
}

// Factor is a keyed rate and its unit label for the cost model.
type Factor struct {
	Key  string  `json:"key"`
	Unit string  `json:"unit"`
	Rate float64 `json:"rate"`
}

// Budget holds an organization's configured limit, usage, and remaining units.
type Budget struct {
	Limit, Usage float64
	Remaining    int
}
type costModel struct {
	Field        string           `json:"field"`
	Divisor      int              `json:"divisor"`
	Scale        float64          `json:"scale"`
	Fallback     float64          `json:"fallback"`
	DefaultLimit float64          `json:"default_limit"`
	Rows         []jsontext.Value `json:"rows"`
	factors      map[string]Factor
	budgets      map[string]Budget
}

func compileCost(raw jsontext.Value) (*costModel, error) {
	c := &costModel{}
	if err := validateNumbers(raw, "divisor", "fallback", "default_limit", "scale"); err != nil {
		return nil, err
	}
	if !variant(raw, c, "field divisor scale fallback default_limit rows") || !keyField(c.Field) || c.Divisor <= 0 || c.Scale <= 0 || len(c.Rows) > 256 {
		return nil, invalidField("program.estimate")
	}
	c.factors = make(map[string]Factor)
	c.budgets = make(map[string]Budget)
	for _, row := range c.Rows {
		if err := validateNumbers(row, "rate"); err != nil {
			return nil, err
		}
		if !c.seed(row) {
			return nil, invalidField("program.estimate.rows")
		}
	}
	c.Rows = nil
	return c, nil
}
func (c *costModel) seed(raw jsontext.Value) bool {
	var f Factor
	if !variant(raw, &f, "key unit rate") || !validText(f.Key, 128) || !validText(f.Unit, 128) {
		return false
	}
	if _, ok := c.factors[f.Key]; ok {
		return false
	}
	c.factors[f.Key] = f
	return true
}

// GetFactor returns the configured factor or a zero factor for an unknown key.
func (p *Program) GetFactor(key string) (Factor, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.cost == nil {
		return Factor{}, ErrCapability
	}
	return p.cost.factors[key], nil
}

// SetFactor stores a keyed factor with a finite, nonnegative rate.
func (p *Program) SetFactor(f Factor) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cost == nil {
		return ErrCapability
	}
	if !nonnegative(f.Rate) {
		return ErrNumeric
	}
	if f.Key == "" {
		return ErrInvalid
	}
	if !recordFits(p.cost.factors, f.Key, f.Unit) {
		return ErrLimit
	}
	f.Key = strings.Clone(f.Key)
	f.Unit = strings.Clone(f.Unit)
	p.cost.factors[f.Key] = f
	p.epoch++
	return nil
}

// GetBudget returns the organization's budget or one with only the default limit set.
func (p *Program) GetBudget(org string) (Budget, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.cost == nil {
		return Budget{}, ErrCapability
	}
	return p.cost.budget(org), nil
}
func (c *costModel) budget(org string) Budget {
	if b, ok := c.budgets[org]; ok {
		return b
	}
	return Budget{Limit: c.DefaultLimit}
}

// SetBudget replaces the organization's budget after validating its values.
func (p *Program) SetBudget(org string, b Budget) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cost == nil {
		return ErrCapability
	}
	if !nonnegative(b.Limit) || !nonnegative(b.Usage) || b.Remaining < 0 {
		return ErrNumeric
	}
	if !recordFits(p.cost.budgets, org, "") {
		return ErrLimit
	}
	p.cost.budgets[strings.Clone(org)] = b
	p.epoch++
	return nil
}

// EstimateUnits divides the prompt's byte length by the configured divisor, rounding down.
func (p *Program) EstimateUnits(prompt string) (int, error) {
	if p.cost == nil {
		return 0, ErrCapability
	}
	return len(prompt) / p.cost.Divisor, nil
}

// Estimate calculates a cost for nonnegative units, using the configured fallback when no positive rate exists.
func (p *Program) Estimate(key string, units int) (float64, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.cost == nil {
		return 0, ErrCapability
	}
	return p.cost.estimate(key, units)
}
func (c *costModel) estimate(key string, units int) (float64, error) {
	if units < 0 {
		return 0, ErrNumeric
	}
	rate := c.factors[key].Rate
	if rate <= 0 {
		return c.Fallback, nil
	}
	product := rate * float64(units)
	result := product / c.Scale
	if !finite(product) || !finite(result) {
		return 0, ErrNumeric
	}
	return result, nil
}

type projection struct {
	Name     string  `json:"name"`
	Kind     string  `json:"kind"`
	Value    *string `json:"value"`
	Decimals *int    `json:"decimals"`
}

func (v projection) valid() bool {
	if !token.MatchString(v.Name) {
		return false
	}
	switch v.Kind {
	case "string":
		return v.Value != nil && len(*v.Value) <= 256 && v.Decimals == nil
	case "model":
		return v.Value == nil && v.Decimals == nil
	case "usage", "limit":
		return v.Value == nil && precision(v.Decimals)
	}
	return false
}
func precision(n *int) bool { return n != nil && *n >= 0 && *n <= 16 }

type substitution struct {
	Op       string       `json:"op"`
	Fraction float64      `json:"fraction"`
	Missing  float64      `json:"missing_current"`
	Metadata []projection `json:"metadata"`
}

func (s *substitution) compile(raw jsontext.Value, p *Program) bool {
	if !variant(raw, s, "op fraction missing_current metadata") || p.cost == nil || s.Fraction <= 0 || s.Fraction > 1 || len(s.Metadata) > 16 {
		return false
	}
	seen := map[string]bool{}
	for _, v := range s.Metadata {
		if !v.valid() || seen[v.Name] {
			return false
		}
		seen[v.Name] = true
	}
	return true
}
func (s *substitution) apply(t *execution) error {
	t.p.mu.RLock()
	defer t.p.mu.RUnlock()
	c := t.p.cost
	key := keyValue(c.Field, t.in.OrgID, t.in.ModelRequested)
	b := c.budget(t.in.OrgID)
	estimate, err := c.estimate(key, len(t.in.Prompt)/c.Divisor)
	if err != nil {
		return err
	}
	usage := b.Usage + estimate
	if !finite(usage) {
		return ErrNumeric
	}
	if usage <= b.Limit {
		return nil
	}
	model, found := s.best(c, key)
	if !found {
		return nil
	}
	t.model = model
	for _, v := range s.Metadata {
		t.annotate(v.Name, v.project(model, usage, b.Limit))
	}
	return nil
}

// Only positive rates qualify; equal minima select the lexicographically first key.
func (s substitution) best(c *costModel, current string) (string, bool) {
	rate := c.factors[current].Rate
	if rate <= 0 {
		rate = s.Missing
	}
	ceiling := rate * s.Fraction
	best := ""
	lowest := math.Inf(1)
	for key, f := range c.factors {
		if key != current && f.Rate > 0 && f.Rate < ceiling && (f.Rate < lowest || (f.Rate == lowest && key < best)) {
			best = key
			lowest = f.Rate
		}
	}
	return best, finite(lowest)
}
func (v projection) project(model string, usage, limit float64) string {
	switch v.Kind {
	case "string":
		return *v.Value
	case "model":
		return model
	case "usage":
		return strconv.FormatFloat(usage, 'f', *v.Decimals, 64)
	default:
		return strconv.FormatFloat(limit, 'f', *v.Decimals, 64)
	}
}
