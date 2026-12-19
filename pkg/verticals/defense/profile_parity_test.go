package defense

import (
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

func loadShipped(t *testing.T) *Pack {
	t.Helper()
	p, err := Load("", "")
	require.NoError(t, err)
	return p
}

func TestDefenseProfileIdentity(t *testing.T) {
	p, old := loadShipped(t), newLegacyPack()
	require.Equal(t, old.ID(), p.ID())
	require.Equal(t, old.Region(), p.Region())
	require.Equal(t, old.Name(), p.Name())
	require.Equal(t, old.Description(), p.Description())
	require.Equal(t, old.DefaultRules(), p.DefaultRules())
	require.Equal(t, ResidencyRule(legacyDefaultRules()), DefaultRules())
	require.True(t, p.HasProgram())
	require.Equal(t, asset().Digest, p.Digest())
}

func TestDefenseExplicitRevision(t *testing.T) {
	file := ID + ".json"
	data, err := os.ReadFile(filepath.Join(os.Getenv("YABANIN_VERTICAL_ASSETS"), file))
	require.NoError(t, err)
	variant := strings.NewReplacer(`"pack_version": "1"`, `"pack_version": "2"`, `"itar",`, `"synthetic marker",`).Replace(string(data))
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(variant), 0o600))
	pin := fmt.Sprintf("%x", sha256.Sum256([]byte(variant)))
	p, err := Load(dir, pin)
	require.NoError(t, err)
	require.Equal(t, pin, p.Digest())
	require.Nil(t, p.ScreenPrompt("ITAR"))
	require.Equal(t, []ScreeningError{{Type: "itar_controlled", Message: `potential ITAR-controlled term detected: "synthetic marker"`, Code: 403}}, p.ScreenPrompt("Synthetic Marker"))
	p.AddToSovereignPool("member")
	in := verticals.Request{ModelRequested: "member", Prompt: "Synthetic Marker"}
	checkTransform(t, p.Transform, in, verticals.Response{Model: in.ModelRequested, Prompt: in.Prompt, Metadata: map[string]string{"itar_screened": "true", "flagged_terms": "1"}}, "")
	checkPoolReport(t, p, "1")
}

func TestDefenseDecisionParity(t *testing.T) {
	p, old := loadShipped(t), newLegacyPack()
	p.AddToSovereignPool("member")
	old.AddToSovereignPool("member")
	for _, tc := range []struct {
		name       string
		region     policy.Region
		override   *policy.ResidencyRule
		violations []string
	}{
		{"defaults", "CN", nil, []string{`model region "CN" not in sovereign pool`, `sanctioned country "CN" hard-denied by ITAR`}},
		{"duplicates", "CN", &policy.ResidencyRule{BlacklistedCountries: []policy.Region{"CN", "cn", "CN"}}, []string{`sanctioned country "CN" hard-denied by ITAR`, `sanctioned country "CN" hard-denied by ITAR`}},
		{"empty override", "CN", &policy.ResidencyRule{}, nil},
		{"no family or pool check", "US", nil, nil},
		{"empty region", "", nil, []string{`model region "" not in sovereign pool`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := policy.EvalContext{ModelRegion: tc.region, UpstreamFamily: "other", ModelRequested: "nonmember"}
			want := policy.Decision{PackID: "defense_itar", Region: "US", Allowed: len(tc.violations) == 0, Violations: tc.violations}
			require.Equal(t, want, old.Evaluate(t.Context(), in, tc.override))
			require.Equal(t, want, p.Evaluate(t.Context(), in, tc.override))
		})
	}
}

func TestDefenseSetRulesParity(t *testing.T) {
	p, old := loadShipped(t), newLegacyPack()
	rules := ResidencyRule{AllowedJurisdictions: []policy.Region{"CA"}, BlacklistedCountries: []policy.Region{"US"}}
	p.SetRules(rules)
	old.SetRules(legacyResidencyRule(rules))
	require.Equal(t, old.DefaultRules(), p.DefaultRules())
	in := policy.EvalContext{ModelRegion: "US"}
	for _, override := range []*policy.ResidencyRule{nil, {}} {
		require.Equal(t, old.Evaluate(t.Context(), in, override), p.Evaluate(t.Context(), in, override))
	}
}

