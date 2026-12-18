package asiapacks

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/reireirei/yabanin/pkg/policy"
)

const (
	externalSG  = "sg_pdpa_mas"
	externalIN  = "in_dpdp_rbi"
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
	if got := shippedResidencyDir(); got != want {
		t.Fatalf("default location %q, want %q", got, want)
	}
}

func TestExternalSnapshots(t *testing.T) {
	sg, in := externalFixture(t, externalSG), externalFixture(t, externalIN)
	t.Setenv(externalEnv, externalAssets(t, sg, in))
	assertExternalPair(t, externalLoad(t, "", nil), "EU", "US")

	changed := bytes.Replace(sg, []byte(`"EU"`), []byte(`"US"`), 1)
	t.Setenv(externalEnv, externalAssets(t, nil, in))
	dir := externalAssets(t, changed, nil)
	pins := map[string]string{externalSG: externalPin(changed)}
	snapshot := externalLoad(t, dir, pins)
	assertExternalPair(t, snapshot, "US", "EU")

	t.Setenv(externalEnv, t.TempDir())
	externalWrite(t, dir, externalIN, in)
	pins[externalIN] = externalPin(in)
	assertExternalPair(t, externalLoad(t, dir, pins), "US", "EU")

	externalWrite(t, dir, externalSG, sg)
	pins[externalSG] = externalPin(sg)
	assertExternalPair(t, externalLoad(t, dir, pins), "EU", "US")
	assertExternalPair(t, snapshot, "US", "EU")
}

func TestExternalRejectsConfiguration(t *testing.T) {
	sg, in := externalFixture(t, externalSG), externalFixture(t, externalIN)
	t.Setenv(externalEnv, externalAssets(t, sg, in))
	dir, pin := externalAssets(t, nil, in), externalPin(in)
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
		{"invalid pinned JSON", externalAssets(t, nil, badJSON), externalIN, externalPin(badJSON)},
		{"wrong pack ID", externalAssets(t, nil, wrongID), externalIN, externalPin(wrongID)},
		{"wrong region", externalAssets(t, nil, wrongRegion), externalIN, externalPin(wrongRegion)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertExternalRejected(t, tc.dir, map[string]string{tc.id: tc.digest})
		})
	}
}

func TestExternalRejectsUnavailableShippedAssets(t *testing.T) {
	sg, in := externalFixture(t, externalSG), externalFixture(t, externalIN)
	dir := externalAssets(t, sg, nil)
	for _, tc := range []struct{ name, assets string }{
		{"changed shipped bytes", externalAssets(t, sg, append([]byte("\n"), in...))},
		{"missing shipped file", dir},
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

func TestExternalConstructorTiming(t *testing.T) {
	for _, tc := range []struct {
		id          string
		region      policy.Region
		eager, zero func() policy.Pack
	}{
		{externalSG, "SG", func() policy.Pack { return NewSingaporePack() }, func() policy.Pack { return &SingaporePack{} }},
		{externalIN, "IN", func() policy.Pack { return NewIndiaPack() }, func() policy.Pack { return &IndiaPack{} }},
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
			assertExternalClosed(t, tc.zero(), tc.id, tc.region)
		})
	}
}

func assertExternalPair(t *testing.T, packs []policy.Pack, sgAllowed, sgDenied policy.Region) {
	t.Helper()
	if len(packs) != 2 {
		t.Fatalf("got %d packs, want 2", len(packs))
	}
	assertExternalIdentity(t, packs[0], externalSG, "SG")
	assertExternalIdentity(t, packs[1], externalIN, "IN")
	assertExternalDecision(t, packs[0], sgAllowed, nil, true)
	assertExternalDecision(t, packs[0], sgDenied, nil, false)
	assertExternalDecision(t, packs[1], "IN", nil, true)
	assertExternalDecision(t, packs[1], "CN", nil, false)
}

func assertExternalClosed(t *testing.T, pack policy.Pack, id string, region policy.Region) {
	t.Helper()
	assertExternalIdentity(t, pack, id, region)
	assertExternalDecision(t, pack, region, &policy.ResidencyRule{
		AllowedJurisdictions: []policy.Region{region}, AllowedModelFamilies: []string{"openai"},
	}, false)
	assertExternalDecision(t, pack, region, nil, false)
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
	data, err := os.ReadFile("../../../packs/residency/" + id + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func externalAssets(t *testing.T, sg, in []byte) string {
	t.Helper()
	dir := t.TempDir()
	for id, data := range map[string][]byte{externalSG: sg, externalIN: in} {
		if data != nil {
			externalWrite(t, dir, id, data)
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
	t.Setenv(externalEnv, externalAssets(t, externalFixture(t, externalSG), nil))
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
