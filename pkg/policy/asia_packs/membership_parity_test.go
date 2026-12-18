package asiapacks

import (
	"context"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/reireirei/yabanin/pkg/policy"
)

func TestMembershipLegacyParity(t *testing.T) {
	t.Run("sg_pdpa_mas", func(t *testing.T) {
		assertSingaporeMembership(t, readMembershipFixture(t, "sg_pdpa_mas.json"))
	})
	t.Run("in_dpdp_rbi", func(t *testing.T) {
		assertIndiaMembership(t, readMembershipFixture(t, "in_dpdp_rbi.json"))
	})
	t.Run("id_pdp", func(t *testing.T) {
		assertIndonesiaMembership(t, readMembershipFixture(t, "id_pdp.json"))
	})
	t.Run("jp_appi", func(t *testing.T) {
		assertJapanMembership(t, readMembershipFixture(t, "jp_appi.json"))
	})
}

func TestMembershipConstructorParity(t *testing.T) {
	t.Run("sg_pdpa_mas", func(t *testing.T) {
		assertSingaporeMembership(t, NewSingaporePack())
	})
	t.Run("in_dpdp_rbi", func(t *testing.T) {
		assertIndiaMembership(t, NewIndiaPack())
	})
	t.Run("id_pdp", func(t *testing.T) {
		assertIndonesiaMembership(t, NewIndonesiaPack())
	})
	t.Run("jp_appi", func(t *testing.T) {
		assertJapanMembership(t, NewJapanPack())
	})
}

func readMembershipFixture(t *testing.T, filename string) policy.Pack {
	t.Helper()
	data, err := os.ReadFile("../../../packs/residency/" + filename)
	if err != nil {
		t.Fatal(err)
	}
	pack, err := policy.ReadMembership(data)
	if err != nil {
		t.Fatalf("read %s: %v", filename, err)
	}
	return pack
}

func assertSingaporeMembership(t *testing.T, pack policy.Pack) {
	t.Helper()
	assertMembershipLegacyParity(t, pack, "sg_pdpa_mas", "SG", policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"SG", "EU"},
		AllowedModelFamilies: []string{"openai", "azure-openai", "anthropic", "sovereign_sg", "open_weights"},
		DataResidency:        "SG",
		CrossBorderAllowed:   true,
		BlacklistedCountries: nil,
	}, singaporeIndiaCases("SG"), func(tc membershipParityCase) policy.Decision { return tc.first })
}

func assertIndiaMembership(t *testing.T, pack policy.Pack) {
	t.Helper()
	assertMembershipLegacyParity(t, pack, "in_dpdp_rbi", "IN", policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"IN", "SG"},
		AllowedModelFamilies: []string{"openai", "azure-openai", "anthropic", "sovereign_in", "open_weights"},
		DataResidency:        "IN",
		CrossBorderAllowed:   true,
		BlacklistedCountries: []policy.Region{"CN"},
	}, singaporeIndiaCases("IN"), func(tc membershipParityCase) policy.Decision { return tc.second })
}

func assertIndonesiaMembership(t *testing.T, pack policy.Pack) {
	t.Helper()
	assertMembershipLegacyParity(t, pack, "id_pdp", "ID", policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"ID", "SG"},
		AllowedModelFamilies: []string{"openai", "azure-openai", "anthropic", "sovereign_id", "open_weights"},
		DataResidency:        "ID",
		CrossBorderAllowed:   true,
	}, indonesiaJapanCases("ID"), func(tc membershipParityCase) policy.Decision { return tc.first })
}

func assertJapanMembership(t *testing.T, pack policy.Pack) {
	t.Helper()
	assertMembershipLegacyParity(t, pack, "jp_appi", "JP", policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"JP"},
		AllowedModelFamilies: []string{"openai", "azure-openai", "anthropic", "sovereign_jp", "open_weights"},
		DataResidency:        "JP",
		CrossBorderAllowed:   false,
	}, indonesiaJapanCases("JP"), func(tc membershipParityCase) policy.Decision { return tc.second })
}

type membershipParityCase struct {
	name          string
	region        policy.Region
	family        string
	override      *policy.ResidencyRule
	first, second policy.Decision
}

