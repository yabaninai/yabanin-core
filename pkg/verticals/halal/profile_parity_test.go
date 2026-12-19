package halal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// The oracle keeps identity, defaults and policy independent of the installed asset.
const (
	legacyID          = "halal_bpjph"
	legacyRegion      = policy.Region("GLOBAL")
	legacyName        = "Halal BPJPH Compliance"
	legacyDescription = "Indonesian Islamic finance compliance: lineage attestation for halal-certified model chains, supplier verification, and fatwa-aligned audit trails."
)

func legacyDefaultRules() ResidencyRule {
	return ResidencyRule{
		AllowedJurisdictions: []policy.Region{"SG", "IN", "ID", "GLOBAL"},
		AllowedModelFamilies: []string{"openai", "anthropic", "google", "sovereign_sg", "open_weights"},
		DataResidency:        "ID",
		CrossBorderAllowed:   false,
		BlacklistedCountries: []policy.Region{},
	}
}

type legacyPack struct {
	mu   sync.RWMutex
	rule ResidencyRule
}

func newLegacyPack() *legacyPack {
	return &legacyPack{rule: legacyDefaultRules()}
}

func (p *legacyPack) ID() string { return legacyID }

func (p *legacyPack) Region() policy.Region { return legacyRegion }

func (p *legacyPack) Name() string { return legacyName }

func (p *legacyPack) Description() string { return legacyDescription }

func (p *legacyPack) DefaultRules() policy.ResidencyRule {
	r := p.rule
	return policy.ResidencyRule{
		AllowedJurisdictions: r.AllowedJurisdictions,
		AllowedModelFamilies: r.AllowedModelFamilies,
		DataResidency:        r.DataResidency,
		CrossBorderAllowed:   r.CrossBorderAllowed,
		BlacklistedCountries: r.BlacklistedCountries,
	}
}

func (p *legacyPack) SetRules(r ResidencyRule) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rule = r
}

func (p *legacyPack) Evaluate(_ context.Context, in policy.EvalContext, overrideRules *policy.ResidencyRule) policy.Decision {
	rule := p.rule
	if overrideRules != nil {
		rule = ResidencyRule{
			AllowedJurisdictions: overrideRules.AllowedJurisdictions,
			AllowedModelFamilies: overrideRules.AllowedModelFamilies,
			DataResidency:        overrideRules.DataResidency,
			CrossBorderAllowed:   overrideRules.CrossBorderAllowed,
			BlacklistedCountries: overrideRules.BlacklistedCountries,
		}
	}

	var violations []string

	if len(rule.AllowedJurisdictions) > 0 && !policy.RegionIn(in.ModelRegion, rule.AllowedJurisdictions) {
		violations = append(violations, fmt.Sprintf("model region %q not in allowed jurisdictions", in.ModelRegion))
	}

	if len(rule.AllowedModelFamilies) > 0 && !policy.FamilyIn(in.UpstreamFamily, rule.AllowedModelFamilies) {
		violations = append(violations, fmt.Sprintf("model family %q not in allowed families", in.UpstreamFamily))
	}

	for _, bk := range rule.BlacklistedCountries {
		if in.ModelRegion == bk {
			violations = append(violations, fmt.Sprintf("blacklisted country %q blocked", bk))
		}
	}

	allowed := len(violations) == 0
	reason := ""
	if !allowed {
		reason = strings.Join(violations, "; ")
	}

	return policy.Decision{
		Allowed:    allowed,
		Region:     legacyRegion,
		PackID:     legacyID,
		Reason:     reason,
		Violations: violations,
	}
}

func (p *legacyPack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	return ctx, verticals.Response{
		Model:    in.ModelRequested,
		Prompt:   in.Prompt,
		Metadata: in.Metadata,
	}, nil
}

func (p *legacyPack) Report(_ context.Context, orgID string, from, until string, mode string) ([]byte, error) {
	return []byte(fmt.Sprintf(
		`{"vertical":"halal","org_id":"%s","from":"%s","until":"%s","compliance":"bpjph","status":"attested"}`,
		orgID, from, until,
	)), nil
}

