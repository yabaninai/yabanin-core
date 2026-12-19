package asiapacks

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/reireirei/yabanin/pkg/policy"
)

const (
	externalSG  = "sg_pdpa_mas"
	externalIN  = "in_dpdp_rbi"
	externalID  = "id_pdp"
	externalJP  = "jp_appi"
	externalEnv = "YABANIN_RESIDENCY_ASSETS"
)

// Only package tests run from the checkout supply development fixtures.
func TestMain(m *testing.M) {
	if _, ok := os.LookupEnv(externalEnv); !ok {
		useResidencyFixtures()
	}
	os.Exit(m.Run())
}

func useResidencyFixtures() {
	cwd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	checkout := filepath.Join(cwd, "..", "..", "..")
	if filepath.Join(checkout, "pkg", "policy", "asia_packs") != cwd {
		return
	}
	for _, name := range []string{"external_test.go", filepath.Join(checkout, "go.mod")} {
		if info, err := os.Stat(name); err != nil || !info.Mode().IsRegular() {
			return
		}
	}
	if err := os.Setenv(externalEnv, filepath.Join(checkout, "packs", "residency")); err != nil {
		panic(err)
	}
}

func TestExternalExecutableLocation(t *testing.T) {
	t.Setenv(externalEnv, "")
	assertExternalRejected(t, "", nil)
	if err := os.Unsetenv(externalEnv); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(filepath.Dir(executable), "packs", "residency")
	if got := shippedResidencyDir(os.Executable); got != want {
		t.Fatalf("default location %q, want %q", got, want)
	}
}

func TestExternalExecutableUnavailable(t *testing.T) {
	unavailable := func() (string, error) { return "/unverified/gateway", os.ErrNotExist }
	t.Setenv(externalEnv, "/approved")
	if got := shippedResidencyDir(unavailable); got != "/approved" {
		t.Fatalf("configured location was ignored: %q", got)
	}
	if err := os.Unsetenv(externalEnv); err != nil {
		t.Fatal(err)
	}
	if got := shippedResidencyDir(unavailable); got != "" {
		t.Fatalf("resolved assets after failed executable lookup: %q", got)
	}
}

func TestExternalSnapshots(t *testing.T) {
	sg, in := externalFixture(t, externalSG), externalFixture(t, externalIN)
	id, jp := externalFixture(t, externalID), externalFixture(t, externalJP)
	t.Setenv(externalEnv, externalAssets(t, sg, in, id, jp))
	assertExternalPacks(t, externalLoad(t, "", nil), "EU", "US")

	changed := bytes.Replace(sg, []byte(`"EU"`), []byte(`"US"`), 1)
	t.Setenv(externalEnv, externalAssets(t, nil, in, id, jp))
	dir := externalAssets(t, changed, nil, nil, nil)
	pins := map[string]string{externalSG: externalPin(changed)}
	snapshot := externalLoad(t, dir, pins)
	assertExternalPacks(t, snapshot, "US", "EU")

	t.Setenv(externalEnv, externalAssets(t, nil, nil, id, jp))
	externalWrite(t, dir, externalIN, in)
	pins[externalIN] = externalPin(in)
	assertExternalPacks(t, externalLoad(t, dir, pins), "US", "EU")

	t.Setenv(externalEnv, t.TempDir())
	externalWrite(t, dir, externalID, id)
	externalWrite(t, dir, externalJP, jp)
	pins[externalID] = externalPin(id)
	pins[externalJP] = externalPin(jp)
	assertExternalPacks(t, externalLoad(t, dir, pins), "US", "EU")

	externalWrite(t, dir, externalSG, sg)
	pins[externalSG] = externalPin(sg)
	assertExternalPacks(t, externalLoad(t, dir, pins), "EU", "US")
	assertExternalPacks(t, snapshot, "US", "EU")
}

