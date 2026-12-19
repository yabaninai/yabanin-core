package finance_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/finance"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// Do not edit the byte-frozen legacy_oracle_test.go; only its package clause
// differs from pkg/verticals/finance/pack.go at 8a0e096b816bc768577ba0a31f5030e5a28e45ed.
func TestFinanceLegacyOracleBytes(t *testing.T) {
	const baseSHA256 = "0afcc7cbca91dbe2a0e7b7c3ed2ad23b352866a95e1750b2d9f32cb61d632292"
	const fixtureClause = "\npackage finance_test\n"
	raw, err := os.ReadFile("legacy_oracle_test.go")
	require.NoError(t, err)
	require.Equal(t, 1, bytes.Count(raw, []byte(fixtureClause)), "oracle package clause changed")
	base := bytes.Replace(raw, []byte(fixtureClause), []byte("\npackage finance\n"), 1)
	require.Equal(t, baseSHA256, fmt.Sprintf("%x", sha256.Sum256(base)))
}

func TestFinanceProfileDefaultsParity(t *testing.T) {
	p, old := finance.New(), New()
	require.Equal(t, old.ID(), p.ID())
	require.Equal(t, old.Region(), p.Region())
	require.Equal(t, old.Name(), p.Name())
	require.Equal(t, old.Description(), p.Description())
	require.Equal(t, finance.PackName, old.Name())
	require.Equal(t, finance.Description, old.Description())
	require.Equal(t, old.DefaultRules(), p.DefaultRules())
	require.Equal(t, finance.ResidencyRule(DefaultRules()), finance.DefaultRules())
	custom := policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"CN"}, AllowedModelFamilies: []string{"other"}}
	p.SetRules(finance.ResidencyRule(custom))
	old.SetRules(ResidencyRule(custom))
	require.Equal(t, old.DefaultRules(), p.DefaultRules())
	in := policy.EvalContext{ModelRegion: "CN", UpstreamFamily: "other"}
	require.Equal(t, policy.Decision{Allowed: true, PackID: ID, Region: RegionName}, p.Evaluate(t.Context(), in, nil))
	require.Equal(t, old.Evaluate(t.Context(), in, nil), p.Evaluate(t.Context(), in, nil))
}

func TestFinanceDoesNotExposeGatewayAssignmentDigest(t *testing.T) {
	_, exposed := any(finance.New()).(interface{ Digest() string })
	require.False(t, exposed)
}

func TestFinanceApprovalRequestWireFormat(t *testing.T) {
	in := finance.ApprovalRequest{RequestID: "r", OrgID: "o", ModelUsed: "m", Reason: "review", Status: "pending", CreatedAt: "now"}
	previous, err := json.Marshal(ApprovalRequest(in))
	require.NoError(t, err)
	got, err := json.Marshal(in)
	require.NoError(t, err)
	const want = `{"request_id":"r","org_id":"o","model_used":"m","reason":"review","status":"pending","created_at":"now"}`
	if string(got) != want {
		t.Fatalf("approval request = %q, want %q", got, want)
	}
	require.Equal(t, previous, got)
}

func TestFinanceProfileEvaluateParity(t *testing.T) {
	p, old := finance.New(), New()
	p.AddToAllowList("approved-model")
	old.AddToAllowList("approved-model")
	bad := policy.EvalContext{ModelRegion: "CN", UpstreamFamily: "other", ModelRequested: "x"}
	ok := policy.EvalContext{ModelRegion: "IN", UpstreamFamily: "openai", ModelRequested: "approved-model"}
	for _, tc := range []struct {
		name       string
		in         policy.EvalContext
		override   *policy.ResidencyRule
		violations []string
	}{
		{"ordered violations", bad, nil, []string{`model region "CN" not in allowed jurisdictions`, `model family "other" not in allowed families`, `model "x" not in RBI allow-list`}},
		{"empty override", bad, &policy.ResidencyRule{}, []string{`model "x" not in RBI allow-list`}},
		{"blacklist ignored", ok, &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"IN"}, AllowedModelFamilies: []string{"openai"}, BlacklistedCountries: []policy.Region{"IN"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := policy.Decision{Allowed: len(tc.violations) == 0, Region: "IN", PackID: "finance_rbi", Violations: tc.violations}
			require.Equal(t, want, old.Evaluate(t.Context(), tc.in, tc.override))
			require.Equal(t, want, p.Evaluate(t.Context(), tc.in, tc.override))
		})
	}
}

