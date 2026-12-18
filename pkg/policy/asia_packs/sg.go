package asiapacks

import (
	"context"

	"github.com/reireirei/yabanin/pkg/policy"
)

const (
	singaporeID                   = "sg_pdpa_mas"
	singaporeRegion policy.Region = "SG"
)

func singaporeAsset() residencyAsset {
	return residencyAsset{
		id: singaporeID, region: singaporeRegion,
		digest: "cdb73e1f7d9999bb2777abbc4e28ffc4fa66364186ea052e26d411f2eaf0d59b",
	}
}

// SingaporePack uses the shipped Singapore residency document. Its zero value
// loads on first use. Do not copy a pack after its first use, including
// initialization by the constructor.
type SingaporePack struct{ snapshot residencySnapshot }

// NewSingaporePack loads a snapshot that denies access if verification fails.
func NewSingaporePack() *SingaporePack {
	p := &SingaporePack{}
	p.snapshot.load(singaporeAsset())
	return p
}

// ID returns the stable pack identifier.
func (p *SingaporePack) ID() string { return singaporeID }

// Region returns the governed jurisdiction.
func (p *SingaporePack) Region() policy.Region { return singaporeRegion }

// DefaultRules returns a copy of the verified settings, or empty rules on failure.
func (p *SingaporePack) DefaultRules() policy.ResidencyRule {
	return p.snapshot.defaults(singaporeAsset())
}

// Evaluate applies the document's checks with an optional one-call replacement rule.
func (p *SingaporePack) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	return p.snapshot.evaluate(ctx, singaporeAsset(), in, override)
}
