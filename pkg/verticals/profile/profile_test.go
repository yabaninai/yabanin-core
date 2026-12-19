package profile_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

const denialField = `,
    "deny":{"marker_key":"label","reason_prefix":"matched","reason_suffix":"in request","error_prefix":"blocked:"}`

const example = `{
  "schema_version":"vertical.profile.v1","pack_id":"example.local","pack_version":"2.3","region":"GLOBAL",
  "name":"Local profile","description":"Synthetic markers",
  "defaults":{
    "allowed_jurisdictions":["AA","BB"],"allowed_model_families":["provider"],
    "data_residency":"AA","cross_border_allowed":false,"blacklisted_countries":["BB"]
  },
  "transform":{
    "source":"prompt_system","markers":["Priority Flag","secondary"],
    "action":"deny","metadata":{"matched":"yes"}` + denialField + `
  },
  "report":{"vertical":"local","compliance":"demo"}
}`

func writeProfile(t *testing.T, dir, data string) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "example.local.json"), []byte(data), 0o600))
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
}

func loadExample(t *testing.T, raw string) *profile.Pack {
	t.Helper()
	dir := t.TempDir()
	p, err := profile.Load(dir, "example.local", policy.RegionGlobal, writeProfile(t, dir, raw))
	require.NoError(t, err)
	require.NotNil(t, p)
	return p
}

func TestProfileJurisdictions(t *testing.T) {
	p := loadExample(t, example)
	require.Equal(t, "example.local", p.ID())
	require.Equal(t, "2.3", p.Version())
	require.Equal(t, "Local profile", p.Name())
	require.Equal(t, "Synthetic markers", p.Description())
	require.Equal(t, policy.RegionGlobal, p.Region())
	rules := p.DefaultRules()
	rules.AllowedJurisdictions[0] = "XX"
	rules.AllowedModelFamilies[0] = "changed"
	rules.BlacklistedCountries[0] = "YY"
	require.Equal(t, policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"AA", "BB"}, AllowedModelFamilies: []string{"provider"},
		DataResidency: "AA", BlacklistedCountries: []policy.Region{"BB"},
	}, p.DefaultRules())
	in := policy.EvalContext{ModelRegion: "BB", UpstreamFamily: "other"}
	allow := policy.Decision{PackID: "example.local", Region: policy.RegionGlobal, Allowed: true}
	require.Equal(t, allow, p.Evaluate(t.Context(), in, nil))
	in.ModelRegion = "bb"
	deny := policy.Decision{PackID: "example.local", Region: policy.RegionGlobal,
		Violations: []string{`model region "bb" not in allowed jurisdictions`}}
	require.Equal(t, deny, p.Evaluate(t.Context(), in, nil))
	require.Equal(t, allow, p.Evaluate(t.Context(), in, &policy.ResidencyRule{}))
	override := &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"bb"}}
	require.Equal(t, allow, p.Evaluate(t.Context(), in, override))
	require.Equal(t, deny, p.Evaluate(t.Context(), in, nil))
}

func TestProfileFirstDeclaredMarker(t *testing.T) {
	p := loadExample(t, example)
	ctx := t.Context()
	in := verticals.Request{ModelRequested: "model", Prompt: "secondary priority", SystemPrompt: "FLAGSHIP",
		Metadata: map[string]string{"matched": "old", "other": "keep"}}
	got, resp, err := p.Transform(ctx, in)
	require.Same(t, ctx, got)
	require.EqualError(t, err, "blocked: Priority Flag")
	require.Equal(t, verticals.Response{
		Deny: true, DenyReason: `matched "Priority Flag" in request`,
		Metadata: map[string]string{"matched": "yes", "label": "Priority Flag", "other": "keep"},
	}, resp)
	require.Equal(t, resp.Metadata, in.Metadata)
	in.Metadata["matched"] = "changed"
	_, second, err := p.Transform(ctx, verticals.Request{SystemPrompt: "seCondary"})
	require.EqualError(t, err, "blocked: secondary")
	require.Equal(t, map[string]string{"matched": "yes", "label": "secondary"}, second.Metadata)
}

func TestProfileAnnotationSnapshot(t *testing.T) {
	dir := t.TempDir()
	raw := strings.NewReplacer(
		"prompt_system", "prompt",
		`"action":"deny"`, `"action":"annotate"`,
		denialField, "",
	).Replace(example)
	pin := writeProfile(t, dir, raw)
	p, err := profile.Load(dir, "example.local", policy.RegionGlobal, pin)
	require.NoError(t, err)
	updated := writeProfile(t, dir, strings.Replace(raw, "secondary", "updated", 1))
	stale, err := profile.Load(dir, "example.local", policy.RegionGlobal, pin)
	require.ErrorIs(t, err, profile.ErrDigestMismatch)
	require.Nil(t, stale)
	newer, err := profile.Load(dir, "example.local", policy.RegionGlobal, updated)
	require.NoError(t, err)
	in := verticals.Request{ModelRequested: "model", Prompt: "preSECONDARY", SystemPrompt: "updated"}
	_, oldResponse, err := p.Transform(t.Context(), in)
	require.NoError(t, err)
	require.Equal(t, verticals.Response{Model: "model", Prompt: "preSECONDARY", Metadata: map[string]string{"matched": "yes"}}, oldResponse)
	_, newResponse, err := newer.Transform(t.Context(), in)
	require.NoError(t, err)
	require.Equal(t, verticals.Response{Model: "model", Prompt: "preSECONDARY"}, newResponse)
}

func TestProfileExport(t *testing.T) {
	p := loadExample(t, example)
	report, err := p.Report(t.Context(), "org", "first", "last", "saas")
	require.NoError(t, err)
	if got, want := string(report), `{"vertical":"local","org_id":"org","from":"first","until":"last","compliance":"demo"}`; got != want {
		t.Fatalf("report bytes = %q, want %q", got, want)
	}
	report, err = p.Report(t.Context(), `a","x":"y`, "x\ny", `q\r`, "onprem")
	require.NoError(t, err)
	require.JSONEq(t, `{"vertical":"local","org_id":"a\",\"x\":\"y","from":"x\ny","until":"q\\r","compliance":"demo"}`, string(report))
}

func TestProfileUnavailable(t *testing.T) {
	for _, p := range []*profile.Pack{nil, {}} {
		require.False(t, p.Evaluate(t.Context(), policy.EvalContext{}, nil).Allowed)
		_, response, err := p.Transform(t.Context(), verticals.Request{})
		require.Error(t, err)
		require.True(t, response.Deny)
		report, err := p.Report(t.Context(), "org", "", "", "")
		require.Error(t, err)
		require.Nil(t, report)
	}
}