func TestFinanceProfileRuleOverrideSequence(t *testing.T) {
	p, old := finance.New(), New()
	stored := policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"custom"},
		DataResidency: "US", CrossBorderAllowed: false, BlacklistedCountries: []policy.Region{"IN"},
	}
	p.SetRules(finance.ResidencyRule(stored))
	old.SetRules(ResidencyRule(stored))
	conflict := &policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"IN"}, AllowedModelFamilies: []string{"openai"},
		DataResidency: "IN", CrossBorderAllowed: true, BlacklistedCountries: []policy.Region{"US"},
	}
	in := policy.EvalContext{ModelRegion: "IN", UpstreamFamily: "openai", ModelRequested: "approved-model"}
	for _, tc := range []struct {
		name       string
		override   *policy.ResidencyRule
		violations []string
	}{
		{"full conflicting override", conflict, nil},
		{"empty override", &policy.ResidencyRule{}, nil},
		{"nil override restores stored rule", nil, []string{`model region "IN" not in allowed jurisdictions`, `model family "openai" not in allowed families`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := policy.Decision{Allowed: len(tc.violations) == 0, PackID: ID, Region: RegionName, Violations: tc.violations}
			require.Equal(t, want, old.Evaluate(t.Context(), in, tc.override))
			require.Equal(t, want, p.Evaluate(t.Context(), in, tc.override))
			require.Equal(t, stored, p.DefaultRules())
		})
	}
}

func TestFinanceProfileTransformParity(t *testing.T) {
	p, old := finance.New(), New()
	for _, add := range []func(string){p.AddToAllowList, old.AddToAllowList} {
		add("approved-model")
		add("approved-model")
	}
	p.RemoveFromAllowList("missing")
	old.RemoveFromAllowList("missing")
	require.False(t, p.IsModelAllowed("Approved-model"))
	require.Equal(t, old.IsModelAllowed("approved-model"), p.IsModelAllowed("approved-model"))

	blocked := verticals.Request{OrgID: "org-a", ModelRequested: "x", Prompt: "credit score", Metadata: map[string]string{"keep": "yes"}}
	assertTransform(t, p, old, blocked, verticals.Response{Deny: true}, `model "x" not in finance allow-list`)
	require.Equal(t, map[string]string{"keep": "yes"}, blocked.Metadata)
	assertReport(t, p, old, "org-a", "", "", `{"vertical":"finance","org_id":"org-a","from":"","until":"","compliance":"rbi","pending_approvals":0}`)

	clean := verticals.Request{OrgID: "org-b", ModelRequested: "approved-model", Prompt: "AML"}
	assertTransform(t, p, old, clean, verticals.Response{Model: "approved-model", Prompt: "AML", Metadata: map[string]string{}}, "")
	assertReport(t, p, old, "org-b", "", "", `{"vertical":"finance","org_id":"org-b","from":"","until":"","compliance":"rbi","pending_approvals":0}`)

	sensitive := verticals.Request{OrgID: "org-b", ModelRequested: "approved-model", Prompt: "CREDIT", SystemPrompt: "SCORE"}
	assertTransform(t, p, old, sensitive, verticals.Response{Model: "approved-model", Prompt: "CREDIT", Metadata: approvalFlags()}, "")
	assertReport(t, p, old, "org-b", "", "", `{"vertical":"finance","org_id":"org-b","from":"","until":"","compliance":"rbi","pending_approvals":1}`)

	p.RemoveFromAllowList("approved-model")
	old.RemoveFromAllowList("approved-model")
	require.True(t, p.IsModelAllowed("x"))
	assertTransform(t, p, old, blocked, verticals.Response{Model: "x", Prompt: "credit score", Metadata: map[string]string{
		"keep": "yes", "regulatory_decision": "true", "requires_approval": "true",
	}}, "")
}

func TestFinanceProfileMetadataIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		initial      map[string]string
		want         map[string]string
	}{
		{"clean empty", "hello", map[string]string{}, map[string]string{}},
		{"clean populated", "hello", map[string]string{"keep": "yes"}, map[string]string{"keep": "yes"}},
		{"sensitive empty", "portfolio", map[string]string{}, approvalFlags()},
		{"sensitive populated", "portfolio", map[string]string{"keep": "yes", "requires_approval": "false"},
			map[string]string{"keep": "yes", "requires_approval": "true", "regulatory_decision": "true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, pack := range []verticals.Vertical{New(), finance.New()} {
				input := verticals.Request{ModelRequested: "model", Prompt: tc.prompt, Metadata: maps.Clone(tc.initial)}
				_, got, err := pack.Transform(t.Context(), input)
				require.NoError(t, err, "%T", pack)
				require.Equal(t, verticals.Response{Model: "model", Prompt: tc.prompt, Metadata: tc.want}, got, "%T", pack)
				require.Equal(t, tc.want, input.Metadata, "%T", pack)
				got.Metadata["callerSees"] = "mutation"
				require.Equal(t, "mutation", input.Metadata["callerSees"], "%T", pack)
			}
		})
	}
}

func TestFinanceProfileReportParity(t *testing.T) {
	p, old := finance.New(), New()
	for i, model := range []string{"abcdefgh-one", "abcdefgh-two", "ijklmnop-three"} {
		in := verticals.Request{OrgID: []string{"org-a", "org-b", "org-a"}[i], ModelRequested: model, Prompt: "portfolio"}
		assertTransform(t, p, old, in, verticals.Response{Model: model, Prompt: "portfolio", Metadata: approvalFlags()}, "")
		if i < 2 {
			assertReport(t, p, old, "org-a", "", "", `{"vertical":"finance","org_id":"org-a","from":"","until":"","compliance":"rbi","pending_approvals":1}`)
		}
	}
	assertReport(t, p, old, "org-a", "2024-01-01", "2024-12-31", `{"vertical":"finance","org_id":"org-a","from":"2024-01-01","until":"2024-12-31","compliance":"rbi","pending_approvals":2}`)
	assertReport(t, p, old, "org-b", `q"`, "line\nend", "{\"vertical\":\"finance\",\"org_id\":\"org-b\",\"from\":\"q\"\",\"until\":\"line\nend\",\"compliance\":\"rbi\",\"pending_approvals\":2}")
}

func TestFinanceProfileReportRequiresBothAggregateOptIns(t *testing.T) {
	dir := os.Getenv("YABANIN_VERTICAL_ASSETS")
	raw := shippedProfile(t)
	loaded, err := profile.Load(dir, finance.ID, finance.RegionName, fmt.Sprintf("%x", sha256.Sum256(raw)))
	require.NoError(t, err)
	report, err := loaded.Report(t.Context(), "org-a", "", "", "saas")
	require.ErrorIs(t, err, profile.ErrScope)
	require.Nil(t, report)

	withoutDeclaration := bytes.Replace(raw, []byte(`, "aggregate": true`), nil, 1)
	require.NotEqual(t, raw, withoutDeclaration)
	dir = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, finance.ID+".json"), withoutDeclaration, 0o600))
	p, err := finance.Load(dir, fmt.Sprintf("%x", sha256.Sum256(withoutDeclaration)))
	require.NoError(t, err)
	report, err = p.Report(t.Context(), "org-a", "", "", "saas")
	require.ErrorIs(t, err, profile.ErrScope)
	require.Nil(t, report)
}

