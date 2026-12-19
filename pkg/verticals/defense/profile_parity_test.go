package defense_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/defense"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

const shippedDigest = "b224f158a2c01a960da5c256978ec779bf97767a1860a76e61947c1d12419a29"

// Do not edit the byte-frozen legacy_oracle_test.go; only its package clause
// differs from pkg/verticals/defense/pack.go at 8a0e096b816bc768577ba0a31f5030e5a28e45ed.
//
//go:embed legacy_oracle_test.go
var legacyOracle []byte

func TestDefenseLegacyOracleSHA256(t *testing.T) {
	const testClause = "\npackage defense_test\n"
	const baseDigest = "f5564c53038c157bcdb8b853c1c3441deee414d41e04c75ddb6acc5e5212c46f"
	require.Equal(t, 1, bytes.Count(legacyOracle, []byte(testClause)), "oracle package clause changed")
	base := bytes.Replace(legacyOracle, []byte(testClause), []byte("\npackage defense\n"), 1)
	require.Equal(t, baseDigest, fmt.Sprintf("%x", sha256.Sum256(base)))
}

func loadShipped(t *testing.T) *defense.Pack {
	t.Helper()
	p, err := defense.Load("", "")
	require.NoError(t, err)
	return p
}

func TestDefenseProfileIdentity(t *testing.T) {
	p, old := loadShipped(t), New()
	require.Equal(t, ID, defense.ID)
	require.Equal(t, RegionName, defense.RegionName)
	require.Equal(t, PackName, defense.PackName)
	require.Equal(t, Description, defense.Description)
	require.Equal(t, old.ID(), p.ID())
	require.Equal(t, old.Region(), p.Region())
	require.Equal(t, old.Name(), p.Name())
	require.Equal(t, old.Description(), p.Description())
	require.Equal(t, old.DefaultRules(), p.DefaultRules())
	require.Equal(t, defense.ResidencyRule(DefaultRules()), defense.DefaultRules())
	require.True(t, p.HasProgram())
	_, assignable := any(p).(interface{ Digest() string })
	require.False(t, assignable, "the gateway treats Digest providers as assignment candidates")
}

func TestDefenseExplicitRevision(t *testing.T) {
	data := shippedDefenseAsset(t)
	variant := strings.NewReplacer(`"pack_version": "1"`, `"pack_version": "2"`, `"itar",`, `"synthetic marker",`).Replace(string(data))
	root := tempDefenseAssets(t)
	require.NoError(t, root.WriteFile(ID+".json", []byte(variant), 0o600))
	pin := fmt.Sprintf("%x", sha256.Sum256([]byte(variant)))
	p, err := defense.Load(root.Name(), pin)
	require.NoError(t, err)
	require.Nil(t, p.ScreenPrompt("ITAR"))
	require.Equal(t, []defense.ScreeningError{{Type: "itar_controlled", Message: `potential ITAR-controlled term detected: "synthetic marker"`, Code: 403}}, p.ScreenPrompt("Synthetic Marker"))
	p.AddToSovereignPool("member")
	in := verticals.Request{ModelRequested: "member", Prompt: "Synthetic Marker"}
	checkTransform(t, p.Transform, in, verticals.Response{Model: in.ModelRequested, Prompt: in.Prompt, Metadata: map[string]string{"itar_screened": "true", "flagged_terms": "1"}}, "")
	checkPoolReport(t, p, "1")
}

func shippedDefenseAsset(t *testing.T) []byte {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS(os.Getenv("YABANIN_VERTICAL_ASSETS")), ID+".json")
	require.NoError(t, err)
	return data
}

func tempDefenseAssets(t *testing.T) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	return root
}