func singaporeIndiaCases(home policy.Region) []membershipParityCase {
	const (
		sgJurisdiction = "model upstream region not in PDPA/MAS allowed jurisdictions"
		inJurisdiction = "model upstream region not in DPDP/RBI allowed jurisdictions"
		sgFamily       = "model family not whitelisted for SG pack"
		inFamily       = "model family not whitelisted for IN pack"
		// Historical response text, independent of any current restriction.
		blocked = "model upstream region is on the DPDP government blacklist"
	)
	allow := policy.Decision{Allowed: true}
	deny := func(reason, violation string) policy.Decision {
		return policy.Decision{Reason: reason, Violations: []string{violation}}
	}
	empty := &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{}, AllowedModelFamilies: []string{}, BlacklistedCountries: []policy.Region{}}
	nilFamily := &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{home}}
	emptyFamily := &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{home}, AllowedModelFamilies: []string{}}
	overlap := &policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"CN", "US"}, AllowedModelFamilies: []string{"openai"},
		BlacklistedCountries: []policy.Region{"CN", "SG"},
	}
	substitute := &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"openai"}}
	droppedList := &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{"CN"}, AllowedModelFamilies: []string{"openai"}}
	emptyDrop := &policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"CN"}, AllowedModelFamilies: []string{"openai"},
		BlacklistedCountries: []policy.Region{},
	}
	newList := &policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"CN", "US"}, AllowedModelFamilies: []string{"openai"},
		BlacklistedCountries: []policy.Region{"US"},
	}
	return []membershipParityCase{
		{"sg", "SG", "openai", nil, allow, allow},
		{"eu", "EU", "openai", nil, allow, deny(inJurisdiction, "jurisdiction:EU")},
		{"in", "IN", "openai", nil, deny(sgJurisdiction, "jurisdiction:IN"), allow},
		{"us", "US", "openai", nil, deny(sgJurisdiction, "jurisdiction:US"), deny(inJurisdiction, "jurisdiction:US")},
		{"cn", "CN", "openai", nil, deny(sgJurisdiction, "jurisdiction:CN"), deny(blocked, "blacklist:CN")},
		{"wrong-family", home, "unknown", nil, deny(sgFamily, "family:unknown"), deny(inFamily, "family:unknown")},
		{"both", "US", "unknown", nil, deny(sgJurisdiction, "jurisdiction:US"), deny(inJurisdiction, "jurisdiction:US")},
		{"blocked-and-both", "CN", "unknown", nil, deny(sgJurisdiction, "jurisdiction:CN"), deny(blocked, "blacklist:CN")},
		{"lower-region", "sg", "openai", nil, deny(sgJurisdiction, "jurisdiction:sg"), deny(inJurisdiction, "jurisdiction:sg")},
		{"lower-blacklist", "cn", "openai", nil, deny(sgJurisdiction, "jurisdiction:cn"), deny(inJurisdiction, "jurisdiction:cn")},
		{"mixed-family", home, "OpenAI", nil, deny(sgFamily, "family:OpenAI"), deny(inFamily, "family:OpenAI")},
		{"space-family", home, "openai ", nil, deny(sgFamily, "family:openai "), deny(inFamily, "family:openai ")},
		{"blank", "", "", nil, deny(sgJurisdiction, "jurisdiction:"), deny(inJurisdiction, "jurisdiction:")},
		{"zero-override", home, "openai", &policy.ResidencyRule{}, deny(sgJurisdiction, "jurisdiction:SG"), deny(inJurisdiction, "jurisdiction:IN")},
		{"empty-override", home, "openai", empty, deny(sgJurisdiction, "jurisdiction:SG"), deny(inJurisdiction, "jurisdiction:IN")},
		{"nil-family", home, "openai", nilFamily, deny(sgFamily, "family:openai"), deny(inFamily, "family:openai")},
		{"empty-family", home, "openai", emptyFamily, deny(sgFamily, "family:openai"), deny(inFamily, "family:openai")},
		{"overlap-allowed-blocked", "CN", "openai", overlap, allow, deny(blocked, "blacklist:CN")},
		{"overlap-bad-family", "CN", "unknown", overlap, deny(sgFamily, "family:unknown"), deny(blocked, "blacklist:CN")},
		{"overlap-both-invalid", "SG", "unknown", overlap, deny(sgJurisdiction, "jurisdiction:SG"), deny(blocked, "blacklist:SG")},
		{"substitute-allow", "US", "openai", substitute, allow, allow},
		{"substitute-no-inherit", home, "openai", substitute, deny(sgJurisdiction, "jurisdiction:SG"), deny(inJurisdiction, "jurisdiction:IN")},
		{"substitute-family", "US", "anthropic", substitute, deny(sgFamily, "family:anthropic"), deny(inFamily, "family:anthropic")},
		{"dropped-list", "CN", "openai", droppedList, allow, allow},
		{"empty-drop", "CN", "openai", emptyDrop, allow, allow},
		{"new-list-allowed", "CN", "openai", newList, allow, allow},
		{"new-list-blocked", "US", "openai", newList, allow, deny(blocked, "blacklist:US")},
		{"restore-home", home, "openai", nil, allow, allow},
		{"restore-us", "US", "openai", nil, deny(sgJurisdiction, "jurisdiction:US"), deny(inJurisdiction, "jurisdiction:US")},
		{"restore-cn", "CN", "openai", nil, deny(sgJurisdiction, "jurisdiction:CN"), deny(blocked, "blacklist:CN")},
		{"family-azure-openai", home, "azure-openai", nil, allow, allow},
		{"family-anthropic", home, "anthropic", nil, allow, allow},
		{"family-sovereign_sg", home, "sovereign_sg", nil, allow, deny(inFamily, "family:sovereign_sg")},
		{"family-sovereign_in", home, "sovereign_in", nil, deny(sgFamily, "family:sovereign_in"), allow},
		{"family-open_weights", home, "open_weights", nil, allow, allow},
	}
}

