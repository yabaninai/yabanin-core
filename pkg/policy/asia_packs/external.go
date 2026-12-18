package asiapacks

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/reireirei/yabanin/pkg/policy"
)

type residencyAsset struct {
	id     string
	region policy.Region
	digest string
}

// LoadResidencyDefaults returns verified Singapore and India packs, in that
// order. Each pin selects <id>.json from dir instead of the shipped directory.
// Pass an empty dir and no pins to use only shipped files.
func LoadResidencyDefaults(dir string, pins map[string]string) ([]policy.Pack, error) {
	if (dir == "") != (len(pins) == 0) {
		return nil, errors.New("residency pack directory and pins must be set together")
	}

	var shipped, selected []residencyAsset
	for _, asset := range []residencyAsset{singaporeAsset(), indiaAsset()} {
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
	packs := make(map[string]policy.Pack, 2)
	if err := readResidencyAssets(dir, selected, packs); err != nil {
		return nil, err
	}
	if err := readResidencyAssets("", shipped, packs); err != nil {
		return nil, err
	}
	return []policy.Pack{packs[singaporeID], packs[indiaID]}, nil
}

func readResidencyAssets(dir string, assets []residencyAsset, packs map[string]policy.Pack) error {
	if len(assets) == 0 {
		return nil
	}
	if dir == "" {
		dir = shippedResidencyDir()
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

func shippedResidencyDir() string {
	if dir, ok := os.LookupEnv("YABANIN_RESIDENCY_ASSETS"); ok {
		return dir
	}
	executable, err := os.Executable()
	if err != nil {
		return ""
	}
	packs := filepath.Join(filepath.Dir(executable), "packs")
	// A partial installation, including a broken symlink, must fail in place.
	if _, err := os.Lstat(packs); !errors.Is(err, fs.ErrNotExist) {
		return filepath.Join(packs, "residency")
	}
	// Development builds can refer to their exact source checkout. A trimmed
	// path must never become a search relative to the process working directory.
	_, source, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(source) {
		return ""
	}
	if info, err := os.Stat(source); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return filepath.Join(filepath.Dir(source), "..", "..", "..", "packs", "residency")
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
