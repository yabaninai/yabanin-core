package policy

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

const membershipExample = `{
	"schema_version":"policy.membership.v1","pack_id":"example.local","pack_version":"2","region":"AA",
	"defaults":{"allowed_jurisdictions":["AA","BB"],"allowed_model_families":["local-alpha","beta"],
		"data_residency":"AA","cross_border_allowed":true,"blacklisted_countries":["BB"]},
	"checks":[{"kind":"blacklist","reason":"excluded destination"},
		{"kind":"family","reason":"unsupported model"},
		{"kind":"jurisdiction","reason":"outside zone"}]
}`

func exampleMembership(t *testing.T) *MembershipPack {
	t.Helper()
	raw := []byte(membershipExample)
	pack, err := ReadMembership(raw)
	if err != nil {
		t.Fatal(err)
	}
	clear(raw)
	return pack
}

func TestMembershipOrderAndReplacement(t *testing.T) {
	p := exampleMembership(t)
	replace := &ResidencyRule{AllowedJurisdictions: []Region{"BB"}, AllowedModelFamilies: []string{"beta"}}
	for _, tc := range []struct {
		name              string
		region            Region
		family            string
		override          *ResidencyRule
		reason, violation string
	}{
		{"member", "AA", "beta", nil, "", ""},
		{"blocked overlap", "BB", "other", nil, "excluded destination", "blacklist:BB"},
		{"family first", "ZZ", "BETA", nil, "unsupported model", "family:BETA"},
		{"region mismatch", "aa", "beta", nil, "outside zone", "jurisdiction:aa"},
		{"replacement removes block", "BB", "beta", replace, "", ""},
		{"replacement drops prior region", "AA", "beta", replace, "outside zone", "jurisdiction:AA"},
		{"empty replacement", "AA", "beta", &ResidencyRule{}, "unsupported model", "family:beta"},
		{"restored", "BB", "beta", nil, "excluded destination", "blacklist:BB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := EvalContext{ModelRegion: tc.region, UpstreamFamily: tc.family}
			want := Decision{PackID: "example.local", Region: "AA", Allowed: tc.reason == "", Reason: tc.reason}
			if tc.violation != "" {
				want.Violations = []string{tc.violation}
			}
			if got := p.Evaluate(t.Context(), in, tc.override); !reflect.DeepEqual(got, want) {
				t.Fatalf("decision = %+v, want %+v", got, want)
			}
		})
	}
}

func TestMembershipIsolatedRules(t *testing.T) {
	p := exampleMembership(t)
	if p.Version() != "2" || p.ID() != "example.local" || p.Region() != "AA" {
		t.Fatal("document identity lost")
	}
	first := p.DefaultRules()
	first.AllowedJurisdictions[0] = "ZZ"
	first.AllowedModelFamilies[0] = "changed"
	first.BlacklistedCountries[0] = "AA"
	want := ResidencyRule{
		AllowedJurisdictions: []Region{"AA", "BB"}, AllowedModelFamilies: []string{"local-alpha", "beta"},
		BlacklistedCountries: []Region{"BB"}, DataResidency: "AA", CrossBorderAllowed: true,
	}
	if got := p.DefaultRules(); !reflect.DeepEqual(got, want) {
		t.Fatalf("mutating returned settings changed defaults: %+v", got)
	}

	reg := NewRegistry()
	reg.Register(p)
	enforcer := NewEnforcer(reg, func(context.Context, string) Region { return "AA" }, nil, nil)
	if d := enforcer.Enforce(t.Context(), "org", "model", "AA", "local-alpha"); !d.Allowed || d.PackID != p.ID() {
		t.Fatalf("registered evaluator denied a member: %+v", d)
	}
	if d := enforcer.Enforce(t.Context(), "org", "model", "BB", "beta"); d.Allowed || d.Reason != "excluded destination" {
		t.Fatalf("registered evaluator missed a block: %+v", d)
	}
}

func TestMembershipWithoutBlockCheck(t *testing.T) {
	doc := strings.Replace(membershipExample, `,"blacklisted_countries":["BB"]`, "", 1)
	doc = strings.Replace(doc, `{"kind":"blacklist","reason":"excluded destination"},`, "", 1)
	p, err := ReadMembership([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	settings := p.DefaultRules()
	if settings.BlacklistedCountries != nil {
		t.Fatal("absent list must stay nil")
	}
	settings.BlacklistedCountries = []Region{"AA"}
	in := EvalContext{ModelRegion: "AA", UpstreamFamily: "beta"}
	if d := p.Evaluate(t.Context(), in, &settings); !d.Allowed {
		t.Fatalf("override introduced an undeclared check: %+v", d)
	}
	if d := new(MembershipPack).Evaluate(t.Context(), in, &settings); d.Allowed {
		t.Fatal("uninitialized evaluator allowed a request")
	}
}
