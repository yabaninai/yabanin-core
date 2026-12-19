// Package asiapacks provides residency policy packs for Asian jurisdictions.
package asiapacks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/reireirei/yabanin/pkg/policy"
)

type residencyAsset struct {
	id     string
	region policy.Region
	digest string
}

// LoadResidencyDefaults returns verified packs in SG, IN, ID, JP order.
// Each pin selects <id>.json from dir instead of the shipped directory.
// Pass an empty dir and no pins to use only shipped files. These come from
// the absolute YABANIN_RESIDENCY_ASSETS directory when set, or from
// packs/residency beside the executable.
func LoadResidencyDefaults(dir string, pins map[string]string) ([]policy.Pack, error) {
	if (dir == "") != (len(pins) == 0) {
		return nil, errors.New("residency pack directory and pins must be set together")
	}

	assets := []residencyAsset{singaporeAsset(), indiaAsset(), indonesiaAsset(), japanAsset()}
	var shipped, selected []residencyAsset
	for _, asset := range assets {
		if digest, ok := pins[asset.id]; ok {
			asset.digest = digest
			selected = append(selected, asset)
		} else {
			shipped = append(shipped, asset)
		}
	}
	if len(selected) != len(pins) {
		return nil, errors.New("unsupported residency pack selection")
	}
	packs := make(map[string]policy.Pack, len(assets))
	if err := readResidencyAssets(dir, selected, packs); err != nil {
		return nil, err
	}
	if err := readResidencyAssets("", shipped, packs); err != nil {
		return nil, err
	}
	ordered := make([]policy.Pack, len(assets))
	for i, asset := range assets {
		ordered[i] = packs[asset.id]
	}
	return ordered, nil
}

func readResidencyAssets(dir string, assets []residencyAsset, packs map[string]policy.Pack) error {
	if len(assets) == 0 {
		return nil
	}
	if dir == "" {
		dir = shippedResidencyDir(os.Executable)
	}
	root, err := packfile.OpenDirectory(dir)
	if err != nil {
		return errors.New("cannot open residency pack directory")
	}
	for _, asset := range assets {
		pack, err := policy.LoadMembership(root, asset.id, asset.region, asset.digest)
		if err != nil {
			return errors.Join(fmt.Errorf("residency pack %s: %w", asset.id, err), root.Close())
		}
		packs[asset.id] = pack
	}
	return root.Close()
}

func shippedResidencyDir(lookup func() (string, error)) string {
	if dir, ok := os.LookupEnv("YABANIN_RESIDENCY_ASSETS"); ok {
		return dir
	}
	executable, err := lookup()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(executable), "packs", "residency")
}

// The public constructors predate load errors. Cache failures as well as
// successes so even a zero-value pack makes one decision about its source.
type residencySnapshot struct {
	once sync.Once
	pack policy.Pack
}

func (s *residencySnapshot) load(asset residencyAsset) policy.Pack {
	s.once.Do(func() {
		packs := make(map[string]policy.Pack, 1)
		if readResidencyAssets("", []residencyAsset{asset}, packs) == nil {
			s.pack = packs[asset.id]
		}
	})
	return s.pack
}

func (s *residencySnapshot) defaults(asset residencyAsset) policy.ResidencyRule {
	if p := s.load(asset); p != nil {
		return p.DefaultRules()
	}
	return policy.ResidencyRule{}
}

func (s *residencySnapshot) evaluate(ctx context.Context, asset residencyAsset, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	if p := s.load(asset); p != nil {
		return p.Evaluate(ctx, in, override)
	}
	return policy.Decision{PackID: asset.id, Region: asset.region, Reason: "residency pack unavailable"}
}