var _ verticals.Vertical = (*legacyPack)(nil)

func TestProfileDefaultsParity(t *testing.T) {
	p, err := Load("", "")
	require.NoError(t, err)
	legacy := newLegacyPack()
	require.Equal(t, legacy.ID(), ID)
	require.Equal(t, legacy.Region(), RegionName)
	require.Equal(t, legacy.Name(), PackName)
	require.Equal(t, legacy.Description(), Description)
	require.Equal(t, legacy.ID(), p.ID())
	require.Equal(t, legacy.Region(), p.Region())
	require.Equal(t, legacy.Name(), p.Name())
	require.Equal(t, legacy.Description(), p.Description())
	require.Equal(t, legacy.DefaultRules(), p.DefaultRules())
	require.Equal(t, legacyDefaultRules(), DefaultRules())
	require.Equal(t, asset().Digest, p.Digest())
}

func TestProfileDecisionParity(t *testing.T) {
	p, legacy := New(), newLegacyPack()
	full := &policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"ID"}, AllowedModelFamilies: []string{"openai"},
		DataResidency: "ID", CrossBorderAllowed: true, BlacklistedCountries: []policy.Region{"CN", "US", "CN", "cn"},
	}
	for _, tc := range []struct {
		name     string
		region   policy.Region
		family   string
		override *policy.ResidencyRule
	}{
		{"default allow", "SG", "openai", nil},
		{"literal global", "GLOBAL", "openai", nil},
		{"global is not a wildcard", "US", "openai", nil},
		{"region and family case", "sg", "OpenAI", nil},
		{"full override allows", "ID", "openai", full},
		{"full override retains duplicates", "CN", "unknown", full},
		{"blacklist is case sensitive", "Cn", "openai", full},
		{"empty override clears restrictions", "CN", "unknown", &policy.ResidencyRule{}},
		{"blacklist alone still denies", "CN", "unknown", &policy.ResidencyRule{BlacklistedCountries: []policy.Region{"CN"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := policy.EvalContext{ModelRegion: tc.region, UpstreamFamily: tc.family}
			require.Equal(t, legacy.Evaluate(t.Context(), in, tc.override), p.Evaluate(t.Context(), in, tc.override))
		})
	}
}

func TestProfileRuleReplacementParity(t *testing.T) {
	p, legacy := New(), newLegacyPack()
	rules := ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"openai"}, BlacklistedCountries: []policy.Region{"CN", "CN"}}
	p.SetRules(rules)
	legacy.SetRules(rules)
	require.Equal(t, legacy.DefaultRules(), p.DefaultRules())
	in := policy.EvalContext{ModelRegion: "CN", UpstreamFamily: "unknown"}
	denied := legacy.Evaluate(t.Context(), in, nil)
	require.Equal(t, denied, p.Evaluate(t.Context(), in, nil))
	require.Equal(t, []string{
		`model region "CN" not in allowed jurisdictions`, `model family "unknown" not in allowed families`,
		`blacklisted country "CN" blocked`, `blacklisted country "CN" blocked`,
	}, denied.Violations)
	require.Equal(t, `model region "CN" not in allowed jurisdictions; model family "unknown" not in allowed families; blacklisted country "CN" blocked; blacklisted country "CN" blocked`, denied.Reason)
	for _, override := range []*policy.ResidencyRule{{}, {AllowedJurisdictions: []policy.Region{"CN"}, AllowedModelFamilies: []string{"unknown"}}} {
		require.Equal(t, legacy.Evaluate(t.Context(), in, override), p.Evaluate(t.Context(), in, override))
	}
	require.Equal(t, denied, p.Evaluate(t.Context(), in, nil))
}

