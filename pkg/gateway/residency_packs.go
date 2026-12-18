package cli

import (
	"context"
	"errors"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/policy"
	asiapacks "github.com/reireirei/yabanin/pkg/policy/asia_packs"
)

func loadResidencyPacks(cfg config.Gateway, hasDB bool) (*policy.Registry, error) {
	dir, pins, err := cfg.ResidencyPacks()
	if err != nil {
		return nil, err
	}
	if !hasDB {
		if len(pins) > 0 {
			return nil, errors.New("residency packs require a database for organization lookup")
		}
		return nil, nil
	}
	packs, err := asiapacks.LoadResidencyDefaults(dir, pins)
	if err != nil {
		return nil, err
	}
	return registerResidency(packs), nil
}

func registerResidency(packs []policy.Pack) *policy.Registry {
	reg := policy.NewRegistry()
	for _, pack := range packs {
		reg.Register(pack)
	}
	reg.Register(asiapacks.NewIndonesiaPack())
	reg.Register(asiapacks.NewJapanPack())
	return reg
}

func (w *gatewayWiring) residencyEnforcer() *policy.Enforcer {
	reg := w.residency
	if reg == nil {
		reg = policy.NewRegistry()
	}
	return policy.NewEnforcer(reg, w.orgResidencyRegion, nil, w.l.With("component", "residency-enforcer"))
}

func (w *gatewayWiring) orgResidencyRegion(ctx context.Context, orgID string) policy.Region {
	region, err := w.adminStore.GetOrgResidencyRegion(ctx, orgID)
	if err == nil {
		return policy.Region(region)
	}
	w.l.Debug("residency region lookup failed", "org_id", orgID, "error", err)
	// No pack can register this region. The enforcer denies unknown regions.
	return "UNAVAILABLE"
}

// Shadow dispatch performs a second lookup, which can fail after admission.
func (w *gatewayWiring) suppressShadow(ctx context.Context, orgID string) bool {
	if w.adminStore == nil {
		return w.residency != nil
	}
	region, err := w.adminStore.GetOrgResidencyRegion(ctx, orgID)
	if err != nil {
		return true
	}
	return region != "" && region != "global"
}
