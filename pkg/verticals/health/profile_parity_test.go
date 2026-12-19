package health_test

import (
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
	"github.com/reireirei/yabanin/pkg/verticals/health"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

const assetDigest = "82d48215455fde9c9e44f469a0e1cdecf1e7ea17cbf59317dd2da1de59045767"

func TestHealthcareLegacyOracleBytes(t *testing.T) {
	// Freeze 8a0e096b816bc768577ba0a31f5030e5a28e45ed:pkg/verticals/health/pack.go
	// byte for byte except for the package clause, so parity uses the original implementation.
	const baseDigest = "c0ce8de91cfaf51efdeeb42bf7eed1fe0591b1717f4086f5848c0a9905f2a237"
	raw, err := os.ReadFile("legacy_oracle_test.go")
	require.NoError(t, err)
	const externalPackage = "\npackage health_test\n"
	require.Contains(t, string(raw), externalPackage)
	base := strings.Replace(string(raw), externalPackage, "\npackage health\n", 1)
	require.Equal(t, baseDigest, digest(base))
}

func shippedBytes(t *testing.T) string {
	t.Helper()
	data, err := fs.ReadFile(os.DirFS(os.Getenv("YABANIN_VERTICAL_ASSETS")), ID+".json")
	require.NoError(t, err)
	require.Equal(t, assetDigest, digest(string(data)))
	return string(data)
}

func digest(raw string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) }

func writeAsset(t *testing.T, dir, raw string) string {
	t.Helper()
	path := filepath.Join(dir, ID+".json")
	require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
	return path
}

func TestHealthcareAdmission(t *testing.T) {
	raw := shippedBytes(t)
	dir := t.TempDir()
	path := writeAsset(t, dir, raw)
	pack, err := health.Load(dir, assetDigest)
	require.NoError(t, err)
	require.Equal(t, PackName, pack.Name())
	_, assignable := any(pack).(interface{ Digest() string })
	require.False(t, assignable, "healthcare must not join the gateway assignment set")

	t.Run("tampered", func(t *testing.T) {
		changed := strings.Replace(raw, `"pack_version": "1"`, `"pack_version": "2"`, 1)
		require.NotEqual(t, raw, changed)
		writeAsset(t, dir, changed)
		pack, err := health.Load(dir, assetDigest)
		require.Nil(t, pack)
		require.ErrorIs(t, err, profile.ErrDigestMismatch)
	})
	t.Run("wrong identity with matching pin", func(t *testing.T) {
		changed := strings.Replace(raw, `"healthcare_phi"`, `"other_phi"`, 1)
		require.NotEqual(t, raw, changed)
		writeAsset(t, dir, changed)
		pack, err := health.Load(dir, digest(changed))
		require.Nil(t, pack)
		require.ErrorIs(t, err, profile.ErrInvalid)
	})
	t.Run("removed", func(t *testing.T) {
		require.NoError(t, os.Remove(path))
		fresh, err := health.Load(dir, assetDigest)
		require.Nil(t, fresh)
		require.ErrorIs(t, err, profile.ErrUnavailable)
		checkUnavailable(t, shippedIn(t, dir), profile.ErrUnavailable)
		text, _, err := pack.RedactPHIChecked("000-00-0000")
		require.NoError(t, err)
		require.Equal(t, "[REDACTED:ssn]", text)
	})
}

func shippedIn(t *testing.T, dir string) *health.Pack {
	t.Helper()
	t.Setenv("YABANIN_VERTICAL_ASSETS", dir)
	return health.New()
}

