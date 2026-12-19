package halal_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/halal"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

const (
	// Do not edit the byte-frozen legacy_oracle_test.go; only its package clause
	// differs from pkg/verticals/halal/pack.go at 8a0e096b816bc768577ba0a31f5030e5a28e45ed.
	legacyOracleSHA256 = "73a14473888665871bb34804eb3e023ea5875435e6b480e6e126552ae42e8380"
	shippedSHA256      = "fc7102f9a44f065f24d3b529517130d60eb9fb4f419769695be7e895ed31a2e3"
)

func TestLegacyOracleMatchesBase(t *testing.T) {
	raw, err := os.ReadFile("legacy_oracle_test.go")
	require.NoError(t, err)
	body, ok := bytes.CutPrefix(raw, []byte("package halal_test\n"))
	require.True(t, ok, "oracle package clause changed")
	base := append([]byte("package halal\n"), body...)
	require.Equal(t, legacyOracleSHA256, fmt.Sprintf("%x", sha256.Sum256(base)))
}

func TestProfileDefaultsParity(t *testing.T) {
	p, err := halal.Load("", "")
	require.NoError(t, err)
	legacy := New()
	require.Equal(t, halal.ID, legacy.ID())
	require.Equal(t, halal.RegionName, legacy.Region())
	require.Equal(t, halal.PackName, legacy.Name())
	require.Equal(t, halal.Description, legacy.Description())
	require.Equal(t, legacy.ID(), p.ID())
	require.Equal(t, legacy.Region(), p.Region())
	require.Equal(t, legacy.Name(), p.Name())
	require.Equal(t, legacy.Description(), p.Description())
	require.Equal(t, legacy.DefaultRules(), p.DefaultRules())
	require.Equal(t, DefaultRules(), ResidencyRule(halal.DefaultRules()))
	require.Equal(t, shippedSHA256, fmt.Sprintf("%x", sha256.Sum256(shippedProfile(t))))
}

func TestProfileDoesNotExposeAssignmentDigest(t *testing.T) {
	p, err := halal.Load("", "")
	require.NoError(t, err)
	_, ok := any(p).(interface{ Digest() string })
	require.False(t, ok, "the gateway would accept pinned assignments for this pack")
}

func TestProfileDecisionParity(t *testing.T) {
	p, legacy := halal.New(), New()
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
	p, legacy := halal.New(), New()
	rules := ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"openai"}, BlacklistedCountries: []policy.Region{"CN", "CN"}}
	p.SetRules(halal.ResidencyRule(rules))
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
	full := &policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"CN"}, AllowedModelFamilies: []string{"unknown"},
		DataResidency: "CN", CrossBorderAllowed: true, BlacklistedCountries: []policy.Region{"US"},
	}
	for _, tc := range []struct {
		name     string
		override *policy.ResidencyRule
		allowed  bool
	}{
		{"full override replaces stored rules", full, true},
		{"empty override clears restrictions for one call", &policy.ResidencyRule{}, true},
		{"nil override restores stored rules", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := p.Evaluate(t.Context(), in, tc.override)
			require.Equal(t, tc.allowed, got.Allowed)
			require.Equal(t, legacy.Evaluate(t.Context(), in, tc.override), got)
			require.Equal(t, policy.ResidencyRule(rules), p.DefaultRules())
		})
	}
}

func TestProfileSetRulesCopiesSlices(t *testing.T) {
	legacy, p := New(), halal.New()
	rules := ResidencyRule{
		AllowedJurisdictions: []policy.Region{"SG"}, AllowedModelFamilies: []string{"openai"},
		BlacklistedCountries: []policy.Region{"CN"},
	}
	legacy.SetRules(rules)
	p.SetRules(halal.ResidencyRule(rules))
	in := policy.EvalContext{ModelRegion: "SG", UpstreamFamily: "openai"}
	require.True(t, legacy.Evaluate(t.Context(), in, nil).Allowed)
	require.True(t, p.Evaluate(t.Context(), in, nil).Allowed)
	rules.AllowedJurisdictions[0], rules.AllowedModelFamilies[0], rules.BlacklistedCountries[0] = "NZ", "unknown", "SG"
	require.Len(t, legacy.Evaluate(t.Context(), in, nil).Violations, 3)
	require.True(t, p.Evaluate(t.Context(), in, nil).Allowed)
}

