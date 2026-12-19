package profile

import (
	"encoding/json/jsontext"
	"math"
	"strconv"
)

type Factor struct {
	Key  string  `json:"key"`
	Unit string  `json:"unit"`
	Rate float64 `json:"rate"`
}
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

func compileCost(raw jsontext.Value) *costModel {
	c := &costModel{}
	if !variant(raw, c, "field divisor scale fallback default_limit rows") || !keyField(c.Field) || c.Divisor <= 0 || c.Scale <= 0 || len(c.Rows) > 256 {
		return nil
	}
	c.factors = make(map[string]Factor)
	c.budgets = make(map[string]Budget)
	for _, row := range c.Rows {
		if !c.seed(row) {
			return nil
		}
	}
	c.Rows = nil
	return c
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

func (p *Program) GetFactor(key string) (Factor, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.cost == nil {
		return Factor{}, ErrCapability
	}
	return p.cost.factors[key], nil
}
func (p *Program) SetFactor(f Factor) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cost == nil {
		return ErrCapability
	}
	p.cost.factors[f.Key] = f
	p.epoch++
	return nil
}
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
func (p *Program) SetBudget(org string, b Budget) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cost == nil {
		return ErrCapability
	}
	p.cost.budgets[org] = b
	p.epoch++
	return nil
}
func (p *Program) EstimateUnits(prompt string) (int, error) {
	if p.cost == nil {
		return 0, ErrCapability
	}
	return len(prompt) / p.cost.Divisor, nil
}
func (p *Program) Estimate(key string, units int) (float64, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.cost == nil {
		return 0, ErrCapability
	}
	return p.cost.estimate(key, units), nil
}
func (c *costModel) estimate(key string, units int) float64 {
	rate := c.factors[key].Rate
	if rate <= 0 {
		return c.Fallback
	}
	return rate * float64(units) / c.Scale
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
func (s *substitution) apply(t *execution) {
	t.p.mu.RLock()
	defer t.p.mu.RUnlock()
	c := t.p.cost
	key := keyValue(c.Field, t.in.OrgID, t.in.ModelRequested)
	b := c.budget(t.in.OrgID)
	usage := b.Usage + c.estimate(key, len(t.in.Prompt)/c.Divisor)
	if !(usage > b.Limit) {
		return
	}
	model := s.best(c, key)
	if model == "" {
		return
	}
	t.model = model
	for _, v := range s.Metadata {
		t.annotate(v.Name, v.project(model, usage, b.Limit))
	}
}
func (s substitution) best(c *costModel, current string) string {
	rate := c.factors[current].Rate
	if rate <= 0 {
		rate = s.Missing
	}
	ceiling := rate * s.Fraction
	best := ""
	lowest := math.Inf(1)
	for key, f := range c.factors {
		if key != current && f.Rate < ceiling && f.Rate < lowest {
			best = key
			lowest = f.Rate
		}
	}
	return best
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
