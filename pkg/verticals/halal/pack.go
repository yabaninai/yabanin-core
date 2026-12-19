package halal

import (
	"context"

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

// DefaultRules reads the shipped defaults, or returns a zero rule if unavailable.
func DefaultRules() ResidencyRule { return ResidencyRule(New().DefaultRules()) }

// Pack keeps a verified profile and instance-local rules. Do not copy it after first use.
// A zero-value Pack is unavailable; use New or Load to verify a profile.
type Pack struct {
	revision *installed.Revision
}

const shippedDigest = "fc7102f9a44f065f24d3b529517130d60eb9fb4f419769695be7e895ed31a2e3"

func bind(dir, digest string) *installed.Revision {
	var snapshot installed.Snapshot
	return snapshot.Bind(installed.Asset{ID: ID, Region: RegionName, Digest: shippedDigest, AllowProgram: true}, dir, digest)
}

var unavailableRevision installed.Revision

func (p *Pack) current() *installed.Revision {
	if p.revision == nil {
		return &unavailableRevision
	}
	return p.revision
}

// New loads the shipped profile. If verification fails, the pack fails closed.
func New() *Pack {
	return &Pack{revision: bind("", "")}
}

// Load verifies an operator-pinned program. Pass two empty strings for the shipped file.
func Load(dir, digest string) (*Pack, error) {
	rev := bind(dir, digest)
	if _, err := rev.Program(); err != nil {
		return nil, err
	}
	return &Pack{revision: rev}, nil
}

// ID implements verticals.Vertical (via policy.Pack).
func (p *Pack) ID() string { return ID }

// Region implements policy.Pack.
func (p *Pack) Region() policy.Region { return RegionName }

// Name returns the verified title, or an empty string when unavailable.
func (p *Pack) Name() string { return p.current().Name() }

// Description returns the verified summary, or an empty string when unavailable.
func (p *Pack) Description() string { return p.current().Description() }

// DefaultRules returns a private copy of the instance's rules.
func (p *Pack) DefaultRules() policy.ResidencyRule { return p.current().DefaultRules() }

// SetRules copies rules into a verified instance without changing its pin.
func (p *Pack) SetRules(r ResidencyRule) {
	p.current().SetRules(policy.ResidencyRule(r))
}

// Evaluate prefers an explicit override to this instance's rules.
func (p *Pack) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	d := p.current().Evaluate(ctx, in, override)
	if p.revision == nil {
		d.PackID, d.Region = ID, RegionName
	}
	return d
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