func TestProfileDefaultRulesCopiesSlices(t *testing.T) {
	p, legacy := halal.New(), New()
	in := policy.EvalContext{ModelRegion: "SG", UpstreamFamily: "openai"}
	for _, read := range []func() policy.ResidencyRule{p.DefaultRules, legacy.DefaultRules} {
		rules := read()
		rules.AllowedJurisdictions[0] = "NZ"
		rules.AllowedModelFamilies[0] = "unknown"
	}
	require.Len(t, legacy.Evaluate(t.Context(), in, nil).Violations, 2)
	require.True(t, p.Evaluate(t.Context(), in, nil).Allowed)

	second := halal.New()
	p.SetRules(halal.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"SG"}, AllowedModelFamilies: []string{"openai"},
		BlacklistedCountries: []policy.Region{"CN"},
	})
	active := p.DefaultRules()
	active.AllowedJurisdictions[0] = "NZ"
	active.AllowedModelFamilies[0] = "unknown"
	active.BlacklistedCountries[0] = "SG"
	require.True(t, p.Evaluate(t.Context(), in, nil).Allowed)
	require.True(t, second.Evaluate(t.Context(), in, nil).Allowed)
	require.Equal(t, policy.ResidencyRule(DefaultRules()), second.DefaultRules())
}

func TestProfileZeroValueFailsClosed(t *testing.T) {
	var legacy Pack
	in := policy.EvalContext{ModelRegion: "CN", UpstreamFamily: "unknown"}
	require.Equal(t, policy.ResidencyRule{}, legacy.DefaultRules())
	require.True(t, legacy.Evaluate(t.Context(), in, nil).Allowed)
	require.NotEmpty(t, halal.New().Name(), "the shipped profile must be available")
	assertUnavailable(t, &halal.Pack{})
}

func TestProfileTransformParity(t *testing.T) {
	p, legacy := halal.New(), New()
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
			legacyInput := in
			legacyInput.Metadata = maps.Clone(in.Metadata)
			wantCtx, want, err := legacy.Transform(ctx, legacyInput)
			require.NoError(t, err)
			require.Equal(t, before, legacyInput.Metadata)
			gotCtx, got, err := p.Transform(ctx, in)
			require.NoError(t, err)
			require.Same(t, wantCtx, gotCtx)
			require.Equal(t, want, got)
			require.Equal(t, before, in.Metadata)
			assertMetadataIdentity(t, legacyInput.Metadata, want.Metadata)
			assertMetadataIdentity(t, in.Metadata, got.Metadata)
		})
	}
}

func assertMetadataIdentity(t *testing.T, input, output map[string]string) {
	t.Helper()
	if input == nil {
		require.Nil(t, output)
		return
	}
	require.NotNil(t, output)
	output["alias"] = "shared"
	require.Equal(t, "shared", input["alias"])
}

func TestProfileTransformBypassesTextBudget(t *testing.T) {
	p, legacy := halal.New(), New()
	const limit = 1 << 20
	for _, size := range []int{limit, limit + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			in := verticals.Request{Prompt: strings.Repeat("x", size)}
			_, want, err := legacy.Transform(t.Context(), in)
			require.NoError(t, err)
			_, got, err := p.Transform(t.Context(), in)
			require.NoError(t, err)
			require.Equal(t, want.Prompt, got.Prompt, "passthrough changed the prompt")
			want.Prompt, got.Prompt = "", ""
			require.Equal(t, want, got)
		})
	}
}

func TestProfileReportParity(t *testing.T) {
	p, legacy := halal.New(), New()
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
	raw, err := fs.ReadFile(os.DirFS(os.Getenv("YABANIN_VERTICAL_ASSETS")), ID+".json")
	require.NoError(t, err)
	return raw
}

func assertUnavailable(t *testing.T, p *halal.Pack) {
	t.Helper()
	const reason = "vertical pack unavailable"
	ctx := t.Context()
	require.Empty(t, p.Name())
	require.Empty(t, p.Description())
	require.Equal(t, policy.ResidencyRule{}, p.DefaultRules())
	p.SetRules(halal.ResidencyRule(DefaultRules()))
	require.Equal(t, policy.ResidencyRule{}, p.DefaultRules())
	in := policy.EvalContext{ModelRegion: "ID", UpstreamFamily: "openai"}
	want := policy.Decision{PackID: ID, Region: RegionName, Reason: reason}
	require.Equal(t, want, p.Evaluate(ctx, in, nil))
	require.Equal(t, want, p.Evaluate(ctx, in, &policy.ResidencyRule{}))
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
			_, err := halal.Load("", "")
			require.NoError(t, err)
			require.Equal(t, DefaultRules(), ResidencyRule(halal.DefaultRules()))
			require.NoError(t, tc.edit(path))
			p, err := halal.Load("", "")
			require.Nil(t, p)
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, halal.ResidencyRule{}, halal.DefaultRules())
			unavailable := halal.New()
			assertUnavailable(t, unavailable)
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			assertUnavailable(t, unavailable)
			require.NotEmpty(t, halal.New().Name())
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
			p, err := halal.Load(dir, pin)
			if tc.want != nil {
				require.Nil(t, p)
				require.ErrorIs(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			require.Equal(t, DefaultRules(), ResidencyRule(p.DefaultRules()))
			in := policy.EvalContext{ModelRegion: "CN", UpstreamFamily: "openai"}
			require.Equal(t, `selected revision rejected region "CN"`, p.Evaluate(t.Context(), in, nil).Reason)
		})
	}
}