func TestFinanceProfileRequiresProgramAdmission(t *testing.T) {
	raw := shippedProfile(t)
	pin := fmt.Sprintf("%x", sha256.Sum256(raw))
	dir := os.Getenv("YABANIN_VERTICAL_ASSETS")
	_, err := finance.Load(dir, pin)
	require.NoError(t, err)
	legacy, err := profile.LoadLegacy(dir, finance.ID, finance.RegionName, pin)
	require.ErrorIs(t, err, profile.ErrInvalid)
	require.Nil(t, legacy)
}

func TestFinanceProfileBytePrefix(t *testing.T) {
	p, old := finance.New(), New()
	for _, model := range []string{"abcdefg界", "abcdefg畑"} {
		in := verticals.Request{ModelRequested: model, Prompt: "KYC"}
		assertTransform(t, p, old, in, verticals.Response{Model: model, Prompt: "KYC", Metadata: approvalFlags()}, "")
	}
	assertReport(t, p, old, "", "", "", `{"vertical":"finance","org_id":"","from":"","until":"","compliance":"rbi","pending_approvals":1}`)
}

func TestFinanceProfileInstancesAreIsolated(t *testing.T) {
	p, old := finance.New(), New()
	p.AddToAllowList("approved-model")
	old.AddToAllowList("approved-model")
	in := verticals.Request{ModelRequested: "approved-model", Prompt: "portfolio"}
	assertTransform(t, p, old, in, verticals.Response{Model: "approved-model", Prompt: "portfolio", Metadata: approvalFlags()}, "")
	other, oldOther := finance.New(), New()
	require.True(t, other.IsModelAllowed("x"))
	require.False(t, p.IsModelAllowed("x"))
	assertReport(t, other, oldOther, "org-a", "", "", `{"vertical":"finance","org_id":"org-a","from":"","until":"","compliance":"rbi","pending_approvals":0}`)
}

func TestFinanceProfileRejectsBadAssets(t *testing.T) {
	raw := string(shippedProfile(t))
	for _, tc := range []struct {
		name, contents string
		repin          bool
		want           error
	}{
		{"removed", "", false, profile.ErrUnavailable},
		{"tampered", strings.Replace(raw, "portfolio", "Portfolio", 1), false, profile.ErrDigestMismatch},
		{"wrong identity", strings.Replace(raw, `"pack_id": "finance_rbi"`, `"pack_id": "wrong_id"`, 1), true, profile.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			pin := fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
			if tc.contents != "" {
				require.NotEqual(t, raw, tc.contents)
				require.NoError(t, os.WriteFile(filepath.Join(dir, "finance_rbi.json"), []byte(tc.contents), 0o600))
			}
			if tc.repin {
				pin = fmt.Sprintf("%x", sha256.Sum256([]byte(tc.contents)))
			}
			p, err := finance.Load(dir, pin)
			require.Nil(t, p)
			require.ErrorIs(t, err, tc.want)
			t.Setenv("YABANIN_VERTICAL_ASSETS", dir)
			assertUnavailable(t, finance.New())
		})
	}
}

func TestFinanceProfilePinnedInstance(t *testing.T) {
	raw := shippedProfile(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "finance_rbi.json")
	require.NoError(t, os.WriteFile(file, raw, 0o600))
	p, err := finance.Load(dir, fmt.Sprintf("%x", sha256.Sum256(raw)))
	require.NoError(t, err)
	require.NoError(t, os.Remove(file))
	p.AddToAllowList("model")
	require.False(t, p.IsModelAllowed("x"))
	old := New()
	old.AddToAllowList("model")
	assertTransform(t, p, old, verticals.Request{ModelRequested: "x"}, verticals.Response{Deny: true}, `model "x" not in finance allow-list`)
}

