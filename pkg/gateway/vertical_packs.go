package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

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

type packDescriptor struct {
	id              string
	load            func(string, string) (verticals.Vertical, error)
	trafficEligible bool
}

func adapterLoader[T verticals.Vertical](load func(string, string) (T, error)) func(string, string) (verticals.Vertical, error) {
	return func(dir, digest string) (verticals.Vertical, error) { return load(dir, digest) }
}

var verticalDescriptors = []packDescriptor{
	{halalpack.ID, adapterLoader(halalpack.Load), false},
	{carbonpack.ID, adapterLoader(carbonpack.Load), false},
	{healthpack.ID, adapterLoader(healthpack.Load), false},
	{financepack.ID, adapterLoader(financepack.Load), false},
	{defensepack.ID, adapterLoader(defensepack.Load), false},
	{educationpack.ID, adapterLoader(educationpack.Load), true},
	{legalpack.ID, adapterLoader(legalpack.Load), true},
}

// Only verified loads from a non-traffic descriptor acquire this marker.
type libraryRow struct{ verticals.Vertical }

func (libraryRow) TrafficEligible() bool { return false }

func (libraryRow) Transform(ctx context.Context, _ verticals.Request) (context.Context, verticals.Response, error) {
	return ctx, verticals.Response{Deny: true, DenyReason: verticals.ErrTrafficIneligible.Error()}, verticals.ErrTrafficIneligible
}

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
		if !slices.ContainsFunc(verticalDescriptors, func(d packDescriptor) bool { return d.id == id }) {
			return nil, errors.New("unsupported vertical pack selection")
		}
	}
	return loadPinnedAdapters(dir, pins)
}

func loadPinnedAdapters(dir string, pins map[string]string) ([]verticals.Vertical, error) {
	packs := make([]verticals.Vertical, 0, len(verticalDescriptors)+1)
	for _, d := range verticalDescriptors {
		p, err := d.load(verticalSource(dir, pins[d.id]))
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", d.id, err)
		}
		if !d.trafficEligible {
			p = libraryRow{p}
		}
		packs = append(packs, p)
	}
	return append(packs, retailpack.New()), nil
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
	registered, err := registerVerticalPacks(registry, packs, log)
	if err != nil {
		return nil, err
	}
	if err := enableVerticalProfiles(registry, registered, assignments); err != nil {
		return nil, err
	}
	for _, p := range registered {
		log.Info("vertical pack registered", "id", p.ID())
	}
	log.Info("vertical registry initialized", "packs", len(registry.List()))
	return registry, nil
}

func registerVerticalPacks(registry *verticals.Registry, packs []verticals.Vertical, log *slog.Logger) ([]verticals.Vertical, error) {
	registered := make([]verticals.Vertical, 0, len(packs))
	for _, p := range packs {
		if !admittedVertical(p) {
			return nil, fmt.Errorf("vertical %s lacks a verified serving or library binding", p.ID())
		}
		if err := registry.Register(p); err != nil {
			log.Warn("vertical pack registration failed", "id", p.ID(), "error", err)
			continue
		}
		registered = append(registered, p)
	}
	return registered, nil
}

func admittedVertical(p verticals.Vertical) bool {
	switch v := p.(type) {
	case *educationpack.Pack:
		return v.Digest() != ""
	case *legalpack.Pack:
		return v.Digest() != ""
	case libraryRow, *retailpack.Pack:
		return true
	}
	return false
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
		if digest, ok := digests[a.PackID]; !ok || digest != a.Digest {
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
