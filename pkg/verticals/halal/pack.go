package halal

import (
	"context"
	"sync"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/internal/installed"
)

// These constants identify the shipped profile.
const (
	ID          = "halal_bpjph"
	RegionName  = policy.Region("GLOBAL")
	PackName    = "Halal BPJPH Compliance"
	Description = "Indonesian Islamic finance compliance: lineage attestation for halal-certified model chains, supplier verification, and fatwa-aligned audit trails."
)

// ResidencyRule mirrors policy.ResidencyRule.
type ResidencyRule struct {
	AllowedJurisdictions []policy.Region `json:"allowed_jurisdictions"`
	AllowedModelFamilies []string        `json:"allowed_model_families"`
	DataResidency        policy.Region   `json:"data_residency"`
	CrossBorderAllowed   bool            `json:"cross_border_allowed"`
	BlacklistedCountries []policy.Region `json:"blacklisted_countries"`
}

// DefaultRules reads a new copy of the shipped defaults.
func DefaultRules() ResidencyRule { return ResidencyRule(New().DefaultRules()) }

// Pack keeps a verified profile and instance-local rules. Do not copy it after first use.
// A zero-value Pack starts with empty rules; use New to apply the shipped defaults.
type Pack struct {
	snapshot installed.Snapshot
	mu       sync.RWMutex
	rule     policy.ResidencyRule
}

func asset() installed.Asset {
	return installed.Asset{ID: ID, Region: RegionName, Digest: "fc7102f9a44f065f24d3b529517130d60eb9fb4f419769695be7e895ed31a2e3"}
}

func (p *Pack) current() *installed.Revision {
	return p.snapshot.Bind(asset(), "", "")
}

// New loads the shipped profile. An unavailable profile denies all operations.
func New() *Pack {
	p := &Pack{}
	p.rule = p.current().DefaultRules()
	return p
}

// Load verifies an operator-pinned program. Pass two empty strings for the shipped file.
func Load(dir, digest string) (*Pack, error) {
	p := &Pack{}
	rev := p.snapshot.Bind(asset(), dir, digest)
	if _, err := rev.Program(); err != nil {
		return nil, err
	}
	p.rule = rev.DefaultRules()
	return p, nil
}

// ID implements verticals.Vertical (via policy.Pack).
func (p *Pack) ID() string { return ID }

// Region implements policy.Pack.
func (p *Pack) Region() policy.Region { return RegionName }

// Name returns the verified title, or an empty string when unavailable.
func (p *Pack) Name() string { return p.current().Name() }

// Description returns the verified summary, or an empty string when unavailable.
func (p *Pack) Description() string { return p.current().Description() }

// DefaultRules returns a shallow copy; callers must synchronize writes to shared slices.
func (p *Pack) DefaultRules() policy.ResidencyRule {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.rule
}

// Digest identifies the verified file. It is empty when the profile is unavailable.
func (p *Pack) Digest() string { return p.current().Digest() }

// SetRules replaces this instance's rules without copying the slices or changing the pin.
func (p *Pack) SetRules(r ResidencyRule) {
	if p.current().Digest() == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rule = policy.ResidencyRule(r)
}

// Evaluate prefers an explicit override to this instance's rules.
func (p *Pack) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	if override == nil {
		rules := p.DefaultRules()
		override = &rules
	}
	return p.current().Evaluate(ctx, in, override)
}

// Transform uses the verified profile's request pipeline.
func (p *Pack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	return p.current().Transform(ctx, in)
}

// Report uses the verified profile's export format.
func (p *Pack) Report(ctx context.Context, orgID string, from, until string, mode string) ([]byte, error) {
	return p.current().Report(ctx, orgID, from, until, mode)
}

var _ verticals.Vertical = (*Pack)(nil)
