package health_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/health"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

const assetDigest = "e0b116eb081d09aeebd162dff0c22849d20d2cfae565bc4eab5a4c517697e3dd"

func candidate(t *testing.T) string {
	t.Helper()
	dir, ok := os.LookupEnv("YABANIN_VERTICAL_ASSETS")
	if !ok {
		dir = "../../../packs/verticals"
	}
	dir, err := filepath.Abs(dir)
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(dir, ID+".json"))
	require.NoError(t, err)
	require.Equal(t, assetDigest, digest(string(data)))
	return string(data)
}

func digest(raw string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) }

func writeCandidate(t *testing.T, dir, raw string) string {
	t.Helper()
	path := filepath.Join(dir, ID+".json")
	require.NoError(t, os.WriteFile(path, []byte(raw), 0600))
	return path
}

func TestHealthcareCandidateAdmission(t *testing.T) {
	raw := candidate(t)
	dir := t.TempDir()
	path := writeCandidate(t, dir, raw)
	pack, err := profile.Load(dir, ID, RegionName, assetDigest)
	require.Nil(t, pack)
	require.ErrorIs(t, err, profile.ErrInvalid)
	require.ErrorContains(t, err, "potentially overlapping mandatory rewrites")

	t.Run("tampered", func(t *testing.T) {
		writeCandidate(t, dir, strings.Replace(raw, `"pack_version": "1"`, `"pack_version": "2"`, 1))
		pack, err := profile.Load(dir, ID, RegionName, assetDigest)
		require.Nil(t, pack)
		require.ErrorIs(t, err, profile.ErrDigestMismatch)
	})
	t.Run("wrong identity with matching pin", func(t *testing.T) {
		changed := strings.Replace(raw, `"healthcare_phi"`, `"other_phi"`, 1)
		writeCandidate(t, dir, changed)
		pack, err := profile.Load(dir, ID, RegionName, digest(changed))
		require.Nil(t, pack)
		require.Equal(t, profile.ErrInvalid, err)
	})
	t.Run("removed", func(t *testing.T) {
		require.NoError(t, os.Remove(path))
		pack, err := profile.Load(dir, ID, RegionName, assetDigest)
		require.Nil(t, pack)
		require.ErrorIs(t, err, profile.ErrUnavailable)
	})
}

// Only the test copy is advisory so its independent operators can be exercised.
func loadAdvisory(t *testing.T, raw string) *profile.Pack {
	t.Helper()
	advisory := strings.Replace(raw, `"effect": "mandatory"`, `"effect": "advisory"`, 1)
	require.NotEqual(t, raw, advisory)
	dir := t.TempDir()
	writeCandidate(t, dir, advisory)
	pack, err := profile.Load(dir, ID, RegionName, digest(advisory))
	require.NoError(t, err)
	return pack
}

func TestHealthcarePolicyParity(t *testing.T) {
	oracle, pack, asset := New(), health.New(), loadAdvisory(t, candidate(t))
	for _, actual := range []policy.Pack{pack, asset} {
		require.Equal(t, oracle.ID(), actual.ID())
		require.Equal(t, oracle.Region(), actual.Region())
		require.Equal(t, oracle.DefaultRules(), actual.DefaultRules())
	}
	require.Equal(t, DefaultRules(), legacyResidencyRule(health.DefaultRules()))
	require.Equal(t, oracle.Name(), pack.Name())
	require.Equal(t, oracle.Description(), pack.Description())
	require.Equal(t, oracle.Name(), asset.Name())
	require.Equal(t, oracle.Description(), asset.Description())

	cn := &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"CN"}, BlacklistedCountries: []policy.Region{"CN"}}
	for _, tc := range []struct {
		name       string
		region     policy.Region
		override   *policy.ResidencyRule
		violations []string
	}{
		{"US", "US", nil, nil},
		{"GLOBAL", "GLOBAL", nil, nil},
		{"unknown with defaults", "", nil, []string{`model region "" not in allowed jurisdictions`}},
		{"unknown with no jurisdiction check", "", &policy.ResidencyRule{}, nil},
		{"CN", "CN", nil, []string{`model region "CN" not in allowed jurisdictions`}},
		{"CN override ignores blacklist", "CN", cn, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := policy.EvalContext{ModelRegion: tc.region, UpstreamFamily: "unknown", ModelRequested: "gpt-4o"}
			want := policy.Decision{Allowed: tc.violations == nil, Region: RegionName, PackID: ID, Violations: tc.violations}
			fromOracle := oracle.Evaluate(t.Context(), in, tc.override)
			require.Equal(t, want, fromOracle)
			require.Equal(t, fromOracle, pack.Evaluate(t.Context(), in, tc.override))
			require.Equal(t, fromOracle, asset.Evaluate(t.Context(), in, tc.override))
		})
	}
}

