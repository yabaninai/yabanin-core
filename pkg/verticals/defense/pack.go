// Package defense provides the defense vertical pack for ITAR screening and
// sovereign-only model pool enforcement.
package defense

import (
	"context"
	"sync"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/internal/installed"
)

// These identifiers remain available to callers that display the shipped profile.
const (
	ID          = "defense_itar"
	RegionName  = policy.Region("US")
	PackName    = "Defense ITAR Compliance"
	Description = "ITAR screening + sovereign-only pool: hard-deny non-sovereign models for defense orgs, screen prompts for controlled technical data."
)

// ResidencyRule mirrors policy.ResidencyRule.
type ResidencyRule struct {
	AllowedJurisdictions []policy.Region `json:"allowed_jurisdictions"`
	AllowedModelFamilies []string        `json:"allowed_model_families"`
	DataResidency        policy.Region   `json:"data_residency"`
	CrossBorderAllowed   bool            `json:"cross_border_allowed"`
	BlacklistedCountries []policy.Region `json:"blacklisted_countries"`
}

// ScreeningError is a keyword finding for the caller to review.
type ScreeningError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Code    int    `json:"code"`
}

// Pack keeps a verified snapshot and its instance-local records. Do not copy it after first use.
type Pack struct {
	snapshot installed.Snapshot
	mu       sync.RWMutex
	poolErr  error
}

const (
	poolState        = "pool"
	screeningMatcher = "screening"
)

func asset() installed.Asset {
	return installed.Asset{ID: ID, Region: RegionName, Digest: "b224f158a2c01a960da5c256978ec779bf97767a1860a76e61947c1d12419a29"}
}

func (p *Pack) current() *installed.Revision {
	return p.snapshot.Bind(asset(), "", "")
}

// New loads the shipped profile. An unavailable profile denies evaluation and transform.
func New() *Pack {
	p := &Pack{}
	p.current()
	return p
}

// Load verifies an operator-pinned program. Pass two empty strings for the shipped file.
func Load(dir, digest string) (*Pack, error) {
	p := &Pack{}
	if _, err := p.snapshot.Bind(asset(), dir, digest).Program(); err != nil {
		return nil, err
	}
	return p, nil
}

// ID is the stable assignment key across profile revisions.
func (p *Pack) ID() string { return ID }

// Region identifies the profile scope independently of its allowed destinations.
func (p *Pack) Region() policy.Region { return RegionName }

// Name returns the verified title, or an empty string when unavailable.
func (p *Pack) Name() string { return p.current().Name() }

// Description returns the verified summary, or an empty string when unavailable.
func (p *Pack) Description() string { return p.current().Description() }

// DefaultRules reads a new copy of the shipped defaults.
func DefaultRules() ResidencyRule { return ResidencyRule(New().DefaultRules()) }

// DefaultRules returns a copy including any instance override.
func (p *Pack) DefaultRules() policy.ResidencyRule { return p.current().DefaultRules() }

// Digest identifies the verified file. It is empty when the profile is unavailable.
func (p *Pack) Digest() string { return p.current().Digest() }

// HasProgram reports whether the verified revision uses the program host.
func (p *Pack) HasProgram() bool { _, err := p.current().Program(); return err == nil }

// SetRules replaces this instance's residency settings without changing the file pin.
func (p *Pack) SetRules(r ResidencyRule) { p.current().SetRules(policy.ResidencyRule(r)) }

// Evaluate checks the model region, preferring an explicit override to instance settings.
func (p *Pack) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	return p.current().Evaluate(ctx, in, override)
}

// AddToSovereignPool adds an exact model string to the instance pool.
func (p *Pack) AddToSovereignPool(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	program, err := p.current().Program()
	if err != nil {
		return
	}
	// A void mutator cannot report a rejected update; do not use an incomplete pool.
	if err := program.Add(poolState, model); err != nil {
		p.poolErr = err
	}
}

// RemoveFromSovereignPool removes an exact model string from the instance pool.
func (p *Pack) RemoveFromSovereignPool(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	program, err := p.current().Program()
	if err != nil {
		return
	}
	if err := program.Remove(poolState, model); err != nil {
		p.poolErr = err
	}
}

// IsInSovereignPool applies the pool's membership rule; an empty pool permits any model.
func (p *Pack) IsInSovereignPool(model string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	program, err := p.current().Program()
	if err != nil || p.poolErr != nil {
		return false
	}
	allowed, err := program.Contains(poolState, model)
	return err == nil && allowed
}

// ScreenPrompt returns ordered keyword findings, or nil when none can be returned.
func (p *Pack) ScreenPrompt(prompt string) []ScreeningError {
	program, err := p.current().Program()
	if err != nil {
		return nil
	}
	findings, err := program.Findings(screeningMatcher, verticals.Request{Prompt: prompt})
	if err != nil || len(findings) == 0 {
		return nil
	}
	out := make([]ScreeningError, len(findings))
	for i, f := range findings {
		out[i] = ScreeningError{Type: f.Type, Message: f.Message, Code: f.Code}
	}
	return out
}

// Transform applies the instance model pool before screening without rewriting the prompt.
func (p *Pack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	// Pool updates cannot race the host's read-to-commit epoch check.
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.poolErr != nil {
		return ctx, verticals.Response{Deny: true}, p.poolErr
	}
	ctx, out, err := p.current().Transform(ctx, in)
	// The legacy response exposes policy denial detail only through the error.
	out.DenyReason = ""
	return ctx, out, err
}

// Report exports the instance pool size for the supplied organization and period.
func (p *Pack) Report(ctx context.Context, orgID, from, until, mode string) ([]byte, error) {
	return p.current().Report(ctx, orgID, from, until, mode)
}

var _ verticals.Vertical = (*Pack)(nil)
