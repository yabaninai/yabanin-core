package asiapacks

import (
	"context"

	"github.com/reireirei/yabanin/pkg/policy"
)

const (
	indonesiaID                   = "id_pdp"
	indonesiaRegion policy.Region = "ID"
)

func indonesiaAsset() residencyAsset {
	return residencyAsset{
		id: indonesiaID, region: indonesiaRegion,
		digest: "f120fc23fddc4605b005c070431f23f43cb6962333a550f683db24a0bbf363ac",
	}
}

// IndonesiaPack uses the shipped Indonesia residency document. Its zero value
// loads on first use. Do not copy a pack after its first use, including
// initialization by the constructor.
type IndonesiaPack struct{ snapshot residencySnapshot }

// NewIndonesiaPack loads a snapshot that denies access if verification fails.
func NewIndonesiaPack() *IndonesiaPack {
	p := &IndonesiaPack{}
	p.snapshot.load(indonesiaAsset())
	return p
}

// ID returns the stable pack identifier.
func (p *IndonesiaPack) ID() string { return indonesiaID }

// Region returns the governed jurisdiction.
func (p *IndonesiaPack) Region() policy.Region { return indonesiaRegion }

// DefaultRules returns a copy of the verified settings, or empty rules on failure.
func (p *IndonesiaPack) DefaultRules() policy.ResidencyRule {
	return p.snapshot.defaults(indonesiaAsset())
}

// Evaluate applies the document's checks with an optional one-call replacement rule.
func (p *IndonesiaPack) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	return p.snapshot.evaluate(ctx, indonesiaAsset(), in, override)
}