func TestHealthcareRulesStayInstanceLocal(t *testing.T) {
	first, second := health.New(), health.New()
	oracle := New()
	rules := legacyResidencyRule{AllowedJurisdictions: []policy.Region{"CN"}}
	oracle.SetRules(rules)
	first.SetRules(health.ResidencyRule(rules))
	in := policy.EvalContext{ModelRegion: "CN"}
	want := oracle.Evaluate(t.Context(), in, nil)
	require.True(t, want.Allowed)
	require.Equal(t, want, first.Evaluate(t.Context(), in, nil))
	require.False(t, second.Evaluate(t.Context(), in, nil).Allowed)
	require.Equal(t, policy.ResidencyRule(DefaultRules()), second.DefaultRules())
}

type promptCase struct {
	name, prompt, system, rewritten string
	findings                        []legacyPHIError
	metadata, wantMetadata          map[string]string
}

func promptCases() []promptCase {
	return []promptCase{
		{
			name: "repeated SSN", prompt: "000-00-0000, 000-00-0000", rewritten: "[REDACTED:ssn], [REDACTED:ssn]",
			findings:     []legacyPHIError{{"ssn", true, "00***"}, {"ssn", true, "00***"}},
			wantMetadata: map[string]string{"phi_detected": "2", "phi_types": "ssn", "prompt_redacted": "true"},
		},
		{
			name: "email shadows diagnosis", prompt: "medical Alice@example.test", rewritten: "medical [REDACTED:email]",
			findings:     []legacyPHIError{{"email", true, "Al***"}, {"diagnosis", true, "me***"}},
			wantMetadata: map[string]string{"phi_detected": "2", "phi_types": "email,diagnosis", "prompt_redacted": "true"},
		},
		{
			name: "medication consumes spaces", prompt: "x aspirin y", rewritten: "x[REDACTED:medication]y",
			findings:     []legacyPHIError{{"medication", true, " a***"}},
			wantMetadata: map[string]string{"phi_detected": "1", "phi_types": "medication", "prompt_redacted": "true"},
		},
		{
			name: "medication alone", prompt: "aspirin", rewritten: "aspirin",
		},
		{
			name: "system ignored", prompt: "clean", system: "000-00-0000", rewritten: "clean",
		},
		{
			name: "no match preserves metadata", prompt: "clean", rewritten: "clean",
			metadata:     map[string]string{"phi_detected": "old count", "phi_types": "old type", "prompt_redacted": "old flag"},
			wantMetadata: map[string]string{"phi_detected": "old count", "phi_types": "old type", "prompt_redacted": "old flag"},
		},
		{
			name: "pattern and span order", prompt: "212.555.0199, Zoe@example.test, Ada@example.test, 000-00-0000",
			rewritten:    "[REDACTED:phone], [REDACTED:email], [REDACTED:email], [REDACTED:ssn]",
			findings:     []legacyPHIError{{"ssn", true, "00***"}, {"email", true, "Zo***"}, {"email", true, "Ad***"}, {"phone", true, "21***"}},
			metadata:     map[string]string{"phi_detected": "stale", "keep": "yes"},
			wantMetadata: map[string]string{"phi_detected": "4", "phi_types": "ssn,email,phone", "prompt_redacted": "true", "keep": "yes"},
		},
		{
			name: "case sensitive keywords", prompt: "Medical Alice; x ASPIRIN y", rewritten: "Medical Alice; x ASPIRIN y",
		},
		{
			name: "legacy email pipe", prompt: "aa@example.t|st", rewritten: "[REDACTED:email]",
			findings:     []legacyPHIError{{"email", true, "aa***"}},
			wantMetadata: map[string]string{"phi_detected": "1", "phi_types": "email", "prompt_redacted": "true"},
		},
		{
			name: "greedy diagnosis", prompt: "medical Alice met Bob yesterday", rewritten: "[REDACTED:diagnosis] yesterday",
			findings:     []legacyPHIError{{"diagnosis", true, "me***"}},
			wantMetadata: map[string]string{"phi_detected": "1", "phi_types": "diagnosis", "prompt_redacted": "true"},
		},
	}
}

