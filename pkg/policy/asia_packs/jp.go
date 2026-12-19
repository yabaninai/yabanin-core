package asiapacks

import (
	"context"

	"github.com/reireirei/yabanin/pkg/policy"
)

const (
	japanID                   = "jp_appi"
	japanRegion policy.Region = "JP"
)

func japanAsset() residencyAsset {
	return residencyAsset{
		id: japanID, region: japanRegion,
		digest: "4fff0116294dbf2715857de8992f60249673c2b37e012be7597f958f6d1b0b5e",
	}
}

// JapanPack uses the shipped Japan residency document. Its zero value
// loads on first use. Do not copy a pack after its first use, including
// initialization by the constructor.
type JapanPack struct{ snapshot residencySnapshot }

// NewJapanPack loads a snapshot that denies access if verification fails.
func NewJapanPack() *JapanPack {
	p := &JapanPack{}
	p.snapshot.load(japanAsset())
	return p
}

// ID returns the stable pack identifier.
func (p *JapanPack) ID() string { return japanID }

// Region returns the governed jurisdiction.
func (p *JapanPack) Region() policy.Region { return japanRegion }

// DefaultRules returns a copy of the verified settings, or empty rules on failure.
func (p *JapanPack) DefaultRules() policy.ResidencyRule {
	return p.snapshot.defaults(japanAsset())
}

// Evaluate applies the document's checks with an optional one-call replacement rule.
func (p *JapanPack) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	return p.snapshot.evaluate(ctx, japanAsset(), in, override)
}