func TestProfileRuleSlicesRemainShallow(t *testing.T) {
	p := New()
	r := p.DefaultRules()
	r.AllowedJurisdictions[0] = "NZ"
	require.Equal(t, policy.Region("NZ"), p.DefaultRules().AllowedJurisdictions[0])

	custom := ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}}
	p.SetRules(custom)
	custom.AllowedJurisdictions[0] = "CN"
	in := policy.EvalContext{ModelRegion: "CN"}
	require.True(t, p.Evaluate(t.Context(), in, nil).Allowed)
	p.DefaultRules().AllowedJurisdictions[0] = "JP"
	require.Equal(t, policy.Region("JP"), custom.AllowedJurisdictions[0])
	require.False(t, p.Evaluate(t.Context(), in, nil).Allowed)
}

func TestProfileZeroValueRulesParity(t *testing.T) {
	var p Pack
	var legacy legacyPack
	in := policy.EvalContext{ModelRegion: "CN", UpstreamFamily: "unknown"}
	require.Equal(t, legacy.DefaultRules(), p.DefaultRules())
	require.Equal(t, legacy.Evaluate(t.Context(), in, nil), p.Evaluate(t.Context(), in, nil))
	require.Equal(t, asset().Digest, p.Digest())
}

func TestProfileTransformParity(t *testing.T) {
	p, legacy := New(), newLegacyPack()
	for _, tc := range []struct {
		name     string
		metadata map[string]string
	}{
		{"nil", nil}, {"empty", map[string]string{}}, {"populated", map[string]string{"keep": "yes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			in := verticals.Request{ModelRequested: "m", Prompt: "raw prompt", SystemPrompt: "raw system prompt", Metadata: tc.metadata}
			before := maps.Clone(in.Metadata)
			wantCtx, want, err := legacy.Transform(ctx, in)
			require.NoError(t, err)
			gotCtx, got, err := p.Transform(ctx, in)
			require.NoError(t, err)
			require.Same(t, wantCtx, gotCtx)
			require.Equal(t, want, got)
			require.Equal(t, before, in.Metadata)
			if tc.metadata != nil {
				got.Metadata["alias"] = "shared"
				require.Equal(t, "shared", tc.metadata["alias"])
			}
		})
	}
}

func TestProfileTransformHostLimit(t *testing.T) {
	p, legacy := New(), newLegacyPack()
	in := verticals.Request{Prompt: strings.Repeat("x", 1<<20)}
	_, got, err := p.Transform(t.Context(), in)
	require.NoError(t, err)
	require.Equal(t, verticals.Response{Prompt: in.Prompt}, got)
	// Empty pipelines still pass through the host's combined input budget.
	in.SystemPrompt = "y"
	_, want, err := legacy.Transform(t.Context(), in)
	require.NoError(t, err)
	require.Equal(t, verticals.Response{Prompt: in.Prompt}, want)
	_, got, err = p.Transform(t.Context(), in)
	require.ErrorIs(t, err, profile.ErrLimit)
	require.Equal(t, verticals.Response{Deny: true}, got)
}

func TestProfileReportParity(t *testing.T) {
	p, legacy := New(), newLegacyPack()
	for _, tc := range []struct{ name, org, from, until string }{
		{"normal", "org-1", "2026-01-01", "2026-01-31"}, {"raw", `a"b`, "line\nbreak", `q\r`},
	} {
		for _, mode := range []string{"saas", "onprem"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				want, err := legacy.Report(t.Context(), tc.org, tc.from, tc.until, mode)
				require.NoError(t, err)
				got, err := p.Report(t.Context(), tc.org, tc.from, tc.until, mode)
				require.NoError(t, err)
				require.Equal(t, want, got)
			})
		}
	}
}

func shippedProfile(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("YABANIN_VERTICAL_ASSETS"), ID+".json"))
	require.NoError(t, err)
	return raw
}