func TestHealthcareRejectsUnsafeRewrite(t *testing.T) {
	raw := shippedBytes(t)
	for _, tc := range []struct{ name, old, new string }{
		{"disjoint overlap", `"conflict": "sequential"`, `"conflict": "disjoint"`},
		{"empty replacement", `"[REDACTED:email]"`, `""`},
		{"replacement matches another rule", `"[REDACTED:email]"`, `"000-00-0000"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := strings.Replace(raw, tc.old, tc.new, 1)
			require.NotEqual(t, raw, changed)
			dir := t.TempDir()
			writeAsset(t, dir, changed)
			pack, err := health.Load(dir, digest(changed))
			require.Nil(t, pack)
			require.ErrorIs(t, err, profile.ErrInvalid)
		})
	}
}

func TestHealthcareRedactionBinding(t *testing.T) {
	raw := shippedBytes(t)
	const prompt = "000-00-0000"
	const wrongMatcher = `redact step using matcher "phi"`
	const rewrite = `{"op": "redact", "matcher": "phi", "count_from": "original", "count_key": "phi_detected", "types_key": "phi_types"},`
	renamed := strings.ReplaceAll(raw, `"phi"`, `"renamed"`)
	withUnusedPHI := strings.Replace(renamed, `"matchers": {`, `"matchers": {"phi": {
		"kind": "re2", "source": "prompt", "collect": "all_occurrences",
		"hint": {"prefix_runes": 0, "mask_all_through": 0, "suffix": "*"},
		"rules": [{"id": "decoy", "pattern": "canary", "replacement": "[DECOY]"}]
	},`, 1)
	const effect = `"effect": "mandatory",`
	const conflict = `"conflict": "sequential",`
	advisory := strings.NewReplacer(effect, `"effect": "advisory",`, conflict, "").Replace(raw)
	annotationOnly := strings.NewReplacer(effect, "", conflict, "", rewrite, "").Replace(raw)
	for _, tc := range []struct{ name, raw, wantPrompt, reason string }{
		{"renamed matcher and references", renamed, "[REDACTED:ssn]", wrongMatcher},
		{"phi exists but is not the rewrite matcher", withUnusedPHI, "[REDACTED:ssn]", wrongMatcher},
		{"advisory rewrite", advisory, prompt, "transform.effect must be mandatory"},
		{"matcher used only for annotation", annotationOnly, prompt, wrongMatcher},
		{"duplicate rewrite step", strings.Replace(raw, rewrite, rewrite+rewrite, 1), "[REDACTED:ssn]", wrongMatcher},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotEqual(t, raw, tc.raw)
			dir := t.TempDir()
			writeAsset(t, dir, tc.raw)
			pin := digest(tc.raw)
			generic, err := profile.Load(dir, health.ID, health.RegionName, pin)
			require.NoError(t, err)
			_, out, err := generic.Transform(t.Context(), verticals.Request{Prompt: prompt})
			require.NoError(t, err)
			require.Equal(t, tc.wantPrompt, out.Prompt)
			require.Equal(t, "true", out.Metadata["prompt_redacted"])

			pack, err := health.Load(dir, pin)
			require.Nil(t, pack)
			require.ErrorIs(t, err, profile.ErrInvalid)
			require.ErrorContains(t, err, tc.reason)
		})
	}
}

func TestHealthcareUnavailable(t *testing.T) {
	t.Run("zero value", func(t *testing.T) {
		checkUnavailable(t, &health.Pack{}, profile.ErrUnavailable)
		require.Equal(t, health.ResidencyRule(DefaultRules()), health.DefaultRules())
		legacy := &Pack{}
		require.Equal(t, PackName, legacy.Name())
		require.Equal(t, Description, legacy.Description())
		legacy.SetRules(ResidencyRule{AllowedJurisdictions: []policy.Region{"CN"}})
		require.Equal(t, []policy.Region{"CN"}, legacy.DefaultRules().AllowedJurisdictions)
	})
	t.Run("missing asset", func(t *testing.T) {
		checkUnavailable(t, shippedIn(t, t.TempDir()), profile.ErrUnavailable)
		require.Equal(t, health.ResidencyRule{}, health.DefaultRules())
		pack, err := health.Load("", "")
		require.Nil(t, pack)
		require.ErrorIs(t, err, profile.ErrUnavailable)
	})
	t.Run("digest mismatch", func(t *testing.T) {
		dir := t.TempDir()
		writeAsset(t, dir, shippedBytes(t)+"\n")
		checkUnavailable(t, shippedIn(t, dir), profile.ErrDigestMismatch)
	})
}

func checkUnavailable(t *testing.T, pack *health.Pack, cause error) {
	t.Helper()
	require.Equal(t, ID, pack.ID())
	require.Equal(t, RegionName, pack.Region())
	require.Empty(t, pack.Name())
	require.Empty(t, pack.Description())
	require.Equal(t, policy.ResidencyRule{}, pack.DefaultRules())
	rules := policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}}
	pack.SetRules(health.ResidencyRule(rules))
	require.Equal(t, policy.ResidencyRule{}, pack.DefaultRules())

	ctx := t.Context()
	request := policy.EvalContext{ModelRegion: "US"}
	want := policy.Decision{PackID: ID, Region: RegionName, Reason: profile.ErrUnavailable.Error()}
	require.Equal(t, want, pack.Evaluate(ctx, request, nil))
	require.Equal(t, want, pack.Evaluate(ctx, request, &rules))
	in := verticals.Request{Prompt: "000-00-0000", ModelRequested: "gpt-4o", Metadata: map[string]string{"keep": "yes"}}
	gotCtx, out, err := pack.Transform(ctx, in)
	require.ErrorIs(t, err, cause)
	require.Same(t, ctx, gotCtx)
	require.Equal(t, verticals.Response{Deny: true, DenyReason: profile.ErrUnavailable.Error()}, out)
	require.Equal(t, map[string]string{"keep": "yes"}, in.Metadata)
	data, err := pack.Report(ctx, "org", "from", "until", "saas")
	require.ErrorIs(t, err, cause)
	require.Nil(t, data)
	checkHelperFailure(t, pack, in.Prompt, cause)
}

func TestHealthcarePolicyParity(t *testing.T) {
	oracle, pack := New(), health.New()
	require.Equal(t, oracle.ID(), pack.ID())
	require.Equal(t, oracle.Region(), pack.Region())
	require.Equal(t, oracle.Name(), pack.Name())
	require.Equal(t, oracle.Description(), pack.Description())
	require.Equal(t, oracle.DefaultRules(), pack.DefaultRules())
	require.Equal(t, DefaultRules(), ResidencyRule(health.DefaultRules()))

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
			checkDecision(t, oracle, pack, tc.region, tc.override, tc.violations)
		})
	}
}

func checkDecision(t *testing.T, oracle *Pack, pack *health.Pack, region policy.Region, override *policy.ResidencyRule, violations []string) {
	t.Helper()
	in := policy.EvalContext{ModelRegion: region, UpstreamFamily: "unknown", ModelRequested: "gpt-4o"}
	want := policy.Decision{Allowed: violations == nil, Region: RegionName, PackID: ID, Reason: "", Violations: violations}
	fromOracle := oracle.Evaluate(t.Context(), in, override)
	require.Equal(t, want, fromOracle)
	require.Equal(t, fromOracle, pack.Evaluate(t.Context(), in, override))
}

func TestHealthcareOverrideParity(t *testing.T) {
	oracle, pack := New(), health.New()
	rules := ResidencyRule{
		AllowedJurisdictions: []policy.Region{"CN"}, AllowedModelFamilies: []string{"one"},
		DataResidency: "JP", CrossBorderAllowed: true, BlacklistedCountries: []policy.Region{"CN"},
	}
	oracle.SetRules(rules)
	pack.SetRules(health.ResidencyRule(rules))
	checkDecision(t, oracle, pack, "CN", nil, nil)
	explicit := &policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"two"},
		DataResidency: "EU", CrossBorderAllowed: false, BlacklistedCountries: []policy.Region{"US"},
	}
	checkDecision(t, oracle, pack, "CN", explicit, []string{`model region "CN" not in allowed jurisdictions`})
	checkDecision(t, oracle, pack, "US", explicit, nil)
	checkDecision(t, oracle, pack, "US", &policy.ResidencyRule{}, nil)
	checkDecision(t, oracle, pack, "US", nil, []string{`model region "US" not in allowed jurisdictions`})
	require.Equal(t, oracle.DefaultRules(), pack.DefaultRules())
}

func TestHealthcareRulesStayInstanceLocal(t *testing.T) {
	first, second := health.New(), health.New()
	rules := health.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"CN"}, AllowedModelFamilies: []string{"one"},
		BlacklistedCountries: []policy.Region{"JP"},
	}
	first.SetRules(rules)
	mutateRuleSlices(rules)
	returned := first.DefaultRules()
	mutateRuleSlices(health.ResidencyRule(returned))
	require.Equal(t, policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"CN"}, AllowedModelFamilies: []string{"one"},
		BlacklistedCountries: []policy.Region{"JP"},
	}, first.DefaultRules())
	in := policy.EvalContext{ModelRegion: "CN"}
	require.True(t, first.Evaluate(t.Context(), in, nil).Allowed)
	require.False(t, second.Evaluate(t.Context(), in, nil).Allowed)
	require.Equal(t, policy.ResidencyRule(DefaultRules()), second.DefaultRules())
}

func mutateRuleSlices(rules health.ResidencyRule) {
	rules.AllowedJurisdictions[0] = "US"
	rules.AllowedModelFamilies[0] = "changed"
	rules.BlacklistedCountries[0] = "IN"
}

type promptCase struct {
	name, prompt, system, rewritten string
	findings                        []PHIError
	metadata, wantMetadata          map[string]string
}

func promptCases() []promptCase {
	return []promptCase{
		{
			name: "repeated SSN", prompt: "000-00-0000, 000-00-0000", rewritten: "[REDACTED:ssn], [REDACTED:ssn]",
			findings:     []PHIError{{"ssn", true, "00***"}, {"ssn", true, "00***"}},
			wantMetadata: map[string]string{"phi_detected": "2", "phi_types": "ssn", "prompt_redacted": "true"},
		},
		{
			name: "email shadows diagnosis", prompt: "medical Alice@example.test", rewritten: "medical [REDACTED:email]",
			findings:     []PHIError{{"email", true, "Al***"}, {"diagnosis", true, "me***"}},
			wantMetadata: map[string]string{"phi_detected": "2", "phi_types": "email,diagnosis", "prompt_redacted": "true"},
		},
		{
			name: "SSN shrinks overlapping later email", prompt: "000-00-0000@example.test", rewritten: "[REDACTED:ssn]@example.test",
			findings:     []PHIError{{"ssn", true, "00***"}, {"email", true, "00***"}},
			wantMetadata: map[string]string{"phi_detected": "2", "phi_types": "ssn,email", "prompt_redacted": "true"},
		},
		{
			name: "medication consumes spaces", prompt: "x aspirin y", rewritten: "x[REDACTED:medication]y",
			findings:     []PHIError{{"medication", true, " a***"}},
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
			findings:     []PHIError{{"ssn", true, "00***"}, {"email", true, "Zo***"}, {"email", true, "Ad***"}, {"phone", true, "21***"}},
			metadata:     map[string]string{"phi_detected": "stale", "keep": "yes"},
			wantMetadata: map[string]string{"phi_detected": "4", "phi_types": "ssn,email,phone", "prompt_redacted": "true", "keep": "yes"},
		},
		{
			name: "case sensitive keywords", prompt: "Medical Alice; x ASPIRIN y", rewritten: "Medical Alice; x ASPIRIN y",
		},
		{
			name: "legacy email pipe", prompt: "aa@example.t|st", rewritten: "[REDACTED:email]",
			findings:     []PHIError{{"email", true, "aa***"}},
			wantMetadata: map[string]string{"phi_detected": "1", "phi_types": "email", "prompt_redacted": "true"},
		},
		{
			name: "greedy diagnosis", prompt: "medical Alice met Bob yesterday", rewritten: "[REDACTED:diagnosis] yesterday",
			findings:     []PHIError{{"diagnosis", true, "me***"}},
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
			checkLegacyHelpers(t, tc, oracle, pack)
			checkLegacyTransform(t, tc, oracle, pack)
		})
	}
}

func checkLegacyHelpers(t *testing.T, tc promptCase, oracle *Pack, pack *health.Pack) {
	t.Helper()
	previous := oracle.DetectPHI(tc.prompt)
	require.Equal(t, tc.findings, previous)
	require.Equal(t, previous, legacyFindings(pack.DetectPHI(tc.prompt)))
	text, findings := oracle.RedactPHI(tc.prompt)
	require.Equal(t, tc.rewritten, text)
	require.Equal(t, previous, findings)
	text, got := pack.RedactPHI(tc.prompt)
	require.Equal(t, tc.rewritten, text)
	require.Equal(t, previous, legacyFindings(got))
}

func legacyFindings(findings []health.PHIError) []PHIError {
	if findings == nil {
		return nil
	}
	out := make([]PHIError, len(findings))
	for i, f := range findings {
		out[i] = PHIError(f)
	}
	return out
}

func checkLegacyTransform(t *testing.T, tc promptCase, oracle *Pack, pack *health.Pack) {
	t.Helper()
	ctx := t.Context()
	_, want, err := oracle.Transform(ctx, tc.request())
	require.NoError(t, err)
	assertLegacyResponse(t, want, tc.rewritten, tc.wantMetadata)
	in := tc.request()
	gotCtx, got, err := pack.Transform(ctx, in)
	require.NoError(t, err)
	require.Same(t, ctx, gotCtx)
	require.Equal(t, verticals.Response{Prompt: tc.rewritten, Model: "gpt-4o", Metadata: tc.wantMetadata}, got)
	if in.Metadata != nil {
		require.Equal(t, got.Metadata, in.Metadata)
		got.Metadata["shared"] = "yes"
		require.Equal(t, "yes", in.Metadata["shared"])
	}
}

func assertLegacyResponse(t *testing.T, got verticals.Response, prompt string, metadata map[string]string) {
	t.Helper()
	want := verticals.Response{Prompt: prompt, Model: "gpt-4o", Metadata: maps.Clone(metadata)}
	if want.Metadata["phi_types"] != "" {
		require.ElementsMatch(t, strings.Split(want.Metadata["phi_types"], ","), strings.Split(got.Metadata["phi_types"], ","))
		want.Metadata["phi_types"] = got.Metadata["phi_types"]
	}
	require.Equal(t, want, got)
}

func TestHealthcareRegistryScope(t *testing.T) {
	pack, err := health.Load("", "")
	require.NoError(t, err)
	reg := verticals.NewRegistry()
	require.NoError(t, reg.Register(pack))
	require.NoError(t, reg.EnableFor("enabled", ID))
	in := verticals.Request{Prompt: "000-00-0000, 000-00-0000", Metadata: map[string]string{"keep": "yes"}}
	_, got, err := reg.PreTransform(t.Context(), "enabled", in)
	require.NoError(t, err)
	require.Equal(t, "[REDACTED:ssn], [REDACTED:ssn]", got.Prompt)
	require.Equal(t, map[string]string{"keep": "yes", "phi_detected": "2", "phi_types": "ssn", "prompt_redacted": "true"}, got.Metadata)
	require.Equal(t, map[string]string{"keep": "yes"}, in.Metadata)
	_, got, err = reg.PreTransform(t.Context(), "unassigned", in)
	require.NoError(t, err)
	require.Equal(t, in, got)
}

func TestHealthcarePinnedShortRuneHints(t *testing.T) {
	raw := shippedBytes(t)
	changed := strings.Replace(raw, `"pattern": "\\b\\d{3}-\\d{2}-\\d{4}\\b"`, `"pattern": "界+"`, 1)
	require.NotEqual(t, raw, changed)
	dir := t.TempDir()
	writeAsset(t, dir, changed)
	pack, err := health.Load(dir, digest(changed))
	require.NoError(t, err)
	got, err := pack.DetectPHIChecked("界 界界 界界界 界界界界")
	require.NoError(t, err)
	require.Equal(t, []health.PHIError{{Type: "ssn", Sanitized: true, OriginalHint: "*"}, {Type: "ssn", Sanitized: true, OriginalHint: "**"}, {Type: "ssn", Sanitized: true, OriginalHint: "***"}, {Type: "ssn", Sanitized: true, OriginalHint: "界界***"}}, got)
}

func TestHealthcareBudgetFailsClosed(t *testing.T) {
	oracle, pack := New(), health.New()
	for _, tc := range []struct {
		name           string
		prompt, system string
	}{
		{"combined input exceeds 1 MiB", "clean", strings.Repeat("a", 1<<20)},
		{"scan work exceeds 16 MiB", strings.Repeat("000-00-0000 ", 4097), ""},
		{"growth after staging count exceeds 1 MiB", "000-00-0000 " + strings.Repeat(" ", (1<<20)-12), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := verticals.Request{Prompt: tc.prompt, SystemPrompt: tc.system}
			_, want, err := oracle.Transform(t.Context(), in)
			require.NoError(t, err)
			require.False(t, want.Deny)
			checkRejectedTransform(t, pack, in, profile.ErrLimit)
		})
	}
}

func checkRejectedTransform(t *testing.T, pack *health.Pack, in verticals.Request, cause error) {
	t.Helper()
	in.Metadata = map[string]string{"keep": "yes", "phi_detected": "old count"}
	_, got, err := pack.Transform(t.Context(), in)
	require.ErrorIs(t, err, cause)
	require.Equal(t, verticals.Response{Deny: true}, got)
	require.Equal(t, map[string]string{"keep": "yes", "phi_detected": "old count"}, in.Metadata)
}

func TestHealthcareHelpersLimit(t *testing.T) {
	pack := health.New()
	checkHelperFailure(t, pack, strings.Repeat("a", (1<<20)+1), profile.ErrLimit)
	checkHelperFailure(t, pack, strings.Repeat("000-00-0000 ", 4097), profile.ErrLimit)
}

func TestHealthcareSpanBudget(t *testing.T) {
	// One-byte spans can hit the span cap before exhausting the scan budget.
	raw := shippedBytes(t)
	changed := strings.Replace(raw, `"pattern": "\\b\\d{3}-\\d{2}-\\d{4}\\b"`, `"pattern": "@"`, 1)
	require.NotEqual(t, raw, changed)
	dir := t.TempDir()
	writeAsset(t, dir, changed)
	pack, err := health.Load(dir, digest(changed))
	require.NoError(t, err)
	found, err := pack.DetectPHIChecked(strings.Repeat("@", 4096))
	require.NoError(t, err)
	require.Len(t, found, 4096)
	checkHelperFailure(t, pack, strings.Repeat("@", 4097), profile.ErrLimit)
	checkRejectedTransform(t, pack, verticals.Request{Prompt: strings.Repeat("@", 2049)}, profile.ErrLimit)
}

func checkHelperFailure(t *testing.T, pack *health.Pack, text string, cause error) {
	t.Helper()
	found, err := pack.DetectPHIChecked(text)
	require.ErrorIs(t, err, cause)
	require.Nil(t, found)
	checkPanicError(t, cause, func() { pack.DetectPHI(text) })
	checkRedactFailure(t, pack, text, cause)
}

func checkRedactFailure(t *testing.T, pack *health.Pack, text string, cause error) {
	t.Helper()
	rewritten, found, err := pack.RedactPHIChecked(text)
	require.ErrorIs(t, err, cause)
	require.Empty(t, rewritten)
	require.Nil(t, found)
	checkPanicError(t, cause, func() { pack.RedactPHI(text) })
}

func checkPanicError(t *testing.T, cause error, f func()) {
	t.Helper()
	defer func() {
		err, ok := recover().(error)
		require.True(t, ok, "legacy helper must panic with an error")
		require.ErrorIs(t, err, cause)
	}()
	f()
}

func TestHealthcareCleanPromptAtInputLimit(t *testing.T) {
	pack, err := health.Load("", "")
	require.NoError(t, err)
	prompt := strings.Repeat(" ", 1<<20)
	_, out, err := pack.Transform(t.Context(), verticals.Request{Prompt: prompt})
	require.NoError(t, err)
	require.False(t, out.Deny)
	require.Equal(t, prompt, out.Prompt, "transform changed a clean prompt")
	redacted, findings, err := pack.RedactPHIChecked(prompt)
	require.NoError(t, err)
	require.Empty(t, findings)
	require.Equal(t, out.Prompt, redacted, "helper output differs from transform")
}

func TestHealthcareResidualFailsClosed(t *testing.T) {
	// The replacement only forms an SSN in context, after the SSN pass has run.
	const text = "x aspirin 0"
	raw := shippedBytes(t)
	changed := strings.Replace(raw, `"replacement": "[REDACTED:medication]"`, `"replacement": "[000-00-000"`, 1)
	require.NotEqual(t, raw, changed)
	dir := t.TempDir()
	writeAsset(t, dir, changed)
	pack, err := health.Load(dir, digest(changed))
	require.NoError(t, err)
	checkRejectedTransform(t, pack, verticals.Request{Prompt: text}, profile.ErrRedaction)
	checkRedactFailure(t, pack, text, profile.ErrRedaction)
}

func TestHealthcareReportParity(t *testing.T) {
	oracle, pack := New(), health.New()
	ctx := t.Context()
	in := verticals.Request{Prompt: "000-00-0000"}
	for _, actual := range []verticals.Vertical{oracle, pack} {
		_, _, err := actual.Transform(ctx, in)
		require.NoError(t, err)
	}
	for _, tc := range []struct{ org, from, until, want string }{
		{"org-1", "2024-01-01", "2024-12-31", `{"vertical":"healthcare","org_id":"org-1","from":"2024-01-01","until":"2024-12-31","compliance":"hipaa_dpdp_pdpa","redactions":0,"violations":0}`},
		{`org"two`, "", `a\b`, `{"vertical":"healthcare","org_id":"org"two","from":"","until":"a\b","compliance":"hipaa_dpdp_pdpa","redactions":0,"violations":0}`},
	} {
		for _, mode := range []string{"saas", "self-hosted"} {
			previous, err := oracle.Report(ctx, tc.org, tc.from, tc.until, mode)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(previous))
			got, err := pack.Report(ctx, tc.org, tc.from, tc.until, mode)
			require.NoError(t, err)
			require.Equal(t, previous, got)
		}
	}
}