func TestDefenseTransformParity(t *testing.T) {
	for _, tc := range []struct {
		name, model, prompt, system, errText string
		metadata, wantMetadata               map[string]string
	}{
		{name: "ordered screening", model: "member", prompt: "Controlled technical data; ITAR ITAR", wantMetadata: map[string]string{"itar_screened": "true", "flagged_terms": "2"}},
		{name: "system ignored", model: "member", prompt: "ordinary", system: "ITAR"},
		{name: "substring", model: "member", prompt: "guitar", wantMetadata: map[string]string{"itar_screened": "true", "flagged_terms": "1"}},
		{name: "updates caller metadata", model: "member", prompt: "ITAR", metadata: map[string]string{"flagged_terms": "0", "keep": "yes"}, wantMetadata: map[string]string{"itar_screened": "true", "flagged_terms": "1", "keep": "yes"}},
		{name: "pool denial before screening", model: "Member", prompt: "ITAR", metadata: map[string]string{"keep": "yes"}, errText: `model "Member" not in sovereign pool — ITAR violation`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, old := loadShipped(t), newLegacyPack()
			p.AddToSovereignPool("member")
			old.AddToSovereignPool("member")
			in := verticals.Request{OrgID: "org-b", ModelRequested: tc.model, Prompt: tc.prompt, SystemPrompt: tc.system, Metadata: maps.Clone(tc.metadata)}
			want := verticals.Response{Model: tc.model, Prompt: tc.prompt, Metadata: tc.wantMetadata}
			wantCallerMetadata := tc.metadata
			if tc.errText != "" {
				want = verticals.Response{Deny: true}
			} else if in.Metadata != nil {
				wantCallerMetadata = tc.wantMetadata
			}
			for _, transform := range []func(context.Context, verticals.Request) (context.Context, verticals.Response, error){old.Transform, p.Transform} {
				in.Metadata = maps.Clone(tc.metadata)
				checkTransform(t, transform, in, want, tc.errText)
				require.Equal(t, wantCallerMetadata, in.Metadata)
			}
		})
	}
}

func checkTransform(t *testing.T, transform func(context.Context, verticals.Request) (context.Context, verticals.Response, error), in verticals.Request, want verticals.Response, errText string) {
	t.Helper()
	ctx, got, err := transform(t.Context(), in)
	if errText == "" {
		require.NoError(t, err)
	} else {
		require.EqualError(t, err, errText)
	}
	require.Same(t, t.Context(), ctx)
	require.Equal(t, want, got)
}

func TestDefenseScreenPromptParity(t *testing.T) {
	p, old := loadShipped(t), newLegacyPack()
	for _, tc := range []struct {
		name, prompt string
		count        int
	}{
		{"none", "ordinary", 0},
		{"duplicates", "Controlled technical data; ITAR ITAR", 2},
		{"substring", "guitar", 1},
		{"all in reverse order", "Military application; National defense; Encryption export; Ballistic trajectory; Guided missile; Radar cross-section; Fire control; Munitions; Defense article; Controlled technical data; ITAR", 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var want []ScreeningError
			for _, finding := range old.ScreenPrompt(tc.prompt) {
				want = append(want, ScreeningError(finding))
			}
			require.Len(t, want, tc.count)
			require.Equal(t, want, p.ScreenPrompt(tc.prompt))
		})
	}
}

type poolPack interface {
	verticals.Vertical
	AddToSovereignPool(string)
	RemoveFromSovereignPool(string)
	IsInSovereignPool(string) bool
}

func TestDefensePoolAndReportParity(t *testing.T) {
	for _, p := range []poolPack{newLegacyPack(), loadShipped(t)} {
		t.Run(fmt.Sprintf("%T", p), func(t *testing.T) {
			require.True(t, p.IsInSovereignPool("other"))
			p.AddToSovereignPool("member")
			p.AddToSovereignPool("member")
			p.RemoveFromSovereignPool("missing")
			require.True(t, p.IsInSovereignPool("member"))
			require.False(t, p.IsInSovereignPool("Member"))
			checkPoolReport(t, p, "1")
			p.RemoveFromSovereignPool("member")
			require.True(t, p.IsInSovereignPool("other"))
			checkTransform(t, p.Transform, verticals.Request{ModelRequested: "other"}, verticals.Response{Model: "other"}, "")
			checkPoolReport(t, p, "0")
		})
	}
}

