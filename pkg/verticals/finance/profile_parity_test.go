package finance

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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

func TestFinanceProfileDefaultsParity(t *testing.T) {
	p := New()
	old := legacyNew()
	require.Equal(t, old.ID(), p.ID())
	require.Equal(t, old.Region(), p.Region())
	require.Equal(t, old.Name(), p.Name())
	require.Equal(t, old.Description(), p.Description())
	require.Equal(t, old.Name(), PackName)
	require.Equal(t, old.Description(), Description)
	require.Equal(t, old.DefaultRules(), p.DefaultRules())
	require.Equal(t, ResidencyRule(legacyDefaultRules()), DefaultRules())
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(shippedProfile(t))), p.Digest())
	custom := policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"CN"}, AllowedModelFamilies: []string{"other"}}
	p.SetRules(ResidencyRule(custom))
	old.SetRules(legacyResidencyRule(custom))
	require.Equal(t, old.DefaultRules(), p.DefaultRules())
	in := policy.EvalContext{ModelRegion: "CN", UpstreamFamily: "other"}
	require.Equal(t, policy.Decision{Allowed: true, PackID: legacyID, Region: legacyRegionName}, p.Evaluate(t.Context(), in, nil))
	require.Equal(t, old.Evaluate(t.Context(), in, nil), p.Evaluate(t.Context(), in, nil))
}

func TestFinanceApprovalRequestWireFormat(t *testing.T) {
	in := ApprovalRequest{RequestID: "r", OrgID: "o", ModelUsed: "m", Reason: "review", Status: "pending", CreatedAt: "now"}
	previous, err := json.Marshal(legacyApprovalRequest(in))
	require.NoError(t, err)
	got, err := json.Marshal(in)
	require.NoError(t, err)
	require.Equal(t, `{"request_id":"r","org_id":"o","model_used":"m","reason":"review","status":"pending","created_at":"now"}`, string(got))
	require.Equal(t, previous, got)
}

func TestFinanceProfileEvaluateParity(t *testing.T) {
	p, old := New(), legacyNew()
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

func TestFinanceProfileTransformParity(t *testing.T) {
	p, old := New(), legacyNew()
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

func TestFinanceProfileReportParity(t *testing.T) {
	p, old := New(), legacyNew()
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

func TestFinanceProfileBytePrefix(t *testing.T) {
	p, old := New(), legacyNew()
	for _, model := range []string{"abcdefg界", "abcdefg畑"} {
		in := verticals.Request{ModelRequested: model, Prompt: "KYC"}
		assertTransform(t, p, old, in, verticals.Response{Model: model, Prompt: "KYC", Metadata: approvalFlags()}, "")
	}
	assertReport(t, p, old, "", "", "", `{"vertical":"finance","org_id":"","from":"","until":"","compliance":"rbi","pending_approvals":1}`)
}

func TestFinanceProfileInstancesAreIsolated(t *testing.T) {
	p, old := New(), legacyNew()
	p.AddToAllowList("approved-model")
	old.AddToAllowList("approved-model")
	in := verticals.Request{ModelRequested: "approved-model", Prompt: "portfolio"}
	assertTransform(t, p, old, in, verticals.Response{Model: "approved-model", Prompt: "portfolio", Metadata: approvalFlags()}, "")
	other, oldOther := New(), legacyNew()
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
			p, err := Load(dir, pin)
			require.Nil(t, p)
			require.ErrorIs(t, err, tc.want)
			t.Setenv("YABANIN_VERTICAL_ASSETS", dir)
			assertUnavailable(t, New())
		})
	}
}

func TestFinanceProfilePinnedInstance(t *testing.T) {
	raw := shippedProfile(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "finance_rbi.json")
	require.NoError(t, os.WriteFile(file, raw, 0o600))
	pin := fmt.Sprintf("%x", sha256.Sum256(raw))
	p, err := Load(dir, pin)
	require.NoError(t, err)
	require.Equal(t, pin, p.Digest())
	require.NoError(t, os.Remove(file))
	p.AddToAllowList("model")
	require.False(t, p.IsModelAllowed("x"))
	old := legacyNew()
	old.AddToAllowList("model")
	assertTransform(t, p, old, verticals.Request{ModelRequested: "x"}, verticals.Response{Deny: true}, `model "x" not in finance allow-list`)
}

