package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/policy"
	asiapacks "github.com/reireirei/yabanin/pkg/policy/asia_packs"
)

// A nil registry means the deployment did not select external files.
func loadResidencyPacks(cfg config.Gateway, hasDB bool) (*policy.Registry, error) {
	dir, pins, err := cfg.ResidencyPacks()
	if err != nil || len(pins) == 0 {
		return nil, err
	}
	if !hasDB {
		return nil, errors.New("residency packs require a database for organization lookup")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, errors.New("cannot open residency pack directory")
	}
	reg, loadErr := residencyRegistry(root, pins)
	if err := errors.Join(loadErr, root.Close()); err != nil {
		return nil, err
	}
	return reg, nil
}

func residencyRegistry(root *os.Root, pins map[string]string) (*policy.Registry, error) {
	packs := residencyDefaults()
	loaded := 0
	for i, base := range packs {
		digest, selected := pins[base.ID()]
		if !selected {
			continue
		}
		pack, err := readResidencyPack(root, base, digest)
		if err != nil {
			return nil, fmt.Errorf("residency pack %s: %w", base.ID(), err)
		}
		packs[i] = pack
		loaded++
	}
	if loaded != len(pins) {
		return nil, errors.New("unsupported residency pack selection")
	}
	return registerResidency(packs), nil
}

func residencyDefaults() []policy.Pack {
	return []policy.Pack{asiapacks.NewSingaporePack(), asiapacks.NewIndiaPack()}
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

func readResidencyPack(root *os.Root, base policy.Pack, digest string) (policy.Pack, error) {
	data, err := packfile.ReadPinned(root, base.ID()+".json", digest)
	if err != nil {
		return nil, err
	}
	pack, err := policy.ReadMembership(data)
	if err != nil {
		return nil, err
	}
	if pack.ID() != base.ID() || pack.Region() != base.Region() {
		return nil, errors.New("document identity does not match the selected pack")
	}
	return pack, nil
}

func (w *gatewayWiring) residencyEnforcer() *policy.Enforcer {
	reg := w.residency
	if reg == nil {
		reg = registerResidency(residencyDefaults())
	}
	return policy.NewEnforcer(reg, w.orgResidencyRegion, nil, w.l.With("component", "residency-enforcer"))
}

func (w *gatewayWiring) orgResidencyRegion(ctx context.Context, orgID string) policy.Region {
	region, err := w.adminStore.GetOrgResidencyRegion(ctx, orgID)
	if err == nil {
		return policy.Region(region)
	}
	w.l.Debug("residency region lookup failed", "org_id", orgID, "error", err)
	if w.residency != nil {
		// No pack can register this region. The enforcer denies unknown regions.
		return "UNAVAILABLE"
	}
	return policy.RegionGlobal
}

// Shadow dispatch performs a second lookup, which can fail after admission.
func (w *gatewayWiring) suppressShadow(ctx context.Context, orgID string) bool {
	if w.adminStore == nil {
		return w.residency != nil
	}
	region, err := w.adminStore.GetOrgResidencyRegion(ctx, orgID)
	if err != nil {
		return w.residency != nil
	}
	return region != "" && region != "global"
}