func assertUnavailable(t *testing.T, p *Pack) {
	t.Helper()
	const reason = "vertical pack unavailable"
	ctx := t.Context()
	require.Empty(t, p.Digest())
	require.Equal(t, policy.Decision{PackID: ID, Region: RegionName, Reason: reason},
		p.Evaluate(ctx, policy.EvalContext{ModelRegion: "ID", UpstreamFamily: "openai"}, &policy.ResidencyRule{}))
	gotCtx, out, err := p.Transform(ctx, verticals.Request{ModelRequested: "m", Prompt: "raw"})
	require.Same(t, ctx, gotCtx)
	require.EqualError(t, err, reason)
	require.Equal(t, verticals.Response{Deny: true, DenyReason: reason}, out)
	report, err := p.Report(ctx, "org", "", "", "saas")
	require.EqualError(t, err, reason)
	require.Nil(t, report)
}

func TestProfileUnverifiedAssetFailsClosed(t *testing.T) {
	raw := shippedProfile(t)
	for _, tc := range []struct {
		name string
		edit func(string) error
		want error
	}{
		{"removed", os.Remove, profile.ErrUnavailable},
		{"tampered", func(path string) error {
			changed := bytes.Clone(raw)
			changed[len(changed)-1] = ' '
			return os.WriteFile(path, changed, 0o600)
		}, profile.ErrDigestMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, ID+".json")
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			t.Setenv("YABANIN_VERTICAL_ASSETS", dir)
			_, err := Load("", "")
			require.NoError(t, err)
			require.NoError(t, tc.edit(path))
			p, err := Load(dir, asset().Digest)
			require.Nil(t, p)
			require.ErrorIs(t, err, tc.want)
			assertUnavailable(t, New())
		})
	}
}

func TestProfileOperatorPin(t *testing.T) {
	raw := shippedProfile(t)
	for _, tc := range []struct {
		name, from, to string
		want           error
	}{
		{"valid revision", `model region %q not in allowed jurisdictions`, `selected revision rejected region %q`, nil},
		{"wrong id", `"pack_id": "halal_bpjph"`, `"pack_id": "wrong_profile"`, profile.ErrInvalid},
		{"wrong region", `"region": "GLOBAL"`, `"region": "ID"`, profile.ErrInvalid},
		{"unknown member", `"steps": []`, `"steps": [], "unexpected": true`, profile.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			changed := bytes.Replace(raw, []byte(tc.from), []byte(tc.to), 1)
			require.NotEqual(t, raw, changed)
			changed = bytes.Replace(changed, []byte(`"pack_version": "1"`), []byte(`"pack_version": "2"`), 1)
			pin := fmt.Sprintf("%x", sha256.Sum256(changed))
			require.NoError(t, os.WriteFile(filepath.Join(dir, ID+".json"), changed, 0o600))
			p, err := Load(dir, pin)
			if tc.want != nil {
				require.Nil(t, p)
				require.ErrorIs(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			require.Equal(t, pin, p.Digest())
			require.Equal(t, legacyDefaultRules(), ResidencyRule(p.DefaultRules()))
			in := policy.EvalContext{ModelRegion: "CN", UpstreamFamily: "openai"}
			require.Equal(t, `selected revision rejected region "CN"`, p.Evaluate(t.Context(), in, nil).Reason)
		})
	}
}

func TestProfileRuleStateIsInstanceLocal(t *testing.T) {
	first, second := New(), New()
	first.DefaultRules().AllowedJurisdictions[0] = "NZ"
	in := policy.EvalContext{ModelRegion: "SG", UpstreamFamily: "openai"}
	require.False(t, first.Evaluate(t.Context(), in, nil).Allowed)
	require.True(t, second.Evaluate(t.Context(), in, nil).Allowed)
	first.SetRules(ResidencyRule{BlacklistedCountries: []policy.Region{"SG"}})
	require.Equal(t, []string{`blacklisted country "SG" blocked`}, first.Evaluate(t.Context(), in, nil).Violations)
	require.True(t, second.Evaluate(t.Context(), in, nil).Allowed)
	require.Equal(t, legacyDefaultRules(), ResidencyRule(second.DefaultRules()))
	require.Equal(t, second.Digest(), first.Digest())
}
