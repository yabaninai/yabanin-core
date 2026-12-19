package carbon

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"sync"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/internal/installed"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// Constants.
const (
	ID          = "carbon_brsr"
	RegionName  = policy.Region("GLOBAL")
	PackName    = "Carbon Emissions Tracking"
	Description = "Carbon emission estimates and model-selection helpers: estimates gCO2e per request from an in-memory factor library and prefers lower-carbon models when estimated usage would exceed an in-memory budget. Estimates only — not a verified emissions inventory and not a compliance capability."
)

// ResidencyRule mirrors policy.ResidencyRule.
type ResidencyRule struct {
	AllowedJurisdictions []policy.Region `json:"allowed_jurisdictions"`
	AllowedModelFamilies []string        `json:"allowed_model_families"`
	DataResidency        policy.Region   `json:"data_residency"`
	CrossBorderAllowed   bool            `json:"cross_border_allowed"`
	BlacklistedCountries []policy.Region `json:"blacklisted_countries"`
}

// DefaultRules reads a copy of the shipped residency rules.
func DefaultRules() ResidencyRule {
	return ResidencyRule(new(installed.Snapshot).Bind(asset(), "", "").DefaultRules())
}

// EmissionFactor represents the carbon intensity of a model.
type EmissionFactor struct {
	Model      string  `json:"model"`
	Provider   string  `json:"provider"`
	GramsPer1M float64 `json:"grams_per_1m"` // gCO2e per 1M tokens
}

// Budget tracks an org's carbon budget window.
type Budget struct {
	LimitGrams    float64 `json:"limit_grams"`    // monthly limit in grams CO2
	UsedGrams     float64 `json:"used_grams"`     // consumed this month
	DaysRemaining int     `json:"days_remaining"` // days left in window
}

// Pack binds a verified revision to private in-memory state. Do not copy it.
type Pack struct {
	once     sync.Once
	revision *installed.Revision
	program  *profile.Program
	loadErr  error
	mu       sync.RWMutex
	rule     policy.ResidencyRule
	factors  map[string]EmissionFactor
	budgets  map[string]Budget
}

const shippedDigest = "4388f70b5a97d31d9e88114b5d9e495404b9081e337d9bca51f2cbf4aedba456"

func asset() installed.Asset {
	return installed.Asset{ID: ID, Region: RegionName, Digest: shippedDigest}
}

// New binds the shipped profile. An unavailable profile denies operations.
func New() *Pack {
	p := &Pack{}
	p.bind("", "")
	return p
}

// Load verifies the shipped revision from the given directory and pin.
// Pass two empty strings to use the installed location and pin.
func Load(dir, digest string) (*Pack, error) {
	p := &Pack{}
	p.bind(dir, digest)
	if p.loadErr != nil {
		return nil, p.loadErr
	}
	return p, nil
}

func (p *Pack) bind(dir, digest string) {
	p.once.Do(func() { p.load(dir, digest) })
}

func (p *Pack) load(dir, digest string) {
	r := new(installed.Snapshot).Bind(asset(), dir, digest)
	p.revision, p.loadErr = r, r.Err()
	if p.loadErr != nil {
		return
	}
	// Do not admit a revision whose cost and report rules the adapter cannot execute.
	if r.Digest() != shippedDigest {
		p.loadErr = fmt.Errorf("vertical pack %s: %w: only the shipped cost and report contract is supported", ID, profile.ErrCapability)
		return
	}
	p.program, p.loadErr = r.Program()
	if p.loadErr == nil {
		p.rule = r.DefaultRules()
		p.factors = seedFactors()
		p.budgets = make(map[string]Budget)
	}
}

func seedFactors() map[string]EmissionFactor {
	seed := []EmissionFactor{
		{"gpt-4o", "openai", 50.0},
		{"gpt-4o-mini", "openai", 16.0},
		{"claude-sonnet-4", "anthropic", 35.0},
		{"claude-haiku", "anthropic", 12.0},
		{"gemini-pro", "google", 25.0},
		{"llama-3-70b", "open_weights", 80.0},
		{"mistral-large", "openai", 45.0},
	}
	factors := make(map[string]EmissionFactor, len(seed))
	for _, f := range seed {
		factors[f.Model] = f
	}
	return factors
}

