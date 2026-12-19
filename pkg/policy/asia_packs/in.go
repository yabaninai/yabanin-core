package asiapacks

import (
	"context"

	"github.com/reireirei/yabanin/pkg/policy"
)

const (
	indiaID                   = "in_dpdp_rbi"
	indiaRegion policy.Region = "IN"
)

func indiaAsset() residencyAsset {
	return residencyAsset{
		id: indiaID, region: indiaRegion,
		digest: "ce7baa2d358fae96f9f4da3aca0c991382d50fbdafe152697a0daf21e71b3076",
	}
}

// IndiaPack uses the shipped India residency document. Its zero value
// loads on first use. Do not copy a pack after its first use, including
// initialization by the constructor.
type IndiaPack struct{ snapshot residencySnapshot }

// NewIndiaPack loads a snapshot that denies access if verification fails.
func NewIndiaPack() *IndiaPack {
	p := &IndiaPack{}
	p.snapshot.load(indiaAsset())
	return p
}

// ID returns the stable pack identifier.
func (p *IndiaPack) ID() string { return indiaID }

// Region returns the governed jurisdiction.
func (p *IndiaPack) Region() policy.Region { return indiaRegion }

// DefaultRules returns a copy of the verified settings, or empty rules on failure.
func (p *IndiaPack) DefaultRules() policy.ResidencyRule {
	return p.snapshot.defaults(indiaAsset())
}

// Evaluate applies the document's checks with an optional one-call replacement rule.
func (p *IndiaPack) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	return p.snapshot.evaluate(ctx, indiaAsset(), in, override)
}
