package verticals_test

import (
	"maps"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/education"
	"github.com/reireirei/yabanin/pkg/verticals/legal"
)

func setVerticalAssets(t *testing.T) {
	t.Helper()
	path, err := filepath.Abs("../../packs/verticals")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("YABANIN_VERTICAL_ASSETS", path)
}

func TestEducationTransformParity(t *testing.T) {
	setVerticalAssets(t)
	tests := []struct {
		name, prompt, system string
		metadata             map[string]string
		want                 map[string]string
	}{
		{"student", "A StuDent record", "", nil, map[string]string{"ferpa_flagged": "true", "education_data_detected": "true"}},
		{"grade", "upGRADE notice", "", nil, map[string]string{"ferpa_flagged": "true", "education_data_detected": "true"}},
		{"gpa existing", "Gpa report", "", map[string]string{"other": "kept", "ferpa_flagged": "old"}, map[string]string{"other": "kept", "ferpa_flagged": "true", "education_data_detected": "true"}},
		{"system ignored", "ordinary prompt", "student grade GPA", nil, nil},
		{"ordinary existing", "ordinary prompt", "ordinary system", map[string]string{"other": "kept"}, map[string]string{"other": "kept"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := verticals.Request{ModelRequested: "caller-model", Prompt: tc.prompt, SystemPrompt: tc.system, Metadata: tc.metadata}
			ctx := t.Context()
			gotCtx, got, err := education.New().Transform(ctx, in)
			want := verticals.Response{Model: "caller-model", Prompt: tc.prompt, Metadata: tc.want}
			if err != nil || gotCtx != ctx || !reflect.DeepEqual(got, want) {
				t.Fatalf("Transform = (%v, %#v, %v), want original context and %#v", gotCtx, got, err, want)
			}
			if in.Metadata != nil && !maps.Equal(in.Metadata, tc.want) {
				t.Fatalf("caller metadata = %#v, want %#v", in.Metadata, tc.want)
			}
		})
	}
}

