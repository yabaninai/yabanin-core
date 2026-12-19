package cli

import (
	"errors"
	"log/slog"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/verticals"
	carbonpack "github.com/reireirei/yabanin/pkg/verticals/carbon"
	defensepack "github.com/reireirei/yabanin/pkg/verticals/defense"
	educationpack "github.com/reireirei/yabanin/pkg/verticals/education"
	financepack "github.com/reireirei/yabanin/pkg/verticals/finance"
	halalpack "github.com/reireirei/yabanin/pkg/verticals/halal"
	healthpack "github.com/reireirei/yabanin/pkg/verticals/health"
	legalpack "github.com/reireirei/yabanin/pkg/verticals/legal"
	retailpack "github.com/reireirei/yabanin/pkg/verticals/retail"
)

func loadVerticalPacks(cfg config.Gateway, hasDB bool) ([]verticals.Vertical, error) {
	dir, pins, err := cfg.VerticalPacks()
	if err != nil {
		return nil, err
	}
	if !hasDB {
		if len(pins) != 0 {
			return nil, errors.New("vertical packs require a database for organization lookup")
		}
		return nil, nil
	}
	for id := range pins {
		if id != educationpack.ID && id != legalpack.ID {
			return nil, errors.New("unsupported vertical pack selection")
		}
	}
	return loadPinnedAdapters(dir, pins)
}

func loadPinnedAdapters(dir string, pins map[string]string) ([]verticals.Vertical, error) {
	edu, err := educationpack.Load(verticalSource(dir, pins[educationpack.ID]))
	if err != nil {
		return nil, err
	}
	legal, err := legalpack.Load(verticalSource(dir, pins[legalpack.ID]))
	if err != nil {
		return nil, err
	}
	if edu.HasProgram() || legal.HasProgram() {
		return nil, errors.New("gateway: unsupported program capability")
	}
	return []verticals.Vertical{
		halalpack.New(), carbonpack.New(), healthpack.New(), financepack.New(),
		defensepack.New(), edu, legal, retailpack.New(),
	}, nil
}

func verticalSource(dir, pin string) (string, string) {
	if pin == "" {
		return "", ""
	}
	return dir, pin
}

func loadVerticalRegistry(cfg config.Gateway, hasDB bool, log *slog.Logger) (*verticals.Registry, error) {
	assignments, err := cfg.VerticalAssignments()
	if err != nil {
		return nil, err
	}
	packs, err := loadVerticalPacks(cfg, hasDB)
	if err != nil {
		return nil, err
	}
	if !hasDB && len(assignments) > 0 {
		return nil, errors.New("vertical assignments require a database")
	}

	registry := newVerticalRegistry()
	registered := registerVerticalPacks(registry, packs, log)
	if err := enableVerticalProfiles(registry, registered, assignments); err != nil {
		return nil, err
	}
	for _, p := range registered {
		log.Info("vertical pack registered", "id", p.ID())
	}
	log.Info("vertical registry initialized", "packs", len(registry.List()))
	return registry, nil
}

func registerVerticalPacks(registry *verticals.Registry, packs []verticals.Vertical, log *slog.Logger) []verticals.Vertical {
	registered := make([]verticals.Vertical, 0, len(packs))
	for _, p := range packs {
		if err := registry.Register(p); err != nil {
			log.Warn("vertical pack registration failed", "id", p.ID(), "error", err)
			continue
		}
		registered = append(registered, p)
	}
	return registered
}

func enableVerticalProfiles(registry *verticals.Registry, packs []verticals.Vertical, assignments []config.VerticalAssignment) error {
	// An existing colliding registration must never inherit a new assignment.
	digests := make(map[string]string)
	for _, p := range packs {
		if verified, ok := p.(interface{ Digest() string }); ok {
			digests[p.ID()] = verified.Digest()
		}
	}
	for _, a := range assignments {
		if digests[a.PackID] != a.Digest {
			return errors.New("vertical assignment does not match a loaded profile revision")
		}
	}
	for _, a := range assignments {
		if err := registry.EnableFor(a.OrgID, a.PackID); err != nil {
			return errors.New("cannot enable vertical profile")
		}
	}
	return nil
}