func TestFinanceProfileRejectedAdditionFailsClosed(t *testing.T) {
	p := New()
	model := strings.Repeat("x", 513)
	p.AddToAllowList(model)
	require.False(t, p.IsModelAllowed("x"))
	require.False(t, p.Evaluate(t.Context(), policy.EvalContext{}, &policy.ResidencyRule{}).Allowed)
	_, out, err := p.Transform(t.Context(), verticals.Request{ModelRequested: model, Prompt: "portfolio"})
	require.ErrorIs(t, err, profile.ErrLimit)
	require.Equal(t, verticals.Response{Deny: true}, out)
}

func TestFinanceProfileOversizeRequestFailsBeforePrecheck(t *testing.T) {
	p, old := New(), legacyNew()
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
	p := New()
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
	require.Equal(t, `{"vertical":"finance","org_id":"","from":"","until":"","compliance":"rbi","pending_approvals":1}`, string(report))
}

func shippedProfile(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(os.Getenv("YABANIN_VERTICAL_ASSETS"), "finance_rbi.json"))
	require.NoError(t, err)
	return raw
}

func approvalFlags() map[string]string {
	return map[string]string{"regulatory_decision": "true", "requires_approval": "true"}
}

func assertTransform(t *testing.T, p *Pack, old *legacyPack, in verticals.Request, want verticals.Response, wantErr string) {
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

func assertReport(t *testing.T, p *Pack, old *legacyPack, org, from, until, want string) {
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

func assertUnavailable(t *testing.T, p *Pack) {
	t.Helper()
	require.Empty(t, p.Digest())
	require.False(t, p.IsModelAllowed("model"))
	require.False(t, p.Evaluate(t.Context(), policy.EvalContext{}, &policy.ResidencyRule{}).Allowed)
	_, out, err := p.Transform(t.Context(), verticals.Request{Prompt: "portfolio"})
	require.Error(t, err)
	require.Equal(t, verticals.Response{Deny: true}, out)
	report, err := p.Report(t.Context(), "org", "", "", "saas")
	require.Error(t, err)
	require.Nil(t, report)
}

// The frozen implementation keeps parity expectations independent of the asset and host.
// Constants.
const (
	legacyID          = "finance_rbi"
	legacyRegionName  = policy.Region("IN")
	legacyPackName    = "Finance RBI Compliance"
	legacyDescription = "Indian financial services compliance: model allow-listing, human-in-the-loop regulatory approval for sensitive requests, and RBI audit trail generation."
)

// ResidencyRule mirrors policy.ResidencyRule.
type legacyResidencyRule struct {
	AllowedJurisdictions []policy.Region `json:"allowed_jurisdictions"`
	AllowedModelFamilies []string        `json:"allowed_model_families"`
	DataResidency        policy.Region   `json:"data_residency"`
	CrossBorderAllowed   bool            `json:"cross_border_allowed"`
	BlacklistedCountries []policy.Region `json:"blacklisted_countries"`
}

// DefaultRules returns the built-in rule set.
func legacyDefaultRules() legacyResidencyRule {
	return legacyResidencyRule{
		AllowedJurisdictions: []policy.Region{"IN", "GLOBAL"},
		AllowedModelFamilies: []string{"openai", "anthropic", "google", "sovereign_sg", "open_weights"},
		DataResidency:        "IN", // Financial data must reside in India (RBI DPDP).
		CrossBorderAllowed:   false,
		BlacklistedCountries: nil,
	}
}

// ApprovalRequest represents a human-in-the-loop approval pend.
type legacyApprovalRequest struct {
	RequestID string `json:"request_id"`
	OrgID     string `json:"org_id"`
	ModelUsed string `json:"model_used"`
	Reason    string `json:"reason"`
	Status    string `json:"status"` // "pending" | "approved" | "rejected"
	CreatedAt string `json:"created_at"`
}

// Pack is the Finance vertical pack.
type legacyPack struct {
	mu   sync.RWMutex
	rule legacyResidencyRule
	// allowList holds models explicitly approved for this org. Empty = all allowed.
	allowList map[string]bool
	// pendingApprovals tracks requests needing human sign-off.
	pendingApprovals map[string]string
}

// New creates a new Finance pack with default rules.
func legacyNew() *legacyPack {
	return &legacyPack{
		rule:             legacyDefaultRules(),
		allowList:        make(map[string]bool),
		pendingApprovals: make(map[string]string),
	}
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

// AddToAllowList adds a model to the org's approved list.
func (p *legacyPack) AddToAllowList(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.allowList[model] = true
}

// RemoveFromAllowList removes a model from the allow-list.
func (p *legacyPack) RemoveFromAllowList(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.allowList, model)
}

// IsModelAllowed checks if a model is in the org's allow-list.
func (p *legacyPack) IsModelAllowed(model string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.allowList) == 0 {
		return true // empty allow-list = all allowed (nil maps have len 0)
	}
	_, exists := p.allowList[model]
	return exists
}

// Evaluate implements policy.Pack.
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

	if len(rule.AllowedJurisdictions) > 0 && !policy.RegionIn(in.ModelRegion, rule.AllowedJurisdictions) {
		violations = append(violations, fmt.Sprintf("model region %q not in allowed jurisdictions", in.ModelRegion))
	}

	if len(rule.AllowedModelFamilies) > 0 && !policy.FamilyIn(in.UpstreamFamily, rule.AllowedModelFamilies) {
		violations = append(violations, fmt.Sprintf("model family %q not in allowed families", in.UpstreamFamily))
	}

	// Check allow-list.
	p.mu.RLock()
	if len(p.allowList) > 0 && !p.allowList[in.ModelRequested] {
		violations = append(violations, fmt.Sprintf("model %q not in RBI allow-list", in.ModelRequested))
	}
	p.mu.RUnlock()

	return policy.Decision{
		Allowed:    len(violations) == 0,
		Region:     legacyRegionName,
		PackID:     legacyID,
		Reason:     "",
		Violations: violations,
	}
}

