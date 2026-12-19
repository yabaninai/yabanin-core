// Package legal provides the attorney-client privilege and legal AI ethics
// compliance vertical pack.
package legal

import (
	"context"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/internal/installed"
)

// These identifiers remain available to callers that display the shipped profile.
const (
	ID          = "legal_privilege"
	RegionName  = policy.Region("GLOBAL")
	PackName    = "Legal Privilege & Ethics"
	Description = "Blocks configured phrases in the last chat message and first system message. Configure routing separately."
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

// Pack keeps a verified snapshot. Do not copy it after first use.
type Pack struct{ snapshot installed.Snapshot }

func asset() installed.Asset {
	return installed.Asset{ID: ID, Region: RegionName, Digest: "3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424"}
}

func (p *Pack) current() *installed.Revision {
	return p.snapshot.Bind(asset(), "", "")
}

// New loads the shipped profile. An unavailable profile denies all operations.
func New() *Pack {
	p := &Pack{}
	p.current()
	return p
}

// Load verifies an operator-pinned file. Pass two empty strings for the shipped file.
func Load(dir, digest string) (*Pack, error) {
	p := &Pack{}
	if err := p.snapshot.Bind(asset(), dir, digest).Err(); err != nil {
		return nil, err
	}
	return p, nil
}

// ID is the stable assignment key across profile revisions.
func (p *Pack) ID() string { return ID }

// Region identifies the profile scope independently of its allowed destinations.
func (p *Pack) Region() policy.Region { return RegionName }

// Name reads the verified title, or returns an empty string on load failure.
func (p *Pack) Name() string { return p.current().Name() }

// Description reads the verified summary, or returns an empty string on load failure.
func (p *Pack) Description() string { return p.current().Description() }

// DefaultRules returns a copy including any instance override.
func (p *Pack) DefaultRules() policy.ResidencyRule { return p.current().DefaultRules() }

// Digest identifies the verified file. It is empty when the profile is unavailable.
func (p *Pack) Digest() string { return p.current().Digest() }

func (p *Pack) HasProgram() bool { _, err := p.current().Program(); return err == nil }

// SetRules replaces this instance’s residency settings without changing the file pin.
func (p *Pack) SetRules(r ResidencyRule) {
	p.current().SetRules(policy.ResidencyRule(r))
}

// Evaluate checks the model region, preferring an explicit override to instance settings.
func (p *Pack) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	return p.current().Evaluate(ctx, in, override)
}

// Transform applies the verified prompt and system marker policy.
func (p *Pack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	return p.current().Transform(ctx, in)
}

// Report exports the configured compliance label for the requested organization and period.
func (p *Pack) Report(ctx context.Context, orgID, from, until, mode string) ([]byte, error) {
	return p.current().Report(ctx, orgID, from, until, mode)
}

var _ verticals.Vertical = (*Pack)(nil)
