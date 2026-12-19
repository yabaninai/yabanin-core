// Package education provides the FERPA (Family Educational Rights and Privacy Act)
// compliance vertical pack for US educational institutions.
package education

import (
	"context"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/internal/installed"
)

// These identifiers remain available to callers that display the shipped profile.
const (
	ID          = "education_ferpa"
	RegionName  = policy.Region("US")
	PackName    = "Education FERPA Compliance"
	Description = "Flags education keywords in the last chat message without changing its text. Configure routing separately."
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
	return installed.Asset{ID: ID, Region: RegionName, Digest: "67fad89602578ea42165400d304376ca6f8c7d2bde322f19ab3547b485e19612"}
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

// Transform applies the verified prompt markers without rewriting the prompt.
func (p *Pack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	return p.current().Transform(ctx, in)
}

// Report exports the configured compliance label for the requested organization and period.
func (p *Pack) Report(ctx context.Context, orgID, from, until, mode string) ([]byte, error) {
	return p.current().Report(ctx, orgID, from, until, mode)
}

var _ verticals.Vertical = (*Pack)(nil)