func (tc promptCase) request() verticals.Request {
	return verticals.Request{Prompt: tc.prompt, SystemPrompt: tc.system, ModelRequested: "gpt-4o", Metadata: maps.Clone(tc.metadata)}
}

func TestHealthcareLegacyPromptParity(t *testing.T) {
	oracle, pack := New(), health.New()
	for _, tc := range promptCases() {
		t.Run(tc.name, func(t *testing.T) {
			want := oracle.DetectPHI(tc.prompt)
			require.Equal(t, tc.findings, want)
			require.Equal(t, want, legacyFindings(pack.DetectPHI(tc.prompt)))
			text, findings := oracle.RedactPHI(tc.prompt)
			require.Equal(t, tc.rewritten, text)
			require.Equal(t, want, findings)
			text, got := pack.RedactPHI(tc.prompt)
			require.Equal(t, tc.rewritten, text)
			require.Equal(t, want, legacyFindings(got))
			checkLegacyTransform(t, tc, oracle, pack)
		})
	}
}

func legacyFindings(findings []health.PHIError) []legacyPHIError {
	if findings == nil {
		return nil
	}
	out := make([]legacyPHIError, len(findings))
	for i, f := range findings {
		out[i] = legacyPHIError(f)
	}
	return out
}

func checkLegacyTransform(t *testing.T, tc promptCase, oracle *legacyPack, pack *health.Pack) {
	t.Helper()
	ctx := t.Context()
	_, want, err := oracle.Transform(ctx, tc.request())
	require.NoError(t, err)
	assertResponse(t, want, tc.rewritten, tc.wantMetadata)
	in := tc.request()
	gotCtx, got, err := pack.Transform(ctx, in)
	require.NoError(t, err)
	require.Same(t, ctx, gotCtx)
	assertResponse(t, got, want.Prompt, want.Metadata)
	if in.Metadata != nil {
		got.Metadata["shared"] = "yes"
		require.Equal(t, "yes", in.Metadata["shared"])
	}
}

func assertResponse(t *testing.T, got verticals.Response, prompt string, metadata map[string]string) {
	t.Helper()
	want := verticals.Response{Prompt: prompt, Model: "gpt-4o", Metadata: maps.Clone(metadata)}
	if want.Metadata["phi_types"] != "" {
		require.ElementsMatch(t, strings.Split(want.Metadata["phi_types"], ","), strings.Split(got.Metadata["phi_types"], ","))
		want.Metadata["phi_types"] = got.Metadata["phi_types"]
	}
	require.Equal(t, want, got)
}

func TestHealthcareCandidateOperators(t *testing.T) {
	pack := loadAdvisory(t, candidate(t))
	program, err := pack.Program()
	require.NoError(t, err)
	for _, tc := range promptCases() {
		t.Run(tc.name, func(t *testing.T) {
			var want []profile.Finding
			for _, f := range tc.findings {
				want = append(want, profile.Finding{Type: f.Type, Hint: f.OriginalHint})
			}
			got, err := program.Findings("phi", tc.request())
			require.NoError(t, err)
			require.Equal(t, want, got)
			text, got, err := program.Redact("phi", tc.prompt)
			require.NoError(t, err)
			require.Equal(t, tc.rewritten, text)
			require.Equal(t, want, got)
			checkAdvisoryTransform(t, tc, pack)
		})
	}
}

func checkAdvisoryTransform(t *testing.T, tc promptCase, pack *profile.Pack) {
	t.Helper()
	wantMetadata := map[string]string{"redaction_effect": "advisory"}
	maps.Copy(wantMetadata, tc.wantMetadata)
	_, out, err := pack.Transform(t.Context(), tc.request())
	require.NoError(t, err)
	assertResponse(t, out, tc.prompt, wantMetadata)
}