func TestFinanceProfileRejectedAdditionFailsClosed(t *testing.T) {
	p := finance.New()
	model := strings.Repeat("x", 513)
	p.AddToAllowList(model)
	require.False(t, p.IsModelAllowed("x"))
	require.False(t, p.Evaluate(t.Context(), policy.EvalContext{}, &policy.ResidencyRule{}).Allowed)
	_, out, err := p.Transform(t.Context(), verticals.Request{ModelRequested: model, Prompt: "portfolio"})
	require.ErrorIs(t, err, profile.ErrLimit)
	require.Equal(t, verticals.Response{Deny: true}, out)
}

func TestFinanceProfileOversizeRequestFailsBeforePrecheck(t *testing.T) {
	p, old := finance.New(), New()
	p.AddToAllowList("approved-model")
	old.AddToAllowList("approved-model")
	in := verticals.Request{ModelRequested: "x", Prompt: "portfolio " + strings.Repeat("x", 1<<20), Metadata: map[string]string{"keep": "yes"}}
	_, out, err := old.Transform(t.Context(), in)
	require.EqualError(t, err, `model "x" not in finance allow-list`)
	require.Equal(t, verticals.Response{Deny: true}, out)
	_, out, err = p.Transform(t.Context(), in)
	require.ErrorIs(t, err, profile.ErrLimit)
	require.Equal(t, verticals.Response{Deny: true}, out)
	require.Equal(t, map[string]string{"keep": "yes"}, in.Metadata)
	assertReport(t, p, old, "", "", "", `{"vertical":"finance","org_id":"","from":"","until":"","compliance":"rbi","pending_approvals":0}`)
}

func TestFinanceProfileConcurrentMembershipAndTransforms(t *testing.T) {
	p := finance.New()
	p.AddToAllowList("approved-model")
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for range cap(errs) {
		wg.Go(func() {
			p.AddToAllowList("approved-model")
			p.RemoveFromAllowList("missing")
			_, _, err := p.Transform(t.Context(), verticals.Request{ModelRequested: "approved-model", Prompt: "portfolio"})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	report, err := p.Report(t.Context(), "", "", "", "")
	require.NoError(t, err)
	const want = `{"vertical":"finance","org_id":"","from":"","until":"","compliance":"rbi","pending_approvals":1}`
	if got := string(report); got != want {
		t.Fatalf("report = %q, want %q", got, want)
	}
}

func shippedProfile(t *testing.T) []byte {
	t.Helper()
	raw, err := fs.ReadFile(os.DirFS(os.Getenv("YABANIN_VERTICAL_ASSETS")), finance.ID+".json")
	require.NoError(t, err)
	return raw
}

func approvalFlags() map[string]string {
	return map[string]string{"regulatory_decision": "true", "requires_approval": "true"}
}

func assertTransform(t *testing.T, p *finance.Pack, old *Pack, in verticals.Request, want verticals.Response, wantErr string) {
	t.Helper()
	ctx := t.Context()
	oldIn := in
	oldIn.Metadata = maps.Clone(in.Metadata)
	oldCtx, oldOut, oldErr := old.Transform(ctx, oldIn)
	gotCtx, got, err := p.Transform(ctx, in)
	require.Same(t, ctx, oldCtx)
	require.Same(t, ctx, gotCtx)
	require.Equal(t, want, oldOut)
	require.Equal(t, want, got)
	require.Equal(t, oldIn.Metadata, in.Metadata)
	if wantErr == "" {
		require.NoError(t, oldErr)
		require.NoError(t, err)
		return
	}
	require.EqualError(t, oldErr, wantErr)
	require.EqualError(t, err, wantErr)
}

func assertReport(t *testing.T, p *finance.Pack, old *Pack, org, from, until, want string) {
	t.Helper()
	for _, mode := range []string{"saas", "onprem"} {
		previous, err := old.Report(t.Context(), org, from, until, mode)
		require.NoError(t, err)
		got, err := p.Report(t.Context(), org, from, until, mode)
		require.NoError(t, err)
		require.Equal(t, want, string(previous))
		require.Equal(t, want, string(got))
	}
}