func (p *Pack) readyErr() error {
	if p == nil {
		return profile.ErrUnavailable
	}
	p.bind("", "")
	return p.loadErr
}

func (p *Pack) requireReady() {
	if err := p.readyErr(); err != nil {
		panic(err)
	}
}

// ID implements verticals.Vertical.
func (p *Pack) ID() string { return ID }

// Region implements policy.Pack.
func (p *Pack) Region() policy.Region { return RegionName }

// Name reads the verified title, or returns an empty string on load failure.
func (p *Pack) Name() string {
	if p.readyErr() != nil {
		return ""
	}
	return p.revision.Name()
}

// Description reads the verified summary, or returns an empty string on load failure.
func (p *Pack) Description() string {
	if p.readyErr() != nil {
		return ""
	}
	return p.revision.Description()
}

// Digest identifies the verified file, or is empty on load failure.
func (p *Pack) Digest() string {
	if p.readyErr() != nil {
		return ""
	}
	return p.revision.Digest()
}

// DefaultRules returns the instance rules, retaining the slice aliases.
func (p *Pack) DefaultRules() policy.ResidencyRule {
	if p.readyErr() != nil {
		return policy.ResidencyRule{}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.rule
}

// SetRules updates the pack's residency rules.
func (p *Pack) SetRules(r ResidencyRule) {
	if p.readyErr() != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rule = policy.ResidencyRule(r)
}

// Evaluate checks jurisdiction, preferring an explicit override to instance rules.
func (p *Pack) Evaluate(ctx context.Context, in policy.EvalContext, overrideRules *policy.ResidencyRule) policy.Decision {
	if err := p.readyErr(); err != nil {
		return policy.Decision{PackID: ID, Region: RegionName, Reason: err.Error()}
	}
	if overrideRules == nil {
		rules := p.DefaultRules()
		overrideRules = &rules
	}
	return p.revision.Evaluate(ctx, in, overrideRules)
}

// SetFactor replaces the factor keyed by model, regardless of provider.
func (p *Pack) SetFactor(model, provider string, gramsPer1M float64) {
	p.requireReady()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.factors[model] = EmissionFactor{Model: model, Provider: provider, GramsPer1M: gramsPer1M}
}

// GetFactor returns the emission factor for a model.
func (p *Pack) GetFactor(model string) EmissionFactor {
	p.requireReady()
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.factors[model]
}

// SetBudget sets a carbon budget for an org.
func (p *Pack) SetBudget(orgID string, limitGrams float64) {
	p.requireReady()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.budgets[orgID] = Budget{LimitGrams: limitGrams, UsedGrams: 0}
}

// GetBudget returns the carbon budget for an org.
func (p *Pack) GetBudget(orgID string) Budget {
	p.requireReady()
	p.mu.RLock()
	defer p.mu.RUnlock()
	b, ok := p.budgets[orgID]
	if !ok {
		return Budget{LimitGrams: 1000} // default 1kg/month
	}
	return b
}

var shippedEstimator = sync.OnceValue(loadShippedEstimator)

func loadShippedEstimator() *profile.Program {
	r := new(installed.Snapshot).Bind(asset(), "", "")
	p, err := r.Program()
	if err != nil {
		panic(err)
	}
	return p
}

// EstimateTokens uses the shipped byte-length estimator and panics on load failure.
func EstimateTokens(prompt string) int {
	return estimateTokens(shippedEstimator(), prompt)
}

func estimateTokens(p *profile.Program, prompt string) int {
	n, err := p.EstimateUnits(prompt)
	if err != nil {
		panic(err)
	}
	return n
}

// EstimateGrams returns grams CO2e for the given model and token count.
func (p *Pack) EstimateGrams(model string, tokens int) float64 {
	f := p.GetFactor(model)
	if f.GramsPer1M <= 0 {
		return 50.0 // default fallback
	}
	return f.GramsPer1M * float64(tokens) / 1_000_000.0
}

// Transform can substitute a lower-factor model without changing the prompt or budget.
func (p *Pack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	if err := p.readyErr(); err != nil {
		return ctx, verticals.Response{Deny: true, DenyReason: err.Error()}, err
	}
	tokens := estimateTokens(p.program, in.Prompt)
	grams := p.EstimateGrams(in.ModelRequested, tokens)

	budget := p.GetBudget(in.OrgID)
	if budget.UsedGrams+grams > budget.LimitGrams {
		lowCarbon := p.preferLowCarbon(in.ModelRequested)
		if lowCarbon != "" {
			in.ModelRequested = lowCarbon
			if in.Metadata == nil {
				in.Metadata = make(map[string]string)
			}
			in.Metadata["carbon_remapped"] = "true"
			in.Metadata["original_model"] = in.ModelRequested // Compatibility requires the replacement here.
			in.Metadata["budget_limit_grams"] = fmt.Sprintf("%.2f", budget.LimitGrams)
			in.Metadata["current_usage_grams"] = fmt.Sprintf("%.2f", budget.UsedGrams+grams)
		}
	}

	resp := verticals.Response{
		Model:    in.ModelRequested,
		Prompt:   in.Prompt,
		Metadata: in.Metadata,
	}
	return ctx, resp, nil
}

// Equal minima select the lexicographically first model key.
func (p *Pack) preferLowCarbon(currentModel string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()

	current := p.factors[currentModel]
	if current.GramsPer1M <= 0 {
		current.GramsPer1M = 50.0 // default
	}

	best := ""
	bestGrams := math.MaxFloat64
	for modelName, factor := range p.factors {
		if modelName == currentModel {
			continue
		}
		rate := factor.GramsPer1M
		if rate < current.GramsPer1M*0.7 && (rate < bestGrams || (rate == bestGrams && modelName < best)) {
			best = modelName
			bestGrams = rate
		}
	}
	return best
}

// reportEnvelope keeps echoed caller strings from changing the report's field set.
type reportEnvelope struct {
	Vertical   string      `json:"vertical"`
	OrgID      string      `json:"org_id"`
	From       string      `json:"from"`
	Until      string      `json:"until"`
	TotalGrams reportGrams `json:"total_gco2e_grams"`
	Status     string      `json:"status"`
	Data       string      `json:"data"`
}

// reportGrams preserves the fixed precision and the JSON marshaler error type.
type reportGrams float64

func (g reportGrams) MarshalJSON() ([]byte, error) {
	if math.IsNaN(float64(g)) || math.IsInf(float64(g), 0) {
		return nil, fmt.Errorf("carbon report total is not finite: %v", float64(g))
	}
	return []byte(strconv.FormatFloat(float64(g), 'f', 4, 64)), nil
}

// Report echoes date labels without filtering the in-memory totals by date.
func (p *Pack) Report(_ context.Context, orgID string, from, until string, mode string) ([]byte, error) {
	if err := p.readyErr(); err != nil {
		return nil, err
	}
	p.mu.RLock()
	defer p.mu.RUnlock()

	totalGrams := 0.0

	for _, budget := range p.budgets {
		if orgID == "" || orgID == "all" {
			totalGrams += budget.UsedGrams
		}
	}

	data, err := json.Marshal(reportEnvelope{
		Vertical:   "carbon",
		OrgID:      orgID,
		From:       from,
		Until:      until,
		TotalGrams: reportGrams(totalGrams),
		Status:     "experimental",
		Data:       "in_memory_estimates",
	})
	// JSON encoders may dispatch through a pointer; callers rely on the named value type.
	if marshalErr, ok := err.(*json.MarshalerError); ok {
		marshalErr.Type = reflect.TypeFor[reportGrams]()
	}
	return data, err
}

var _ verticals.Vertical = (*Pack)(nil)