func checkPoolReport(t *testing.T, p verticals.Vertical, size string) {
	t.Helper()
	for _, tc := range []struct{ org, from, until, want string }{
		{"org-a", "2024-01-01", "2024-12-31", `{"vertical":"defense","org_id":"org-a","from":"2024-01-01","until":"2024-12-31","compliance":"itar","sovereign_pool_size":` + size + `}`},
		{`org"b`, "start\nraw", `end\raw`, "{\"vertical\":\"defense\",\"org_id\":\"org\"b\",\"from\":\"start\nraw\",\"until\":\"end\\raw\",\"compliance\":\"itar\",\"sovereign_pool_size\":" + size + "}"},
	} {
		for _, mode := range []string{"saas", "onprem"} {
			out, err := p.Report(t.Context(), tc.org, tc.from, tc.until, mode)
			require.NoError(t, err)
			require.Equal(t, []byte(tc.want), out, "mode %s, org %q", mode, tc.org)
		}
	}
}

func TestDefensePoolsAreInstanceLocal(t *testing.T) {
	p, q := loadShipped(t), loadShipped(t)
	p.AddToSovereignPool("first")
	require.False(t, p.IsInSovereignPool("second"))
	require.True(t, q.IsInSovereignPool("second"))
	checkPoolReport(t, q, "0")
	q.AddToSovereignPool("second")
	require.False(t, q.IsInSovereignPool("first"))
	require.False(t, p.IsInSovereignPool("second"))
	in := verticals.Request{ModelRequested: "second"}
	checkTransform(t, p.Transform, in, verticals.Response{Deny: true}, `model "second" not in sovereign pool — ITAR violation`)
	checkTransform(t, q.Transform, in, verticals.Response{Model: "second"}, "")
}

func TestDefensePoolLimitFailsClosed(t *testing.T) {
	p := loadShipped(t)
	p.AddToSovereignPool(strings.Repeat("a", 513))
	require.False(t, p.IsInSovereignPool("other"))
	_, out, err := p.Transform(t.Context(), verticals.Request{ModelRequested: "other"})
	require.ErrorIs(t, err, profile.ErrLimit)
	require.Equal(t, verticals.Response{Deny: true}, out)
	checkPoolReport(t, p, "0")
}

func TestDefenseTransformHostTextLimit(t *testing.T) {
	p := loadShipped(t)
	in := verticals.Request{Prompt: "ITAR", SystemPrompt: strings.Repeat("s", 1<<20)}
	_, out, err := p.Transform(t.Context(), in)
	require.ErrorIs(t, err, profile.ErrLimit)
	require.Equal(t, verticals.Response{Deny: true}, out)
	require.Nil(t, p.ScreenPrompt(in.SystemPrompt+in.Prompt))
}

func TestDefensePoolUpdatesDoNotInterruptMember(t *testing.T) {
	p := loadShipped(t)
	p.AddToSovereignPool("member")
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 100 {
			p.AddToSovereignPool("other")
			p.RemoveFromSovereignPool("other")
		}
	})
	defer wg.Wait()
	for range 100 {
		in := verticals.Request{ModelRequested: "member"}
		checkTransform(t, p.Transform, in, verticals.Response{Model: "member"}, "")
	}
}

func TestDefenseProfileFailClosed(t *testing.T) {
	file := ID + ".json"
	data, err := os.ReadFile(filepath.Join(os.Getenv("YABANIN_VERTICAL_ASSETS"), file))
	require.NoError(t, err)
	dir := t.TempDir()
	path := filepath.Join(dir, file)
	pin := loadShipped(t).Digest()
	t.Setenv("YABANIN_VERTICAL_ASSETS", dir)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	verified := loadShipped(t)
	require.NoError(t, os.Remove(path))
	p, err := Load(dir, pin)
	require.ErrorIs(t, err, profile.ErrUnavailable)
	require.Nil(t, p)
	missing := New()
	checkUnavailableProfile(t, missing)
	tampered := append([]byte(nil), data...)
	tampered[len(tampered)-1] = ' '
	require.NotEqual(t, data, tampered)
	require.NoError(t, os.WriteFile(path, tampered, 0o600))
	p, err = Load(dir, pin)
	require.ErrorIs(t, err, profile.ErrDigestMismatch)
	require.Nil(t, p)
	checkUnavailableProfile(t, New())
	wrongID := strings.Replace(string(data), `"pack_id": "defense_itar"`, `"pack_id": "other"`, 1)
	require.NotEqual(t, string(data), wrongID)
	require.NoError(t, os.WriteFile(path, []byte(wrongID), 0o600))
	p, err = Load(dir, fmt.Sprintf("%x", sha256.Sum256([]byte(wrongID))))
	require.ErrorIs(t, err, profile.ErrInvalid)
	require.Nil(t, p)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	checkUnavailableProfile(t, missing)
	require.Equal(t, pin, loadShipped(t).Digest())
	checkPoolReport(t, verified, "0")
}