func TestDefenseDecisionParity(t *testing.T) {
	p, old := loadShipped(t), New()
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
	p, old := loadShipped(t), New()
	rules := ResidencyRule{
		AllowedJurisdictions: []policy.Region{"CA"}, AllowedModelFamilies: []string{"instance"},
		DataResidency: "CA", BlacklistedCountries: []policy.Region{"US"},
	}
	p.SetRules(defense.ResidencyRule(rules))
	old.SetRules(rules)
	require.Equal(t, old.DefaultRules(), p.DefaultRules())
	override := &policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"per_call"},
		DataResidency: "US", CrossBorderAllowed: true, BlacklistedCountries: []policy.Region{"CA"},
	}
	in := policy.EvalContext{ModelRegion: "US"}
	allow := policy.Decision{PackID: "defense_itar", Region: "US", Allowed: true}
	deny := policy.Decision{PackID: "defense_itar", Region: "US", Violations: []string{`model region "US" not in sovereign pool`, `sanctioned country "US" hard-denied by ITAR`}}
	for _, evaluate := range []func(context.Context, policy.EvalContext, *policy.ResidencyRule) policy.Decision{old.Evaluate, p.Evaluate} {
		require.Equal(t, deny, evaluate(t.Context(), in, nil))
		require.Equal(t, allow, evaluate(t.Context(), in, &policy.ResidencyRule{}))
		require.Equal(t, allow, evaluate(t.Context(), in, override))
		require.Equal(t, deny, evaluate(t.Context(), in, nil))
	}
	require.Equal(t, policy.ResidencyRule(rules), p.DefaultRules())
}

func TestDefenseRuleSlicesDoNotAlias(t *testing.T) {
	p, old := loadShipped(t), New()
	want := old.DefaultRules()
	returned := p.DefaultRules()
	returned.AllowedJurisdictions[0] = "GB"
	returned.AllowedModelFamilies[0] = "changed"
	returned.BlacklistedCountries[0] = "US"
	require.Equal(t, want, p.DefaultRules(), "shipped rule copies")

	input := ResidencyRule{AllowedJurisdictions: []policy.Region{"CA"}, AllowedModelFamilies: []string{"instance"}, BlacklistedCountries: []policy.Region{"JP"}}
	want = policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"CA"}, AllowedModelFamilies: []string{"instance"}, BlacklistedCountries: []policy.Region{"JP"}}
	p.SetRules(defense.ResidencyRule(input))
	old.SetRules(input)
	input.AllowedJurisdictions[0] = "US"
	input.AllowedModelFamilies[0] = "from_input"
	input.BlacklistedCountries[0] = "CA"
	require.Equal(t, policy.ResidencyRule(input), old.DefaultRules())
	require.Equal(t, want, p.DefaultRules(), "SetRules isolates all input slices")

	legacyReturned := old.DefaultRules()
	legacyReturned.AllowedJurisdictions[0] = "GB"
	legacyReturned.AllowedModelFamilies[0] = "from_getter"
	legacyReturned.BlacklistedCountries[0] = "US"
	require.Equal(t, legacyReturned, policy.ResidencyRule(input))
	returned = p.DefaultRules()
	returned.AllowedJurisdictions[0] = "GB"
	returned.AllowedModelFamilies[0] = "from_getter"
	returned.BlacklistedCountries[0] = "US"
	require.Equal(t, want, p.DefaultRules(), "DefaultRules isolates all returned override slices")
}

func TestDefenseTransformParity(t *testing.T) {
	for _, tc := range []struct {
		name, model, prompt, system, errText string
		metadata, wantMetadata               map[string]string
	}{
		{name: "ordered screening", model: "member", prompt: "Controlled technical data; ITAR ITAR", wantMetadata: map[string]string{"itar_screened": "true", "flagged_terms": "2"}},
		{name: "system ignored", model: "member", prompt: "ordinary", system: "ITAR"},
		{name: "substring", model: "member", prompt: "guitar", wantMetadata: map[string]string{"itar_screened": "true", "flagged_terms": "1"}},
		{name: "clean empty caller map", model: "member", prompt: "ordinary", metadata: map[string]string{}, wantMetadata: map[string]string{}},
		{name: "clean populated caller map", model: "member", prompt: "ordinary", metadata: map[string]string{"keep": "yes"}, wantMetadata: map[string]string{"keep": "yes"}},
		{name: "flagged empty caller map", model: "member", prompt: "ITAR", metadata: map[string]string{}, wantMetadata: map[string]string{"itar_screened": "true", "flagged_terms": "1"}},
		{name: "flagged populated caller map", model: "member", prompt: "ITAR", metadata: map[string]string{"flagged_terms": "0", "keep": "yes"}, wantMetadata: map[string]string{"itar_screened": "true", "flagged_terms": "1", "keep": "yes"}},
		{name: "pool denial before screening", model: "Member", prompt: "ITAR", metadata: map[string]string{"keep": "yes"}, errText: `model "Member" not in sovereign pool — ITAR violation`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range []poolPack{New(), loadShipped(t)} {
				p.AddToSovereignPool("member")
				in := verticals.Request{OrgID: "org-b", ModelRequested: tc.model, Prompt: tc.prompt, SystemPrompt: tc.system, Metadata: maps.Clone(tc.metadata)}
				if tc.errText != "" {
					checkTransform(t, p.Transform, in, verticals.Response{Deny: true}, tc.errText)
					require.Equal(t, tc.metadata, in.Metadata)
					continue
				}
				want := verticals.Response{Model: tc.model, Prompt: tc.prompt, Metadata: tc.wantMetadata}
				out := checkTransform(t, p.Transform, in, want, "")
				if in.Metadata != nil {
					require.Equal(t, tc.wantMetadata, in.Metadata)
					out.Metadata["identity_probe"] = "visible to caller"
					require.Equal(t, "visible to caller", in.Metadata["identity_probe"], "%T returned a different map", p)
				}
			}
		})
	}
}

