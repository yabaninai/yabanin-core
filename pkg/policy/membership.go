package policy

import (
	"context"
	"slices"
)

// MembershipPack evaluates the ordered checks of a validated membership
// document. ReadMembership is the only way to populate its private rules.
type MembershipPack struct {
	id, version string
	region      Region
	defaults    ResidencyRule
	checks      []membershipCheck
}

type membershipCheck struct {
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

var _ Pack = (*MembershipPack)(nil)

// ID returns the document's pack identifier.
func (p *MembershipPack) ID() string { return p.id }

// Version returns the pack revision, independent of the document schema.
func (p *MembershipPack) Version() string { return p.version }

// Region returns the jurisdiction used to register this pack.
func (p *MembershipPack) Region() Region { return p.region }

// DefaultRules returns an independent copy of the settings.
func (p *MembershipPack) DefaultRules() ResidencyRule {
	rules := p.defaults
	rules.AllowedJurisdictions = slices.Clone(rules.AllowedJurisdictions)
	rules.AllowedModelFamilies = slices.Clone(rules.AllowedModelFamilies)
	rules.BlacklistedCountries = slices.Clone(rules.BlacklistedCountries)
	return rules
}

// Evaluate returns the first failed check. An override replaces all settings
// for this call and leaves the document's check sequence intact.
func (p *MembershipPack) Evaluate(_ context.Context, in EvalContext, override *ResidencyRule) Decision {
	if p == nil || len(p.checks) == 0 {
		return Decision{Reason: "missing membership checks"}
	}
	rules := &p.defaults
	if override != nil {
		rules = override
	}
	decision := Decision{PackID: p.id, Region: p.region}
	for _, check := range p.checks {
		if value, failed := check.violation(in, rules); failed {
			decision.Reason = check.Reason
			decision.Violations = []string{check.Kind + ":" + value}
			return decision
		}
	}
	decision.Allowed = true
	return decision
}

func (c membershipCheck) violation(in EvalContext, rules *ResidencyRule) (string, bool) {
	switch c.Kind {
	case "blacklist":
		return string(in.ModelRegion), RegionIn(in.ModelRegion, rules.BlacklistedCountries)
	case "jurisdiction":
		return string(in.ModelRegion), !RegionIn(in.ModelRegion, rules.AllowedJurisdictions)
	case "family":
		return in.UpstreamFamily, !FamilyIn(in.UpstreamFamily, rules.AllowedModelFamilies)
	default:
		return "", true
	}
}