func checkUnavailableProfile(t *testing.T, p *Pack) {
	t.Helper()
	require.Empty(t, p.Digest())
	require.False(t, p.HasProgram())
	require.False(t, p.Evaluate(t.Context(), policy.EvalContext{}, &policy.ResidencyRule{}).Allowed)
	require.False(t, p.IsInSovereignPool("any"))
	require.Nil(t, p.ScreenPrompt("ITAR"))
	p.AddToSovereignPool("any")
	p.RemoveFromSovereignPool("any")
	_, out, err := p.Transform(t.Context(), verticals.Request{ModelRequested: "any", Prompt: "ITAR"})
	require.Error(t, err)
	require.Equal(t, verticals.Response{Deny: true}, out)
	report, err := p.Report(t.Context(), "org", "", "", "saas")
	require.Error(t, err)
	require.Nil(t, report)
}

// The frozen oracle keeps the asset and program host out of the expected results.

// Constants.
const (
	legacyID          = "defense_itar"
	legacyRegionName  = policy.Region("US")
	legacyPackName    = "Defense ITAR Compliance"
	legacyDescription = "ITAR screening + sovereign-only pool: hard-deny non-sovereign models for defense orgs, screen prompts for controlled technical data."
)

// ResidencyRule mirrors policy.ResidencyRule.
type legacyResidencyRule struct {
	AllowedJurisdictions []policy.Region `json:"allowed_jurisdictions"`
	AllowedModelFamilies []string        `json:"allowed_model_families"`
	DataResidency        policy.Region   `json:"data_residency"`
	CrossBorderAllowed   bool            `json:"cross_border_allowed"`
	BlacklistedCountries []policy.Region `json:"blacklisted_countries"`
}

// DefaultRules returns the built-in rule set — defense is sovereign-only.
func legacyDefaultRules() legacyResidencyRule {
	return legacyResidencyRule{
		AllowedJurisdictions: []policy.Region{"US"},
		AllowedModelFamilies: []string{"sovereign_us", "open_weights"}, // NO commodity cloud models
		DataResidency:        "US",
		CrossBorderAllowed:   false,
		BlacklistedCountries: []policy.Region{"CN", "RU", "IR", "KP"},
	}
}

// ScreeningError represents an ITAR screening violation.
type legacyScreeningError struct {
	Type    string `json:"type"` // "itar_controlled", "sanctioned_country", "unapproved_model"
	Message string `json:"message"`
	Code    int    `json:"code"` // 403-like error code for the caller
}

// Pack is the Defense vertical pack.
type legacyPack struct {
	mu   sync.RWMutex
	rule legacyResidencyRule
	// sovereignPool contains models explicitly approved for defense use.
	sovereignPool map[string]bool
	// screeningKeywords holds ITAR-related terms to screen.
	screeningTerms []string
}

// New creates a new Defense pack with default rules and ITAR screening terms.
func newLegacyPack() *legacyPack {
	p := &legacyPack{
		rule:          legacyDefaultRules(),
		sovereignPool: make(map[string]bool),
		screeningTerms: []string{
			"itar", "controlled technical data", "defense article",
			"munitions", "fire control", "radar cross-section",
			"guided missile", "ballistic trajectory", "encryption export",
			"national defense", "military application",
		},
	}
	return p
}

// ID implements verticals.Vertical.
func (p *legacyPack) ID() string { return legacyID }

// Region implements policy.Pack.
func (p *legacyPack) Region() policy.Region { return legacyRegionName }

// Name returns the human-readable pack name.
func (p *legacyPack) Name() string { return legacyPackName }

// Description returns a short description of the pack's compliance scope.
func (p *legacyPack) Description() string { return legacyDescription }

// DefaultRules is exposed for DB seeding / admin UI.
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

// SetRules updates the pack's residency rules.
func (p *legacyPack) SetRules(r legacyResidencyRule) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rule = r
}

