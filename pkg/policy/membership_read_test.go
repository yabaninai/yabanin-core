package policy

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

const membershipReadFixture = `{"schema_version":"policy.membership.v1","pack_id":"sample","pack_version":"1","region":"AA",
"defaults":{"allowed_jurisdictions":["AA"],"allowed_model_families":["alpha"],"data_residency":"AA","cross_border_allowed":false,"blacklisted_countries":["ZZ"]},
"checks":[{"kind":"blacklist","reason":"blocked"},{"kind":"jurisdiction","reason":"wrong location"},{"kind":"family","reason":"wrong group"}]}`

func TestReadMembershipValid(t *testing.T) {
	withoutBlacklist := strings.NewReplacer(`,"blacklisted_countries":["ZZ"]`, "", `{"kind":"blacklist","reason":"blocked"},`, "")
	for _, tc := range []struct {
		name, raw string
		blacklist []Region
	}{
		{"with blacklist", membershipReadFixture, []Region{"ZZ"}},
		{"without blacklist", withoutBlacklist.Replace(membershipReadFixture), nil},
		{"at raw limit", membershipReadFixture + strings.Repeat(" ", (64<<10)-len(membershipReadFixture)), []Region{"ZZ"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := ReadMembership([]byte(tc.raw))
			if err != nil || p == nil {
				t.Fatalf("ReadMembership = %v, %v", p, err)
			}
			want := ResidencyRule{AllowedJurisdictions: []Region{"AA"}, AllowedModelFamilies: []string{"alpha"},
				DataResidency: "AA", BlacklistedCountries: tc.blacklist}
			if p.ID() != "sample" || p.Region() != "AA" || !reflect.DeepEqual(p.DefaultRules(), want) {
				t.Errorf("pack = %q/%q, defaults = %+v", p.ID(), p.Region(), p.DefaultRules())
			}
		})
	}
}

func TestReadMembershipRejects(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"duplicate field", `"pack_id":"sample"`, `"pack_id":"sample","pack_id":"sample"`},
		{"escaped duplicate", `"region":"AA"`, `"region":"AA","reg\u0069on":"AA"`},
		{"unsupported schema", "membership.v1", "membership.v2"},
		{"invalid identity", "sample", "local/sample"},
		{"invalid revision", `"pack_version":"1"`, `"pack_version":""`},
		{"invalid region", `"region":"AA"`, `"region":"aa"`},
		{"invalid data residency", `"data_residency":"AA"`, `"data_residency":"AAA"`},
		{"empty reason", "wrong group", ""},
		{"control in reason", "wrong group", `bad\nline`},
		{"invalid UTF-8", "wrong group", "bad\xff"},
		{"oversized reason", "wrong group", strings.Repeat("x", 513)},
		{"bad model family", "alpha", "a b"},
		{"null blocked list", `["ZZ"]`, `null`},
		{"empty blocked list", `["ZZ"]`, `[]`},
		{"duplicate default", `"data_residency":"AA"`, `"data_residency":"AA","data_residency":"AA"`},
		{"duplicate check field", `"kind":"family"`, `"kind":"family","kind":"family"`},
		{"malformed", `"checks":[`, `"checks"[`},
		{"trailing JSON", `"wrong group"}]}`, `"wrong group"}]} {}`},
		{"alias", `"pack_id"`, `"PACK_ID"`},
		{"unknown field", `"reason":"blocked"`, `"reason":"blocked","extra":true`},
		{"null boolean", `"cross_border_allowed":false`, `"cross_border_allowed":null`},
		{"null list item", `["AA"]`, `[null]`},
		{"empty jurisdiction list", `["AA"]`, `[]`},
		{"duplicate jurisdiction", `["AA"]`, `["AA","AA"]`},
		{"duplicate family", `["alpha"]`, `["alpha","alpha"]`},
		{"duplicate blacklist entry", `["ZZ"]`, `["ZZ","ZZ"]`},
		{"missing pack ID", `"pack_id":"sample",`, ""},
		{"missing boolean", `"cross_border_allowed":false,`, ""},
		{"missing jurisdiction check", `{"kind":"jurisdiction","reason":"wrong location"},`, ""},
		{"missing blacklist check", `{"kind":"blacklist","reason":"blocked"},`, ""},
		{"missing blacklist list", `,"blacklisted_countries":["ZZ"]`, ""},
		{"unknown check kind", `"kind":"family"`, `"kind":"other"`},
		{"duplicate check kind", `{"kind":"family","reason":"wrong group"}`, `{"kind":"jurisdiction","reason":"other"}`},
		{"over raw limit", membershipReadFixture, membershipReadFixture + strings.Repeat(" ", (64<<10)+1-len(membershipReadFixture))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := strings.Replace(membershipReadFixture, tc.from, tc.to, 1)
			if doc == membershipReadFixture {
				t.Fatal("mutation did not change the document")
			}
			if p, err := ReadMembership([]byte(doc)); p != nil || err == nil {
				t.Fatalf("ReadMembership = %v, %v; want nil pack and error", p, err)
			}
		})
	}
}

func TestReadMembershipListLimit(t *testing.T) {
	items := make([]string, 257)
	for i := range items {
		items[i] = fmt.Sprintf(`"family-%d"`, i)
	}
	for _, n := range []int{256, 257} {
		doc := strings.Replace(membershipReadFixture, `"alpha"`, strings.Join(items[:n], ","), 1)
		p, err := ReadMembership([]byte(doc))
		if (err == nil) != (n == 256) || (p != nil) != (n == 256) {
			t.Fatalf("%d entries: pack present=%t err=%v", n, p != nil, err)
		}
	}
}