func TestExternalRejectsConfiguration(t *testing.T) {
	sg, in := externalFixture(t, externalSG), externalFixture(t, externalIN)
	id, jp := externalFixture(t, externalID), externalFixture(t, externalJP)
	t.Setenv(externalEnv, externalAssets(t, sg, in, id, jp))
	dir, pin := externalAssets(t, nil, in, nil, nil), externalPin(in)
	t.Run("directory without pins", func(t *testing.T) { assertExternalRejected(t, dir, nil) })
	badJSON := []byte(`{"defaults":`)
	wrongID := bytes.Replace(in, []byte(`"in_dpdp_rbi"`), []byte(`"sg_pdpa_mas"`), 1)
	wrongRegion := bytes.ReplaceAll(in, []byte(`"IN"`), []byte(`"US"`))
	unknown := bytes.Replace(in, []byte(`"in_dpdp_rbi"`), []byte(`"in_unknown"`), 1)
	externalWrite(t, dir, "in_unknown", unknown)
	for _, tc := range []struct{ name, dir, id, digest string }{
		{"pin without directory", "", externalIN, pin},
		{"relative directory", "../../../packs/residency", externalIN, pin},
		{"unknown pack", dir, "in_unknown", externalPin(unknown)},
		{"empty digest", dir, externalIN, ""},
		{"malformed digest", dir, externalIN, strings.Repeat("z", 64)},
		{"uppercase digest", dir, externalIN, strings.ToUpper(pin)},
		{"raw bytes mismatch", dir, externalIN, externalPin(append([]byte("\n"), in...))},
		{"missing pinned file", t.TempDir(), externalIN, pin},
		{"invalid pinned JSON", externalAssets(t, nil, badJSON, nil, nil), externalIN, externalPin(badJSON)},
		{"wrong pack ID", externalAssets(t, nil, wrongID, nil, nil), externalIN, externalPin(wrongID)},
		{"wrong region", externalAssets(t, nil, wrongRegion, nil, nil), externalIN, externalPin(wrongRegion)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertExternalRejected(t, tc.dir, map[string]string{tc.id: tc.digest})
		})
	}
}

func TestExternalRejectsUnavailableShippedAssets(t *testing.T) {
	sg, in := externalFixture(t, externalSG), externalFixture(t, externalIN)
	id, jp := externalFixture(t, externalID), externalFixture(t, externalJP)
	dir := externalAssets(t, sg, in, id, jp)
	for _, tc := range []struct{ name, assets string }{
		{"changed shipped bytes", externalAssets(t, sg, append([]byte("\n"), in...), id, jp)},
		{"missing shipped file", externalAssets(t, sg, nil, id, jp)},
		{"relative assets", "../../../packs/residency"},
		{"unavailable explicit directory", filepath.Join(t.TempDir(), "absent")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(externalEnv, tc.assets)
			assertExternalRejected(t, "", nil)
			assertExternalRejected(t, dir, map[string]string{externalSG: externalPin(sg)})
		})
	}
}

func TestExternalSelectiveReplacement(t *testing.T) {
	for _, tc := range []struct {
		id, pin string
	}{
		{externalID, "f120fc23fddc4605b005c070431f23f43cb6962333a550f683db24a0bbf363ac"},
		{externalJP, "4fff0116294dbf2715857de8992f60249673c2b37e012be7597f958f6d1b0b5e"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			original := externalFixture(t, tc.id)
			if got := externalPin(original); got != tc.pin {
				t.Fatalf("fixture digest = %s, want %s", got, tc.pin)
			}
			sg, in := externalFixture(t, externalSG), externalFixture(t, externalIN)
			id, jp := externalFixture(t, externalID), externalFixture(t, externalJP)
			shipped := externalAssets(t, sg, in, id, jp)
			t.Setenv(externalEnv, shipped)
			assertExternalPacks(t, externalLoad(t, "", nil), "EU", "US")
			if err := os.Remove(filepath.Join(shipped, tc.id+".json")); err != nil {
				t.Fatal(err)
			}
			assertExternalRejected(t, "", nil)
			externalWrite(t, shipped, tc.id, append([]byte("\n"), original...))
			assertExternalRejected(t, "", nil)

			dir := t.TempDir()
			changed := bytes.Replace(original, []byte(`"openai"`), []byte(`"custom"`), 1)
			externalWrite(t, dir, tc.id, changed)
			assertExternalRejected(t, dir, map[string]string{tc.id: tc.pin})
			snapshot := externalLoad(t, dir, map[string]string{tc.id: externalPin(changed)})
			assertExternalCustomFamily(t, snapshot, tc.id)
			externalWrite(t, shipped, tc.id, original)
			malformed := []byte(`{"pack_id":`)
			externalWrite(t, dir, tc.id, malformed)
			assertExternalRejected(t, dir, map[string]string{tc.id: externalPin(malformed)})
			externalWrite(t, dir, tc.id, sg)
			assertExternalRejected(t, dir, map[string]string{tc.id: externalPin(sg)})
			assertExternalPacks(t, externalLoad(t, "", nil), "EU", "US")
			assertExternalCustomFamily(t, snapshot, tc.id)
		})
	}
}