// AddToSovereignPool adds a model to the sovereign-only pool.
func (p *legacyPack) AddToSovereignPool(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sovereignPool[model] = true
}

// RemoveFromSovereignPool removes a model from the sovereign pool.
func (p *legacyPack) RemoveFromSovereignPool(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.sovereignPool, model)
}

// IsInSovereignPool checks if a model is in the sovereign pool.
func (p *legacyPack) IsInSovereignPool(model string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.sovereignPool) == 0 {
		return true // empty pool = all allowed (nil maps have len 0)
	}
	_, exists := p.sovereignPool[model]
	return exists
}

// Evaluate implements policy.Pack — defense pack has hard residency gate.
func (p *legacyPack) Evaluate(_ context.Context, in policy.EvalContext, overrideRules *policy.ResidencyRule) policy.Decision {
	rule := p.rule
	if overrideRules != nil {
		rule = legacyResidencyRule{
			AllowedJurisdictions: overrideRules.AllowedJurisdictions,
			AllowedModelFamilies: overrideRules.AllowedModelFamilies,
			DataResidency:        overrideRules.DataResidency,
			CrossBorderAllowed:   overrideRules.CrossBorderAllowed,
			BlacklistedCountries: overrideRules.BlacklistedCountries,
		}
	}

	var violations []string

	// Defense: model MUST be in a sovereign jurisdiction.
	if len(rule.AllowedJurisdictions) > 0 && !policy.RegionIn(in.ModelRegion, rule.AllowedJurisdictions) {
		violations = append(violations, fmt.Sprintf("model region %q not in sovereign pool", in.ModelRegion))
	}

	// Blacklisted countries are hard-deny.
	for _, bk := range rule.BlacklistedCountries {
		if in.ModelRegion == bk {
			violations = append(violations, fmt.Sprintf("sanctioned country %q hard-denied by ITAR", bk))
		}
	}

	return policy.Decision{
		Allowed:    len(violations) == 0,
		Region:     legacyRegionName,
		PackID:     legacyID,
		Reason:     "",
		Violations: violations,
	}
}

// ScreenPrompt checks a prompt for ITAR-controlled technical data.
func (p *legacyPack) ScreenPrompt(prompt string) []legacyScreeningError {
	var errors []legacyScreeningError
	lower := strings.ToLower(prompt)
	for _, term := range p.screeningTerms {
		if strings.Contains(lower, term) {
			errors = append(errors, legacyScreeningError{
				Type:    "itar_controlled",
				Message: fmt.Sprintf("potential ITAR-controlled term detected: %q", term),
				Code:    403,
			})
		}
	}
	return errors
}

// Transform implements verticals.Vertical — hard-deny non-sovereign models and screen for ITAR terms.
func (p *legacyPack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	// Check sovereign pool membership.
	if len(p.sovereignPool) > 0 && !p.IsInSovereignPool(in.ModelRequested) {
		return ctx, verticals.Response{
			Deny:   true,
			Model:  "",
			Prompt: "",
		}, fmt.Errorf("model %q not in sovereign pool — ITAR violation", in.ModelRequested)
	}

	// Screen for ITAR terms.
	screens := p.ScreenPrompt(in.Prompt)
	if len(screens) > 0 {
		if in.Metadata == nil {
			in.Metadata = make(map[string]string)
		}
		in.Metadata["itar_screened"] = "true"
		in.Metadata["flagged_terms"] = fmt.Sprintf("%d", len(screens))

		// In defense mode, flag for manual review rather than auto-deny.
		// The gateway can choose to hard-deny or route to human review.
	}

	resp := verticals.Response{
		Model:    in.ModelRequested,
		Prompt:   in.Prompt,
		Metadata: in.Metadata,
	}
	return ctx, resp, nil
}

// Report implements verticals.Vertical — generates ITAR compliance report.
func (p *legacyPack) Report(_ context.Context, orgID string, from, until string, mode string) ([]byte, error) {
	p.mu.RLock()
	poolSize := len(p.sovereignPool)
	p.mu.RUnlock()

	return []byte(fmt.Sprintf(
		`{"vertical":"defense","org_id":"%s","from":"%s","until":"%s","compliance":"itar","sovereign_pool_size":%d}`,
		orgID, from, until, poolSize,
	)), nil
}

// Ensure Pack implements verticals.Vertical at compile time.
var _ verticals.Vertical = (*legacyPack)(nil)
