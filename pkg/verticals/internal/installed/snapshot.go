// Package installed binds public vertical adapters to verified local profiles.
package installed

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

type Asset struct {
	ID     string
	Region policy.Region
	Digest string
}

// Snapshot keeps the first load result, including failure. Repair requires a new instance.
type Snapshot struct {
	once     sync.Once
	revision Revision
}

type Revision struct {
	asset Asset
	pack  *profile.Pack
	err   error
	rules atomic.Pointer[policy.ResidencyRule]
}

func (s *Snapshot) Bind(asset Asset, dir, digest string) *Revision {
	s.once.Do(func() {
		s.revision.asset = asset
		p, err := asset.load(dir, digest)
		if err != nil {
			s.revision.err = fmt.Errorf("vertical pack %s: %w", asset.ID, err)
			return
		}
		if digest != "" {
			s.revision.asset.Digest = digest
		}
		s.revision.pack = p
	})
	return &s.revision
}

func (a Asset) load(dir, digest string) (*profile.Pack, error) {
	if (dir == "") != (digest == "") {
		return nil, errors.New("directory and digest must be supplied together")
	}
	if dir == "" {
		dir = shippedDirectory()
		digest = a.Digest
	}
	return profile.Load(dir, a.ID, a.Region, digest)
}

func shippedDirectory() string {
	if dir, ok := os.LookupEnv("YABANIN_VERTICAL_ASSETS"); ok {
		return dir
	}
	path, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(path), "packs", "verticals")
}

func (r *Revision) Err() error { return r.err }

func (r *Revision) Digest() string {
	if r.pack == nil {
		return ""
	}
	return r.asset.Digest
}

func (r *Revision) Name() string {
	if r.pack == nil {
		return ""
	}
	return r.pack.Name()
}

func (r *Revision) Description() string {
	if r.pack == nil {
		return ""
	}
	return r.pack.Description()
}

func cloneRules(r policy.ResidencyRule) policy.ResidencyRule {
	r.AllowedJurisdictions = slices.Clone(r.AllowedJurisdictions)
	r.AllowedModelFamilies = slices.Clone(r.AllowedModelFamilies)
	r.BlacklistedCountries = slices.Clone(r.BlacklistedCountries)
	return r
}

func (r *Revision) SetRules(in policy.ResidencyRule) {
	if r.pack != nil {
		owned := cloneRules(in)
		r.rules.Store(&owned)
	}
}

func (r *Revision) DefaultRules() policy.ResidencyRule {
	if r.pack == nil {
		return policy.ResidencyRule{}
	}
	if override := r.rules.Load(); override != nil {
		return cloneRules(*override)
	}
	return r.pack.DefaultRules()
}

const unavailable = "vertical pack unavailable"

func (r *Revision) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	if r.pack == nil {
		return policy.Decision{PackID: r.asset.ID, Region: r.asset.Region, Reason: unavailable}
	}
	if override == nil {
		override = r.rules.Load()
	}
	return r.pack.Evaluate(ctx, in, override)
}

func (r *Revision) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	if r.pack == nil {
		return ctx, verticals.Response{Deny: true, DenyReason: unavailable}, errors.New(unavailable)
	}
	return r.pack.Transform(ctx, in)
}

func (r *Revision) Report(ctx context.Context, org, from, until, mode string) ([]byte, error) {
	if r.pack == nil {
		return nil, errors.New(unavailable)
	}
	return r.pack.Report(ctx, org, from, until, mode)
}
