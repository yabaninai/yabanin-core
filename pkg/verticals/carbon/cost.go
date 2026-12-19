package carbon

import "github.com/reireirei/yabanin/pkg/verticals/profile"

// EmissionFactor represents the carbon intensity of a model.
type EmissionFactor struct {
	Model      string  `json:"model"`
	Provider   string  `json:"provider"`
	GramsPer1M float64 `json:"grams_per_1m"` // gCO2e per 1M tokens
}

// Budget tracks an org's carbon budget window.
type Budget struct {
	LimitGrams    float64 `json:"limit_grams"`
	UsedGrams     float64 `json:"used_grams"`
	DaysRemaining int     `json:"days_remaining"`
}

// SetFactor replaces the model's factor and panics on invalid input or unavailable state.
func (p *Pack) SetFactor(model, provider string, gramsPer1M float64) {
	if err := p.SetFactorChecked(model, provider, gramsPer1M); err != nil {
		panic(err)
	}
}

// SetFactorChecked replaces the model's factor regardless of provider.
func (p *Pack) SetFactorChecked(model, provider string, gramsPer1M float64) error {
	if err := p.readyErr(); err != nil {
		return err
	}
	if model == "" {
		return profile.ErrNumeric
	}
	return p.program.SetFactor(profile.Factor{Key: model, Unit: provider, Rate: gramsPer1M})
}

// GetFactor returns the model's factor (zero if absent) and panics on error.
func (p *Pack) GetFactor(model string) EmissionFactor {
	f, err := p.GetFactorChecked(model)
	if err != nil {
		panic(err)
	}
	return f
}

// GetFactorChecked returns a zero record without error if a nonempty model is absent.
func (p *Pack) GetFactorChecked(model string) (EmissionFactor, error) {
	if err := p.readyErr(); err != nil {
		return EmissionFactor{}, err
	}
	if model == "" {
		return EmissionFactor{}, profile.ErrNumeric
	}
	f, err := p.program.GetFactor(model)
	if err != nil {
		return EmissionFactor{}, err
	}
	return EmissionFactor{Model: f.Key, Provider: f.Unit, GramsPer1M: f.Rate}, nil
}

// SetBudget resets the org's budget and panics on invalid input or unavailable state.
func (p *Pack) SetBudget(orgID string, limitGrams float64) {
	if err := p.SetBudgetChecked(orgID, limitGrams); err != nil {
		panic(err)
	}
}

// SetBudgetChecked replaces the org's limit and clears usage and days remaining.
func (p *Pack) SetBudgetChecked(orgID string, limitGrams float64) error {
	if err := p.readyErr(); err != nil {
		return err
	}
	return p.program.SetBudget(orgID, profile.Budget{Limit: limitGrams})
}

// GetBudget returns the org's budget (the profile default if absent) and panics on error.
func (p *Pack) GetBudget(orgID string) Budget {
	b, err := p.GetBudgetChecked(orgID)
	if err != nil {
		panic(err)
	}
	return b
}

// GetBudgetChecked returns the profile default without error if no budget is stored.
func (p *Pack) GetBudgetChecked(orgID string) (Budget, error) {
	if err := p.readyErr(); err != nil {
		return Budget{}, err
	}
	b, err := p.program.GetBudget(orgID)
	if err != nil {
		return Budget{}, err
	}
	return Budget{LimitGrams: b.Limit, UsedGrams: b.Usage, DaysRemaining: b.Remaining}, nil
}

// EstimateGrams returns the estimate and panics on invalid input or unavailable state.
func (p *Pack) EstimateGrams(model string, tokens int) float64 {
	g, err := p.EstimateGramsChecked(model, tokens)
	if err != nil {
		panic(err)
	}
	return g
}

// EstimateGramsChecked estimates gCO2e using the profile's scale and fallback.
func (p *Pack) EstimateGramsChecked(model string, tokens int) (float64, error) {
	if err := p.readyErr(); err != nil {
		return 0, err
	}
	if model == "" {
		return 0, profile.ErrNumeric
	}
	return p.program.Estimate(model, tokens)
}
