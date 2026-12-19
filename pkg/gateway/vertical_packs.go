package cli

import (
	"errors"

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
	edu, err := educationpack.Load(verticalSource(dir, pins[educationpack.ID]))
	if err != nil {
		return nil, err
	}
	legal, err := legalpack.Load(verticalSource(dir, pins[legalpack.ID]))
	if err != nil {
		return nil, err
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