func checkTransform(t *testing.T, transform func(context.Context, verticals.Request) (context.Context, verticals.Response, error), in verticals.Request, want verticals.Response, errText string) verticals.Response {
	t.Helper()
	ctx, got, err := transform(t.Context(), in)
	if errText == "" {
		require.NoError(t, err)
	} else {
		require.EqualError(t, err, errText)
	}
	require.Same(t, t.Context(), ctx)
	require.Equal(t, want, got)
	return got
}

func TestDefenseScreenPromptParity(t *testing.T) {
	p, old := loadShipped(t), New()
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
			var want []defense.ScreeningError
			for _, finding := range old.ScreenPrompt(tc.prompt) {
				want = append(want, defense.ScreeningError(finding))
			}
			require.Len(t, want, tc.count)
			checked, err := p.ScreenPromptChecked(tc.prompt)
			require.NoError(t, err)
			require.Equal(t, want, checked)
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
	for _, p := range []poolPack{New(), loadShipped(t)} {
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
	p.AddToSovereignPool("member")
	require.False(t, p.IsInSovereignPool("member"))
	_, out, err := p.Transform(t.Context(), verticals.Request{ModelRequested: "member"})
	require.ErrorIs(t, err, profile.ErrLimit)
	require.Equal(t, verticals.Response{Deny: true}, out)
	p.RemoveFromSovereignPool("member")
	checkPoolReport(t, p, "0")
}

func TestDefenseTransformHostTextLimit(t *testing.T) {
	p := loadShipped(t)
	in := verticals.Request{Prompt: "ITAR", SystemPrompt: strings.Repeat("s", 1<<20)}
	_, out, err := p.Transform(t.Context(), in)
	require.ErrorIs(t, err, profile.ErrLimit)
	require.Equal(t, verticals.Response{Deny: true}, out)
	findings, err := p.ScreenPromptChecked(in.SystemPrompt + in.Prompt)
	require.ErrorIs(t, err, profile.ErrLimit)
	require.Nil(t, findings)
}

func TestDefenseScreeningScanWorkLimit(t *testing.T) {
	p := loadShipped(t)
	p.AddToSovereignPool("member")
	metadata := map[string]string{"keep": "yes"}
	// U+023A takes two bytes but lowercases to the three-byte U+2C65 in Go.
	prompt := "ITAR " + strings.Repeat("Ⱥ", (1<<19)-32)
	require.Less(t, len(prompt)+len("member"), 1<<20)
	require.Greater(t, 11*len(strings.ToLower(prompt)), 16<<20)
	_, out, err := p.Transform(t.Context(), verticals.Request{Prompt: prompt, ModelRequested: "member", Metadata: metadata})
	require.ErrorIs(t, err, profile.ErrLimit)
	require.Equal(t, verticals.Response{Deny: true}, out)
	require.Equal(t, map[string]string{"keep": "yes"}, metadata)
	findings, err := p.ScreenPromptChecked(prompt)
	require.ErrorIs(t, err, profile.ErrLimit)
	require.Nil(t, findings, "partial results must not be returned")
	require.PanicsWithValue(t, profile.ErrLimit, func() { p.ScreenPrompt(prompt) })

	smaller := "ITAR " + strings.Repeat("Ⱥ", 1<<18)
	findings, err = p.ScreenPromptChecked(smaller)
	require.NoError(t, err)
	require.Equal(t, []defense.ScreeningError{{Type: "itar_controlled", Message: `potential ITAR-controlled term detected: "itar"`, Code: 403}}, findings)
	checkTransform(t, p.Transform, verticals.Request{Prompt: smaller, ModelRequested: "member"},
		verticals.Response{Prompt: smaller, Model: "member", Metadata: map[string]string{"itar_screened": "true", "flagged_terms": "1"}}, "")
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
	const file = ID + ".json"
	data := shippedDefenseAsset(t)
	require.Equal(t, shippedDigest, fmt.Sprintf("%x", sha256.Sum256(data)))
	root := tempDefenseAssets(t)
	dir := root.Name()
	t.Setenv("YABANIN_VERTICAL_ASSETS", dir)
	require.NoError(t, root.WriteFile(file, data, 0o600))
	verified := loadShipped(t)
	require.NoError(t, root.Remove(file))
	p, err := defense.Load(dir, shippedDigest)
	require.ErrorIs(t, err, profile.ErrUnavailable)
	require.Nil(t, p)
	missing := defense.New()
	checkUnavailableProfile(t, missing, profile.ErrUnavailable)
	tampered := append([]byte(nil), data...)
	tampered[len(tampered)-1] = ' '
	require.NotEqual(t, data, tampered)
	require.NoError(t, root.WriteFile(file, tampered, 0o600))
	p, err = defense.Load(dir, shippedDigest)
	require.ErrorIs(t, err, profile.ErrDigestMismatch)
	require.Nil(t, p)
	checkUnavailableProfile(t, defense.New(), profile.ErrDigestMismatch)
	wrongID := strings.Replace(string(data), `"pack_id": "defense_itar"`, `"pack_id": "other"`, 1)
	require.NotEqual(t, string(data), wrongID)
	require.NoError(t, root.WriteFile(file, []byte(wrongID), 0o600))
	p, err = defense.Load(dir, fmt.Sprintf("%x", sha256.Sum256([]byte(wrongID))))
	require.ErrorIs(t, err, profile.ErrInvalid)
	require.Nil(t, p)
	require.NoError(t, root.WriteFile(file, data, 0o600))
	checkUnavailableProfile(t, missing, profile.ErrUnavailable)
	require.True(t, loadShipped(t).HasProgram())
	checkPoolReport(t, verified, "0")
}

func TestDefenseZeroValueFailsClosed(t *testing.T) {
	require.True(t, loadShipped(t).HasProgram())
	checkUnavailableProfile(t, &defense.Pack{}, profile.ErrUnavailable)

	old := &Pack{}
	require.Equal(t, PackName, old.Name())
	require.Equal(t, Description, old.Description())
	require.Equal(t, policy.ResidencyRule{}, old.DefaultRules())
	require.True(t, old.Evaluate(t.Context(), policy.EvalContext{}, nil).Allowed)
	require.True(t, old.IsInSovereignPool("any"))
	require.Nil(t, old.ScreenPrompt("ITAR"))
	checkTransform(t, old.Transform, verticals.Request{ModelRequested: "any", Prompt: "ITAR"}, verticals.Response{Model: "any", Prompt: "ITAR"}, "")
	checkPoolReport(t, old, "0")
	require.PanicsWithError(t, "assignment to entry in nil map", func() { old.AddToSovereignPool("any") })
}

func checkUnavailableProfile(t *testing.T, p *defense.Pack, cause error) {
	t.Helper()
	require.False(t, p.HasProgram())
	require.Empty(t, p.Name())
	require.Empty(t, p.Description())
	require.Equal(t, policy.ResidencyRule{}, p.DefaultRules())
	p.SetRules(defense.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}, DataResidency: "US"})
	require.Equal(t, policy.ResidencyRule{}, p.DefaultRules())
	require.False(t, p.Evaluate(t.Context(), policy.EvalContext{ModelRegion: "US"}, nil).Allowed)
	require.False(t, p.Evaluate(t.Context(), policy.EvalContext{}, &policy.ResidencyRule{}).Allowed)
	require.False(t, p.IsInSovereignPool("any"))
	findings, err := p.ScreenPromptChecked("ITAR")
	require.ErrorIs(t, err, cause)
	require.Nil(t, findings)
	require.PanicsWithError(t, err.Error(), func() { p.ScreenPrompt("ITAR") })
	p.AddToSovereignPool("any")
	require.False(t, p.IsInSovereignPool("any"))
	p.RemoveFromSovereignPool("any")
	_, out, err := p.Transform(t.Context(), verticals.Request{ModelRequested: "any", Prompt: "ITAR"})
	require.Error(t, err)
	require.Equal(t, verticals.Response{Deny: true}, out)
	report, err := p.Report(t.Context(), "org", "", "", "saas")
	require.Error(t, err)
	require.Nil(t, report)
}