func TestHealthcareCandidateShortRuneHints(t *testing.T) {
	raw := candidate(t)
	changed := strings.Replace(raw, `"pattern": "\\b\\d{3}-\\d{2}-\\d{4}\\b"`, `"pattern": "界+"`, 1)
	require.NotEqual(t, raw, changed)
	program, err := loadAdvisory(t, changed).Program()
	require.NoError(t, err)
	got, err := program.Findings("phi", verticals.Request{Prompt: "界 界界 界界界 界界界界"})
	require.NoError(t, err)
	require.Equal(t, []profile.Finding{{Type: "ssn", Hint: "*"}, {Type: "ssn", Hint: "**"}, {Type: "ssn", Hint: "***"}, {Type: "ssn", Hint: "界界***"}}, got)
}

func TestHealthcareCandidateBudgetDiffersFromLegacy(t *testing.T) {
	oracle, asset := New(), loadAdvisory(t, candidate(t))
	for _, tc := range []struct {
		name string
		in   verticals.Request
	}{
		{"only the system prompt exceeds the byte limit", verticals.Request{Prompt: "clean", SystemPrompt: strings.Repeat("a", 1<<20)}},
		{"prompt exceeds the match limit", verticals.Request{Prompt: strings.Repeat("000-00-0000 ", 4097)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, want, err := oracle.Transform(t.Context(), tc.in)
			require.NoError(t, err)
			require.False(t, want.Deny)
			_, got, err := asset.Transform(t.Context(), tc.in)
			require.ErrorIs(t, err, profile.ErrLimit)
			require.Equal(t, verticals.Response{Deny: true}, got)
		})
	}
}

func TestHealthcareReportParity(t *testing.T) {
	oracle, pack, asset := New(), health.New(), loadAdvisory(t, candidate(t))
	ctx := t.Context()
	in := verticals.Request{Prompt: "000-00-0000"}
	for _, actual := range []verticals.Vertical{oracle, pack, asset} {
		_, _, err := actual.Transform(ctx, in)
		require.NoError(t, err)
	}
	for _, tc := range []struct{ org, from, until, want string }{
		{"org-1", "2024-01-01", "2024-12-31", `{"vertical":"healthcare","org_id":"org-1","from":"2024-01-01","until":"2024-12-31","compliance":"hipaa_dpdp_pdpa","redactions":0,"violations":0}`},
		{`org"two`, "", `a\b`, `{"vertical":"healthcare","org_id":"org"two","from":"","until":"a\b","compliance":"hipaa_dpdp_pdpa","redactions":0,"violations":0}`},
	} {
		for _, mode := range []string{"saas", "self-hosted"} {
			want, err := oracle.Report(ctx, tc.org, tc.from, tc.until, mode)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(want))
			for _, actual := range []verticals.Vertical{pack, asset} {
				got, err := actual.Report(ctx, tc.org, tc.from, tc.until, mode)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
		}
	}
}

// The frozen evaluator is independent of the profile host and adapter.
const (
	ID          = "healthcare_phi"
	RegionName  = policy.Region("GLOBAL")
	PackName    = "Healthcare PHI Redaction"
	Description = "PHI redaction for DPDP/PDPA/HIPAA compliance: detects and redacts health-related PII before upstream inference, returns structured violation counts."
)

type legacyResidencyRule struct {
	AllowedJurisdictions []policy.Region `json:"allowed_jurisdictions"`
	AllowedModelFamilies []string        `json:"allowed_model_families"`
	DataResidency        policy.Region   `json:"data_residency"`
	CrossBorderAllowed   bool            `json:"cross_border_allowed"`
	BlacklistedCountries []policy.Region `json:"blacklisted_countries"`
}

func DefaultRules() legacyResidencyRule {
	return legacyResidencyRule{
		AllowedJurisdictions: []policy.Region{"SG", "IN", "US", "EU", "GLOBAL"},
		AllowedModelFamilies: []string{"openai", "anthropic", "google", "sovereign_sg", "open_weights"},
		DataResidency:        "US",
		CrossBorderAllowed:   false,
		BlacklistedCountries: nil,
	}
}