func indonesiaJapanCases(home policy.Region) []membershipParityCase {
	const (
		idJurisdiction = "model upstream region not in UU PDP allowed jurisdictions"
		jpJurisdiction = "model upstream region not in APPI allowed jurisdictions"
		idFamily       = "model family not whitelisted for ID pack"
		jpFamily       = "model family not whitelisted for JP pack"
	)
	allow := policy.Decision{Allowed: true}
	deny := func(reason, violation string) policy.Decision {
		return policy.Decision{Reason: reason, Violations: []string{violation}}
	}
	empty := &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{}, AllowedModelFamilies: []string{}}
	nilFamily := &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{home}}
	emptyFamily := &policy.ResidencyRule{AllowedJurisdictions: []policy.Region{home}, AllowedModelFamilies: []string{}}
	replacement := &policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{"US"}, AllowedModelFamilies: []string{"custom"},
		BlacklistedCountries: []policy.Region{"US"},
	}
	return []membershipParityCase{
		{"id", "ID", "openai", nil, allow, deny(jpJurisdiction, "jurisdiction:ID")},
		{"jp", "JP", "openai", nil, deny(idJurisdiction, "jurisdiction:JP"), allow},
		{"sg", "SG", "openai", nil, allow, deny(jpJurisdiction, "jurisdiction:SG")},
		{"cn", "CN", "openai", nil, deny(idJurisdiction, "jurisdiction:CN"), deny(jpJurisdiction, "jurisdiction:CN")},
		{"both", "US", "unknown", nil, deny(idJurisdiction, "jurisdiction:US"), deny(jpJurisdiction, "jurisdiction:US")},
		{"lower-id", "id", "openai", nil, deny(idJurisdiction, "jurisdiction:id"), deny(jpJurisdiction, "jurisdiction:id")},
		{"lower-jp", "jp", "openai", nil, deny(idJurisdiction, "jurisdiction:jp"), deny(jpJurisdiction, "jurisdiction:jp")},
		{"mixed-family", home, "OpenAI", nil, deny(idFamily, "family:OpenAI"), deny(jpFamily, "family:OpenAI")},
		{"space-family", home, "openai ", nil, deny(idFamily, "family:openai "), deny(jpFamily, "family:openai ")},
		{"blank", "", "", nil, deny(idJurisdiction, "jurisdiction:"), deny(jpJurisdiction, "jurisdiction:")},
		{"blank-family", home, "", nil, deny(idFamily, "family:"), deny(jpFamily, "family:")},
		{"zero-override", home, "openai", &policy.ResidencyRule{}, deny(idJurisdiction, "jurisdiction:ID"), deny(jpJurisdiction, "jurisdiction:JP")},
		{"empty-override", home, "openai", empty, deny(idJurisdiction, "jurisdiction:ID"), deny(jpJurisdiction, "jurisdiction:JP")},
		{"nil-family", home, "openai", nilFamily, deny(idFamily, "family:openai"), deny(jpFamily, "family:openai")},
		{"empty-family", home, "openai", emptyFamily, deny(idFamily, "family:openai"), deny(jpFamily, "family:openai")},
		{"ignore-blacklist", "US", "custom", replacement, allow, allow},
		{"replacement-jurisdiction", home, "custom", replacement, deny(idJurisdiction, "jurisdiction:ID"), deny(jpJurisdiction, "jurisdiction:JP")},
		{"replacement-family", "US", "openai", replacement, deny(idFamily, "family:openai"), deny(jpFamily, "family:openai")},
		{"restore-home", home, "openai", nil, allow, allow},
		{"restore-us", "US", "custom", nil, deny(idJurisdiction, "jurisdiction:US"), deny(jpJurisdiction, "jurisdiction:US")},
		{"family-azure-openai", home, "azure-openai", nil, allow, allow},
		{"family-anthropic", home, "anthropic", nil, allow, allow},
		{"family-sovereign_id", home, "sovereign_id", nil, allow, deny(jpFamily, "family:sovereign_id")},
		{"family-sovereign_jp", home, "sovereign_jp", nil, deny(idFamily, "family:sovereign_jp"), allow},
		{"family-open_weights", home, "open_weights", nil, allow, allow},
	}
}

