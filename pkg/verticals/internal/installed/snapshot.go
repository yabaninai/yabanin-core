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
	"github.com/reireirei/yabanin/pkg/verticals/internal/library"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// Asset fixes the expected identity and shipped digest of one profile.
type Asset struct {
	LegacyOnly   bool
	AllowProgram bool
	ID           string
	Region       policy.Region
	Digest       string
}

// Snapshot keeps the first load result, including failure. Repair requires a new instance.
type Snapshot struct {
	once     sync.Once
	revision Revision
}

// Revision holds one load result and its instance-local rule override.
type Revision struct {
	asset Asset
	pack  *profile.Pack
	err   error
	rules atomic.Pointer[policy.ResidencyRule]
}

// Bind uses the first directory and pin supplied, even if verification fails.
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
	if !a.LegacyOnly && (a.AllowProgram || library.Contains(a.ID)) {
		return profile.Load(dir, a.ID, a.Region, digest)
	}
	return profile.LoadLegacy(dir, a.ID, a.Region, digest)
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

// Err reports the original verification failure, if any.
func (r *Revision) Err() error { return r.err }

// Program exposes helpers from the same pinned instance used by the vertical operations.
func (r *Revision) Program() (*profile.Program, error) {
	if r.err != nil {
		return nil, r.err
	}
	return r.pack.Program()
}

// Digest is empty unless the profile matched the selected pin.
func (r *Revision) Digest() string {
	if r.pack == nil {
		return ""
	}
	return r.asset.Digest
}

// Name returns the verified title or an empty string when unavailable.
func (r *Revision) Name() string {
	if r.pack == nil {
		return ""
	}
	return r.pack.Name()
}

// Description returns the verified summary or an empty string when unavailable.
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

// SetRules stores a private copy only if verification succeeded.
func (r *Revision) SetRules(in policy.ResidencyRule) {
	if r.pack != nil {
		owned := cloneRules(in)
		r.rules.Store(&owned)
	}
}

// DefaultRules copies the active override or the verified defaults.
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

// Evaluate denies unavailable profiles even with a caller override.
func (r *Revision) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	if r.pack == nil {
		return policy.Decision{PackID: r.asset.ID, Region: r.asset.Region, Reason: unavailable}
	}
	if override == nil {
		override = r.rules.Load()
	}
	return r.pack.Evaluate(ctx, in, override)
}

// Transform returns a denial and an error if the profile is unavailable.
func (r *Revision) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	if r.pack == nil {
		return ctx, verticals.Response{Deny: true, DenyReason: unavailable}, errors.New(unavailable)
	}
	return r.pack.Transform(ctx, in)
}

// Report requires a verified profile even for metadata-only exports.
func (r *Revision) Report(ctx context.Context, org, from, until, mode string) ([]byte, error) {
	if r.pack == nil {
		return nil, errors.New(unavailable)
	}
	return r.pack.Report(ctx, org, from, until, mode)
}