func TestLegalTransformParity(t *testing.T) {
	setVerticalAssets(t)
	tests := []struct {
		name, prompt, system, reason, errorText string
		metadata, want                          map[string]string
	}{
		{"ordinary", "ordinary prompt", "ordinary system", "", "", nil, nil},
		{"ordinary metadata", "ordinary prompt", "", "", "", map[string]string{"other": "kept"}, map[string]string{"other": "kept"}},
		{"priority not position", "CONFIDENTIAL LEGAL ADVICE then ATTORNEY-CLIENT", "", `attorney-client privilege detected — "attorney-client" blocked`, "legal privilege violation: attorney-client", nil, map[string]string{"legal_privilege_detected": "true", "privilege_term": "attorney-client"}},
		{"system", "ordinary", "Privileged Communication", `attorney-client privilege detected — "privileged communication" blocked`, "legal privilege violation: privileged communication", map[string]string{"other": "kept", "privilege_term": "old"}, map[string]string{"other": "kept", "legal_privilege_detected": "true", "privilege_term": "privileged communication"}},
		{"cross boundary", "WORK PRODUCT", "DOCTRINE", `attorney-client privilege detected — "work product doctrine" blocked`, "legal privilege violation: work product doctrine", nil, map[string]string{"legal_privilege_detected": "true", "privilege_term": "work product doctrine"}},
		{"advice", "Confidential Legal Advice", "", `attorney-client privilege detected — "confidential legal advice" blocked`, "legal privilege violation: confidential legal advice", nil, map[string]string{"legal_privilege_detected": "true", "privilege_term": "confidential legal advice"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := verticals.Request{ModelRequested: "caller-model", Prompt: tc.prompt, SystemPrompt: tc.system, Metadata: tc.metadata}
			ctx := t.Context()
			gotCtx, got, err := legal.New().Transform(ctx, in)
			want := verticals.Response{Model: "caller-model", Prompt: tc.prompt, Metadata: tc.want}
			if tc.errorText != "" {
				want = verticals.Response{Deny: true, DenyReason: tc.reason, Metadata: tc.want}
				if err == nil || err.Error() != tc.errorText {
					t.Fatalf("error = %v, want %q", err, tc.errorText)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotCtx != ctx || !reflect.DeepEqual(got, want) {
				t.Fatalf("Transform = (%v, %#v), want original context and %#v", gotCtx, got, want)
			}
			if in.Metadata != nil && !maps.Equal(in.Metadata, tc.want) {
				t.Fatalf("caller metadata = %#v, want %#v", in.Metadata, tc.want)
			}
		})
	}
}

func TestVerticalReportsParity(t *testing.T) {
	setVerticalAssets(t)
	tests := []struct {
		name string
		pack verticals.Vertical
		want string
	}{
		{"education", education.New(), `{"vertical":"education","org_id":"org-1","from":"2026-01-01","until":"2026-02-01","compliance":"ferpa"}`},
		{"legal", legal.New(), `{"vertical":"legal","org_id":"org-1","from":"2026-01-01","until":"2026-02-01","compliance":"attorney_privilege"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []string{"saas", "onprem"} {
				got, err := tc.pack.Report(t.Context(), "org-1", "2026-01-01", "2026-02-01", mode)
				if err != nil || string(got) != tc.want {
					t.Fatalf("Report(%q) = %q, %v; want %q", mode, got, err, tc.want)
				}
			}
		})
	}
}

func TestVerticalEvaluateParity(t *testing.T) {
	setVerticalAssets(t)
	tests := []struct {
		name   string
		pack   verticals.Vertical
		region policy.Region
		id     string
		rules  policy.ResidencyRule
	}{
		{"education", education.New(), "US", "education_ferpa", policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"sovereign_us", "open_weights"}, DataResidency: "US"}},
		{"legal", legal.New(), "GLOBAL", "legal_privilege", policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"US", "EU", "SG"}, AllowedModelFamilies: []string{"sovereign_us", "sovereign_sg", "open_weights"}, DataResidency: "US"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.pack.DefaultRules(); !reflect.DeepEqual(got, tc.rules) {
				t.Fatalf("DefaultRules = %#v, want %#v", got, tc.rules)
			}
			input := policy.EvalContext{ModelRegion: "US", UpstreamFamily: "not-allowed", ModelRequested: "caller-model"}
			allowed := policy.Decision{Allowed: true, Region: tc.region, PackID: tc.id}
			assertDecision(t, tc.pack.Evaluate(t.Context(), input, nil), allowed)
			input.ModelRegion = "XX"
			denied := policy.Decision{Region: tc.region, PackID: tc.id, Violations: []string{`model region "XX" not in allowed jurisdictions`}}
			assertDecision(t, tc.pack.Evaluate(t.Context(), input, nil), denied)
			override := policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"XX"}, AllowedModelFamilies: []string{"other"}, DataResidency: "ZZ", BlacklistedCountries: []policy.Region{"XX"}}
			assertDecision(t, tc.pack.Evaluate(t.Context(), input, &override), allowed)
			empty := policy.ResidencyRule{AllowedJurisdictions: []policy.Region{}, AllowedModelFamilies: []string{}}
			assertDecision(t, tc.pack.Evaluate(t.Context(), input, &empty), allowed)
			assertDecision(t, tc.pack.Evaluate(t.Context(), input, nil), denied)
			if got := tc.pack.DefaultRules(); !reflect.DeepEqual(got, tc.rules) {
				t.Fatalf("override changed default rules: %#v", got)
			}
		})
	}
}

func assertDecision(t *testing.T, got, want policy.Decision) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decision = %#v, want %#v", got, want)
	}
}

func TestVerticalRegistryNilMetadata(t *testing.T) {
	setVerticalAssets(t)
	r := verticals.NewRegistry()
	if err := r.Register(education.New()); err != nil {
		t.Fatal(err)
	}
	if err := r.EnableFor("org", "education_ferpa"); err != nil {
		t.Fatal(err)
	}
	in := verticals.Request{OrgID: "org", ModelRequested: "caller-model", Prompt: "Student record", SystemPrompt: "system", Temperature: 0.5, MaxTokens: 17}
	want := in
	want.Metadata = map[string]string{"ferpa_flagged": "true", "education_data_detected": "true"}
	ctx := t.Context()
	gotCtx, got, err := r.PreTransform(ctx, "org", in)
	if err != nil || gotCtx != ctx || !reflect.DeepEqual(got, want) {
		t.Fatalf("PreTransform = (%v, %#v, %v), want original context and %#v", gotCtx, got, err, want)
	}
}