func assertMembershipLegacyParity(t *testing.T, pack policy.Pack, id string, region policy.Region, rules policy.ResidencyRule, cases []membershipParityCase, expected func(membershipParityCase) policy.Decision) {
	t.Helper()
	if got := pack.ID(); got != id {
		t.Fatalf("pack ID: got %q, want %q", got, id)
	}
	if got := pack.Region(); got != region {
		t.Fatalf("pack region: got %q, want %q", got, region)
	}
	registry := policy.NewRegistry()
	enforcer := policy.NewEnforcer(registry, func(context.Context, string) policy.Region { return region }, nil, nil)
	assertMembershipParityDecision(t, "empty registry", enforcer.Enforce(t.Context(), "synthetic", "test", region, "openai"), policy.Decision{
		Region: region,
		PackID: "missing",
		Reason: "no policy pack registered for regulated region",
	})
	registry.Register(pack)
	assertMembershipRulesIsolation(t, pack, rules)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := expected(tc)
			want.Region, want.PackID = region, id
			assertMembershipParityCase(t, pack, enforcer, tc, want)
		})
	}
	assertMembershipParityRules(t, "after overrides", pack.DefaultRules(), rules)
}

func assertMembershipRulesIsolation(t *testing.T, pack policy.Pack, want policy.ResidencyRule) {
	t.Helper()
	first := pack.DefaultRules()
	assertMembershipParityRules(t, "initial rules", first, want)
	second := pack.DefaultRules()
	for i := range first.AllowedJurisdictions {
		first.AllowedJurisdictions[i] = "XX"
	}
	for i := range first.AllowedModelFamilies {
		first.AllowedModelFamilies[i] = "mutated-family"
	}
	for i := range first.BlacklistedCountries {
		first.BlacklistedCountries[i] = "XX"
	}
	assertMembershipParityRules(t, "previous rules after mutation", second, want)
	assertMembershipParityRules(t, "fresh rules after mutation", pack.DefaultRules(), want)
}

func assertMembershipParityCase(t *testing.T, pack policy.Pack, enforcer *policy.Enforcer, tc membershipParityCase, want policy.Decision) {
	t.Helper()
	in := policy.EvalContext{
		OrgID:          "synthetic",
		ModelRequested: "test",
		ModelRegion:    tc.region,
		UpstreamFamily: tc.family,
	}
	var original policy.ResidencyRule
	if tc.override != nil {
		original = *tc.override
		original.AllowedJurisdictions = slices.Clone(original.AllowedJurisdictions)
		original.AllowedModelFamilies = slices.Clone(original.AllowedModelFamilies)
		original.BlacklistedCountries = slices.Clone(original.BlacklistedCountries)
	}
	first := pack.Evaluate(t.Context(), in, tc.override)
	assertMembershipParityDecision(t, "direct", first, want)
	second := pack.Evaluate(t.Context(), in, tc.override)
	assertMembershipParityDecision(t, "repeat", second, want)
	for i := range first.Violations {
		first.Violations[i] = "mutated-violation"
	}
	assertMembershipParityDecision(t, "previous decision after mutation", second, want)
	assertMembershipParityDecision(t, "fresh decision after mutation", pack.Evaluate(t.Context(), in, tc.override), want)
	if tc.override != nil {
		assertMembershipParityRules(t, "caller override", *tc.override, original)
	} else {
		assertMembershipParityDecision(t, "enforced", enforcer.Enforce(t.Context(), in.OrgID, in.ModelRequested, in.ModelRegion, in.UpstreamFamily), want)
	}
}

func assertMembershipParityDecision(t *testing.T, stage string, got, want policy.Decision) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s decision: got %#v, want %#v", stage, got, want)
	}
}

func assertMembershipParityRules(t *testing.T, stage string, got, want policy.ResidencyRule) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s rules: got %#v, want %#v", stage, got, want)
	}
}