func assertExternalCustomFamily(t *testing.T, packs []policy.Pack, selected string) {
	t.Helper()
	assertExternalOrder(t, packs)
	for _, pack := range packs {
		id := pack.ID()
		assertExternalDecision(t, pack, pack.Region(), nil, id != selected)
		in := policy.EvalContext{ModelRegion: pack.Region(), UpstreamFamily: "custom"}
		if got := pack.Evaluate(t.Context(), in, nil); got.Allowed != (id == selected) {
			t.Fatalf("selected %s, got %+v for custom family on %s", selected, got, id)
		}
	}
}

func TestExternalConstructorTiming(t *testing.T) {
	for _, tc := range []struct {
		id          string
		region      policy.Region
		eager, zero func() policy.Pack
	}{
		{externalSG, "SG", func() policy.Pack { return NewSingaporePack() }, func() policy.Pack { return &SingaporePack{} }},
		{externalIN, "IN", func() policy.Pack { return NewIndiaPack() }, func() policy.Pack { return &IndiaPack{} }},
		{externalID, "ID", func() policy.Pack { return NewIndonesiaPack() }, func() policy.Pack { return &IndonesiaPack{} }},
		{externalJP, "JP", func() policy.Pack { return NewJapanPack() }, func() policy.Pack { return &JapanPack{} }},
	} {
		t.Run(tc.id, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(externalEnv, dir)
			failed, lazy := tc.eager(), tc.zero()
			externalWrite(t, dir, tc.id, externalFixture(t, tc.id))
			eager := tc.eager()
			assertExternalClosed(t, failed, tc.id, tc.region)
			assertExternalDecision(t, lazy, tc.region, nil, true)
			if err := os.Remove(filepath.Join(dir, tc.id+".json")); err != nil {
				t.Fatal(err)
			}
			assertExternalDecision(t, eager, tc.region, nil, true)
			assertExternalDecision(t, lazy, tc.region, nil, true)
			assertExternalIdentity(t, eager, tc.id, tc.region)
			assertExternalIdentity(t, lazy, tc.id, tc.region)
			assertExternalClosed(t, tc.zero(), tc.id, tc.region)
		})
	}
}

func assertExternalOrder(t *testing.T, packs []policy.Pack) {
	t.Helper()
	if len(packs) != 4 {
		t.Fatalf("got %d packs, want 4", len(packs))
	}
	assertExternalIdentity(t, packs[0], externalSG, "SG")
	assertExternalIdentity(t, packs[1], externalIN, "IN")
	assertExternalIdentity(t, packs[2], externalID, "ID")
	assertExternalIdentity(t, packs[3], externalJP, "JP")
}

func assertExternalPacks(t *testing.T, packs []policy.Pack, sgAllowed, sgDenied policy.Region) {
	t.Helper()
	assertExternalOrder(t, packs)
	assertExternalDecision(t, packs[0], sgAllowed, nil, true)
	assertExternalDecision(t, packs[0], sgDenied, nil, false)
	assertExternalDecision(t, packs[1], "IN", nil, true)
	assertExternalDecision(t, packs[1], "CN", nil, false)
	assertExternalDecision(t, packs[2], "ID", nil, true)
	assertExternalDecision(t, packs[2], "SG", nil, true)
	assertExternalDecision(t, packs[2], "JP", nil, false)
	assertExternalDecision(t, packs[3], "JP", nil, true)
	assertExternalDecision(t, packs[3], "ID", nil, false)
	assertExternalDecision(t, packs[3], "SG", nil, false)
	if got := packs[3].DefaultRules().AllowedJurisdictions; !slices.Equal(got, []policy.Region{"JP"}) {
		t.Fatalf("%s jurisdictions: got %v, want [JP]", externalJP, got)
	}
}

