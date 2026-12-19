package carbon

import (
	"context"
	"fmt"
	"sync"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/internal/installed"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// These identifiers remain for Go source compatibility; the profile defines behavior.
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
func DefaultRules() ResidencyRule { return ResidencyRule(New().DefaultRules()) }

// Pack binds a verified revision to in-memory state. Value copies share that
// state; New and Load create independent instances. The zero value is unavailable.
type Pack struct {
	revision *installed.Revision
	program  *profile.Program
	loadErr  error
}

const shippedDigest = "2469bdc934cdac84d862acf85963889db00adf924d9209a3f1953b6b0f24f012"

// New binds the shipped profile. An unavailable profile denies operations.
func New() *Pack { return bind("", "") }

// Load verifies an explicitly pinned profile from an absolute directory.
// Pass two empty strings to use the installed location and shipped pin.
func Load(dir, digest string) (*Pack, error) {
	p := bind(dir, digest)
	if p.loadErr != nil {
		return nil, p.loadErr
	}
	return p, nil
}

func bind(dir, digest string) *Pack {
	r := new(installed.Snapshot).Bind(installed.Asset{ID: ID, Region: RegionName, Digest: shippedDigest, AllowProgram: true}, dir, digest)
	program, err := r.Program()
	if err == nil {
		_, err = program.EstimateUnits("")
		if err != nil {
			err = fmt.Errorf("vertical pack %s: %w", ID, err)
		}
	}
	return &Pack{revision: r, program: program, loadErr: err}
}

func (p *Pack) readyErr() error {
	if p == nil || p.revision == nil {
		return profile.ErrUnavailable
	}
	return p.loadErr
}

// ID implements verticals.Vertical.
func (p *Pack) ID() string { return ID }

// Region implements policy.Pack.
func (p *Pack) Region() policy.Region { return RegionName }

// Name returns the verified title, or empty if the profile is unavailable.
func (p *Pack) Name() string {
	if p.readyErr() != nil {
		return ""
	}
	return p.revision.Name()
}

// Description returns the verified summary, or empty if the profile is unavailable.
func (p *Pack) Description() string {
	if p.readyErr() != nil {
		return ""
	}
	return p.revision.Description()
}

// DefaultRules copies the active residency rules.
func (p *Pack) DefaultRules() policy.ResidencyRule {
	if p.readyErr() != nil {
		return policy.ResidencyRule{}
	}
	return p.revision.DefaultRules()
}

// SetRules stores a copy without retaining caller slices.
func (p *Pack) SetRules(r ResidencyRule) {
	if p.readyErr() == nil {
		p.revision.SetRules(policy.ResidencyRule(r))
	}
}

// Evaluate checks jurisdiction, preferring an explicit override to instance rules.
func (p *Pack) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	if err := p.readyErr(); err != nil {
		return policy.Decision{PackID: ID, Region: RegionName, Reason: err.Error()}
	}
	return p.revision.Evaluate(ctx, in, override)
}

// Transform can substitute a lower-factor model without changing the prompt or budget.
func (p *Pack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	if err := p.readyErr(); err != nil {
		return ctx, verticals.Response{Deny: true, DenyReason: err.Error()}, err
	}
	return p.revision.Transform(ctx, in)
}

var shippedEstimator = new(estimatorCache)

type estimatorCache struct {
	mu      sync.Mutex
	program *profile.Program
}

func (c *estimatorCache) load() (*profile.Program, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.program != nil {
		return c.program, nil
	}
	p, err := Load("", "")
	if err != nil {
		return nil, err
	}
	c.program = p.program
	return c.program, nil
}

// EstimateTokens uses the shipped byte-length estimator and panics on load failure.
func EstimateTokens(prompt string) int {
	n, err := EstimateTokensChecked(prompt)
	if err != nil {
		panic(err)
	}
	return n
}

// EstimateTokensChecked caches the shipped estimator after successful verification only.
func EstimateTokensChecked(prompt string) (int, error) {
	p, err := shippedEstimator.load()
	if err != nil {
		return 0, err
	}
	return p.EstimateUnits(prompt)
}

var (
	_ policy.Pack        = (*Pack)(nil)
	_ verticals.Vertical = (*Pack)(nil)
)