// Transform implements verticals.Vertical — checks model allow-list and injects
// regulatory_decision flag for human-in-the-loop approval.
func (p *legacyPack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	if !p.IsModelAllowed(in.ModelRequested) {
		return ctx, verticals.Response{
			Deny:     true,
			Model:    "",
			Prompt:   "",
			Metadata: nil,
		}, fmt.Errorf("model %q not in finance allow-list", in.ModelRequested)
	}

	if in.Metadata == nil {
		in.Metadata = make(map[string]string)
	}

	// Flag sensitive requests for human-in-the-loop.
	// In production this would check org config for regulatory_decision=true.
	if isSensitive(in.Prompt, in.SystemPrompt) {
		in.Metadata["regulatory_decision"] = "true"
		in.Metadata["requires_approval"] = "true"
		p.mu.Lock()
		reqID := fmt.Sprintf("req-%s", in.ModelRequested[:min(8, len(in.ModelRequested))])
		p.pendingApprovals[reqID] = "pending"
		p.mu.Unlock()
	}

	resp := verticals.Response{
		Model:    in.ModelRequested,
		Prompt:   in.Prompt,
		Metadata: in.Metadata,
	}
	return ctx, resp, nil
}

// isSensitive checks if a request looks like it needs regulatory approval.
func isSensitive(prompt, systemPrompt string) bool {
	lower := strings.ToLower(prompt + " " + systemPrompt)
	sensitiveWords := []string{
		"credit score", "loan approval", "risk assessment", "AML",
		"kyc", "fraud detection", "trading strategy", "portfolio",
		"margin call", "liquidity ratio", "basel",
	}
	for _, w := range sensitiveWords {
		if strings.Contains(lower, w) {
			return true
		}
	}
	return false
}

// Report implements verticals.Vertical — generates RBI audit trail.
func (p *legacyPack) Report(_ context.Context, orgID string, from, until string, mode string) ([]byte, error) {
	p.mu.RLock()
	pending := len(p.pendingApprovals)
	p.mu.RUnlock()

	return []byte(fmt.Sprintf(
		`{"vertical":"finance","org_id":"%s","from":"%s","until":"%s","compliance":"rbi","pending_approvals":%d}`,
		orgID, from, until, pending,
	)), nil
}

// Ensure Pack implements verticals.Vertical at compile time.
var _ verticals.Vertical = (*legacyPack)(nil)