func assertExternalClosed(t *testing.T, pack policy.Pack, id string, region policy.Region) {
	t.Helper()
	assertExternalIdentity(t, pack, id, region)
	in := policy.EvalContext{ModelRegion: region, UpstreamFamily: "openai"}
	override := &policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{region}, AllowedModelFamilies: []string{"openai"},
	}
	want := policy.Decision{PackID: id, Region: region, Reason: "residency pack unavailable"}
	assertMembershipParityDecision(t, "missing asset", pack.Evaluate(t.Context(), in, nil), want)
	assertMembershipParityDecision(t, "missing asset with override", pack.Evaluate(t.Context(), in, override), want)
	assertMembershipParityRules(t, "missing asset", pack.DefaultRules(), policy.ResidencyRule{})
}

func assertExternalIdentity(t *testing.T, pack policy.Pack, id string, region policy.Region) {
	t.Helper()
	if pack.ID() != id || pack.Region() != region {
		t.Fatalf("pack identity: got %s/%s, want %s/%s", pack.ID(), pack.Region(), id, region)
	}
}

func assertExternalDecision(t *testing.T, pack policy.Pack, region policy.Region, override *policy.ResidencyRule, allowed bool) {
	t.Helper()
	got := pack.Evaluate(t.Context(), policy.EvalContext{ModelRegion: region, UpstreamFamily: "openai"}, override)
	if got.Allowed != allowed || got.PackID != pack.ID() || got.Region != pack.Region() || (!allowed && got.Reason == "") {
		t.Fatalf("%s evaluating %s (override=%t): got %+v, want allowed=%t and matching identity", pack.ID(), region, override != nil, got, allowed)
	}
}

func assertExternalRejected(t *testing.T, dir string, pins map[string]string) {
	t.Helper()
	packs, err := LoadResidencyDefaults(dir, pins)
	if err == nil || packs != nil {
		t.Fatalf("got %d packs and error %v, want error and no packs", len(packs), err)
	}
}

func externalLoad(t *testing.T, dir string, pins map[string]string) []policy.Pack {
	t.Helper()
	packs, err := LoadResidencyDefaults(dir, pins)
	if err != nil {
		t.Fatal(err)
	}
	return packs
}

func externalPin(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func externalFixture(t *testing.T, id string) []byte {
	t.Helper()
	return readShippedFixture(t, id+".json")
}

func readShippedFixture(t *testing.T, filename string) []byte {
	t.Helper()
	root, err := os.OpenRoot("../../../packs/residency")
	if err != nil {
		t.Fatal(err)
	}
	data, err := root.ReadFile(filename)
	if closeErr := root.Close(); closeErr != nil {
		t.Error(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func externalAssets(t *testing.T, sg, in, id, jp []byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, data := range map[string][]byte{externalSG: sg, externalIN: in, externalID: id, externalJP: jp} {
		if data != nil {
			externalWrite(t, dir, name, data)
		}
	}
	return dir
}

func externalWrite(t *testing.T, dir, id string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestExternalConcurrentFirstUse(t *testing.T) {
	t.Setenv(externalEnv, externalAssets(t, externalFixture(t, externalSG), nil, nil, nil))
	var pack SingaporePack
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			rules := pack.DefaultRules()
			if len(rules.AllowedJurisdictions) != 2 || rules.AllowedJurisdictions[0] != "SG" {
				t.Errorf("unexpected jurisdictions: %v", rules.AllowedJurisdictions)
				return
			}
			rules.AllowedJurisdictions[0] = "XX"
			if !pack.Evaluate(t.Context(), policy.EvalContext{ModelRegion: "SG", UpstreamFamily: "openai"}, nil).Allowed {
				t.Error("snapshot changed after caller mutation")
			}
		})
	}
	group.Wait()
}