type legacyPHIError struct {
	Type         string `json:"type"`
	Sanitized    bool   `json:"sanitized"`
	OriginalHint string `json:"original_hint"`
}

type legacyPack struct {
	mu   sync.RWMutex
	rule legacyResidencyRule

	patterns []*regexp.Regexp
	pTypes   []string
}

func New() *legacyPack {
	p := &legacyPack{rule: DefaultRules()}

	typePatterns := []struct {
		re  string
		typ string
	}{
		{`\b\d{3}-\d{2}-\d{4}\b`, "ssn"},
		{`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Z|a-z]{2,}\b`, "email"},
		{`\b\d{3}[-.]?\d{3}[-.]?\d{4}\b`, "phone"},
		{`\b(?:medical|health|diagnosis|prescription|treatment)\b.*\b(?:[A-Z][a-z]+(?:\s[A-Z][a-z]+)*)\b`, "diagnosis"},
		{`\b(?: aspirin | ibuprofen | acetaminophen | morphine | fentanyl | oxycodone )\b`, "medication"},
	}
	for _, tp := range typePatterns {
		p.patterns = append(p.patterns, regexp.MustCompile(tp.re))
		p.pTypes = append(p.pTypes, tp.typ)
	}

	return p
}

func (p *legacyPack) ID() string { return ID }

func (p *legacyPack) Region() policy.Region { return RegionName }

func (p *legacyPack) Name() string { return PackName }

func (p *legacyPack) Description() string { return Description }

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

func (p *legacyPack) SetRules(r legacyResidencyRule) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rule = r
}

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

	return policy.Decision{
		Allowed:    len(violations) == 0,
		Region:     RegionName,
		PackID:     ID,
		Reason:     "",
		Violations: violations,
	}
}

func (p *legacyPack) DetectPHI(text string) []legacyPHIError {
	var errors []legacyPHIError
	for i, pat := range p.patterns {
		matches := pat.FindAllString(text, -1)
		for _, match := range matches {
			errors = append(errors, legacyPHIError{
				Type:         p.pTypes[i],
				Sanitized:    true,
				OriginalHint: hint(match),
			})
		}
	}
	return errors
}

func (p *legacyPack) RedactPHI(text string) (string, []legacyPHIError) {
	errors := p.DetectPHI(text)
	result := text
	for i, pat := range p.patterns {
		result = pat.ReplaceAllString(result, "[REDACTED:"+p.pTypes[i]+"]")
	}
	return result, errors
}

func hint(s string) string {
	runes := []rune(s)
	if len(runes) <= 3 {
		return strings.Repeat("*", len(runes))
	}
	return string(runes[:2]) + "***"
}

func (p *legacyPack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	errors := p.DetectPHI(in.Prompt)

	if len(errors) > 0 {
		in.Prompt, _ = p.RedactPHI(in.Prompt)
		if in.Metadata == nil {
			in.Metadata = make(map[string]string)
		}
		in.Metadata["phi_detected"] = fmt.Sprintf("%d", len(errors))
		in.Metadata["phi_types"] = stringifyTypes(errors)
		in.Metadata["prompt_redacted"] = "true"
	}

	resp := verticals.Response{
		Model:    in.ModelRequested,
		Prompt:   in.Prompt,
		Metadata: in.Metadata,
	}
	return ctx, resp, nil
}

func stringifyTypes(errors []legacyPHIError) string {
	types := make(map[string]bool)
	for _, e := range errors {
		types[e.Type] = true
	}
	var result []string
	for t := range types {
		result = append(result, t)
	}
	return strings.Join(result, ",")
}

func (p *legacyPack) Report(_ context.Context, orgID string, from, until string, mode string) ([]byte, error) {
	return []byte(fmt.Sprintf(
		`{"vertical":"healthcare","org_id":"%s","from":"%s","until":"%s","compliance":"hipaa_dpdp_pdpa","redactions":0,"violations":0}`,
		orgID, from, until,
	)), nil
}

var _ verticals.Vertical = (*legacyPack)(nil)
