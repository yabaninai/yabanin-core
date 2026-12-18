package cli

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/policy"
)

const (
	residencyTestAssetsEnv = "YABANIN_RESIDENCY_ASSETS"
	residencyTestDirEnv    = "YABANIN_RESIDENCY_PACK_DIR"
	residencyTestPinsEnv   = "YABANIN_RESIDENCY_PACK_PINS"
	residencyTestSG        = "sg_pdpa_mas"
	residencyTestIN        = "in_dpdp_rbi"
	residencyTestID        = "id_pdp"
	residencyTestJP        = "jp_appi"
)

func TestLoadResidencyPacksDisabled(t *testing.T) {
	t.Setenv(residencyTestAssetsEnv, t.TempDir())
	t.Setenv(residencyTestDirEnv, "")
	t.Setenv(residencyTestPinsEnv, "")
	t.Run("empty", assertResidencyPacksDisabled)
	t.Run("absent", func(t *testing.T) {
		for _, key := range []string{residencyTestDirEnv, residencyTestPinsEnv} {
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
		assertResidencyPacksDisabled(t)
	})
}

func TestLoadResidencyPacksDefaults(t *testing.T) {
	stageResidencyPackAssets(t)
	assertResidencyRegistry(t, requireResidencyPackLoad(t, "", ""))
}

func TestLoadResidencyPacksSelection(t *testing.T) {
	assets := stageResidencyPackAssets(t)
	if err := os.Remove(filepath.Join(assets, residencyTestSG+".json")); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	sg := readResidencyPackFixture(t, residencyTestSG)
	in := readResidencyPackFixture(t, residencyTestIN)
	writeResidencyPackFixture(t, root, residencyTestSG, sg)

	sgPin := residencyPackTestPin(residencyTestSG, sg)
	bothPins := sgPin + "," + residencyPackTestPin(residencyTestIN, in)
	first := requireResidencyPackLoad(t, root, sgPin)
	assertResidencyRegistry(t, first)
	assertResidencyPackLoadFailure(t, root, bothPins, true)

	writeResidencyPackFixture(t, root, residencyTestIN, in)
	assertResidencyRegistry(t, requireResidencyPackLoad(t, root, bothPins))
	allPins := bothPins
	for _, id := range []string{residencyTestID, residencyTestJP} {
		data := readResidencyPackFixture(t, id)
		writeResidencyPackFixture(t, root, id, data)
		allPins += "," + residencyPackTestPin(id, data)
	}
	t.Setenv(residencyTestAssetsEnv, t.TempDir())
	second := requireResidencyPackLoad(t, root, allPins)
	if second == first {
		t.Fatal("startup loads share a registry")
	}
	assertResidencyRegistry(t, second)
	assertResidencyRegistry(t, first)
}

func TestLoadResidencyPacksRejectsInvalidConfig(t *testing.T) {
	stageResidencyPackAssets(t)
	root := t.TempDir()
	sg := readResidencyPackFixture(t, residencyTestSG)
	writeResidencyPackFixture(t, root, residencyTestSG, sg)
	pin := residencyPackTestPin(residencyTestSG, sg)
	for _, tc := range []struct {
		name, dir, pins string
		hasDB           bool
	}{
		{"no database", root, pin, false},
		{"missing root", filepath.Join(root, "missing"), pin, true},
		{"root is a file", filepath.Join(root, residencyTestSG+".json"), pin, true},
		{"relative root", filepath.Join("..", "..", "packs", "residency"), pin, true},
		{"pins without root", "", pin, true},
		{"root without pins", root, "", true},
		{"malformed pin", root, residencyTestSG + "=not-a-digest", true},
		{"duplicate pins", root, pin + "," + pin, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertResidencyPackLoadFailure(t, tc.dir, tc.pins, tc.hasDB)
		})
	}
}

func TestLoadResidencyPacksRejectsInvalidDocument(t *testing.T) {
	stageResidencyPackAssets(t)
	sg := readResidencyPackFixture(t, residencyTestSG)
	in := readResidencyPackFixture(t, residencyTestIN)
	const unknown = "unknown_pack"
	for _, tc := range []struct {
		name, id    string
		data        []byte
		pinnedBytes []byte
	}{
		{"digest mismatch", residencyTestSG, append(bytes.Clone(sg), ' '), sg},
		{"malformed JSON", residencyTestSG, []byte(`{"pack_id":`), nil},
		{"malformed JP", residencyTestJP, []byte(`{"region":`), nil},
		{"ID substituted with JP", residencyTestID, readResidencyPackFixture(t, residencyTestJP), nil},
		{"wrong region", residencyTestSG, bytes.Replace(in, []byte(`"in_dpdp_rbi"`), []byte(`"sg_pdpa_mas"`), 1), nil},
		{"unknown ID", unknown, bytes.Replace(sg, []byte(`"sg_pdpa_mas"`), []byte(`"unknown_pack"`), 1), nil},
		{"mismatched file ID", residencyTestSG, bytes.Replace(sg, []byte(`"sg_pdpa_mas"`), []byte(`"in_dpdp_rbi"`), 1), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeResidencyPackFixture(t, root, tc.id, tc.data)
			pinnedBytes := tc.pinnedBytes
			if pinnedBytes == nil {
				pinnedBytes = tc.data
			}
			assertResidencyPackLoadFailure(t, root, residencyPackTestPin(tc.id, pinnedBytes), true)
		})
	}
}

func TestLoadResidencyPacksRejectsInvalidAssets(t *testing.T) {
	for _, id := range residencyTestIDs {
		t.Run("missing "+id, func(t *testing.T) {
			root := stageResidencyPackAssets(t)
			if err := os.Remove(filepath.Join(root, id+".json")); err != nil {
				t.Fatal(err)
			}
			assertResidencyPackLoadFailure(t, "", "", true)
		})
		t.Run("tampered "+id, func(t *testing.T) {
			root := stageResidencyPackAssets(t)
			original := readResidencyPackFixture(t, id)
			writeResidencyPackFixture(t, root, id, append(original, ' '))
			assertResidencyPackLoadFailure(t, "", "", true)
		})
	}
}

func TestLoadResidencyPacksPartialOverrideRequiresDefault(t *testing.T) {
	root := t.TempDir()
	for _, id := range residencyTestIDs {
		writeResidencyPackFixture(t, root, id, readResidencyPackFixture(t, id))
	}
	for _, tc := range []struct{ selected, missing string }{
		{residencyTestSG, residencyTestIN}, {residencyTestIN, residencyTestSG},
		{residencyTestID, residencyTestJP}, {residencyTestJP, residencyTestID},
	} {
		t.Run("missing "+tc.missing, func(t *testing.T) {
			assets := stageResidencyPackAssets(t)
			if err := os.Remove(filepath.Join(assets, tc.missing+".json")); err != nil {
				t.Fatal(err)
			}
			pin := residencyPackTestPin(tc.selected, readResidencyPackFixture(t, tc.selected))
			assertResidencyPackLoadFailure(t, root, pin, true)
		})
	}
}

var residencyTestIDs = [...]string{residencyTestSG, residencyTestIN, residencyTestID, residencyTestJP}

func stageResidencyPackAssets(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, id := range residencyTestIDs {
		writeResidencyPackFixture(t, root, id, readResidencyPackFixture(t, id))
	}
	t.Setenv(residencyTestAssetsEnv, root)
	return root
}

func residencyFixtureRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	return root
}

func readResidencyPackFixture(t *testing.T, id string) []byte {
	t.Helper()
	data, err := residencyFixtureRoot(t, "../../packs/residency").ReadFile(id + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func writeResidencyPackFixture(t *testing.T, root, id string, data []byte) {
	t.Helper()
	if err := residencyFixtureRoot(t, root).WriteFile(id+".json", data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func residencyPackTestPin(id string, data []byte) string {
	return fmt.Sprintf("%s=%x", id, sha256.Sum256(data))
}

func assertResidencyPacksDisabled(t *testing.T) {
	t.Helper()
	registry, err := loadResidencyPacks(config.Gateway{}, false)
	if registry != nil || err != nil {
		t.Errorf("loadResidencyPacks without a database = (%p, %v), want (nil, nil)", registry, err)
	}
}

func assertResidencyPackLoadFailure(t *testing.T, root, pins string, hasDB bool) {
	t.Helper()
	t.Setenv(residencyTestDirEnv, root)
	t.Setenv(residencyTestPinsEnv, pins)
	registry, err := loadResidencyPacks(config.Gateway{}, hasDB)
	if registry != nil || err == nil {
		t.Fatalf("loadResidencyPacks = (%p, %v), want (nil, error)", registry, err)
	}
}

func requireResidencyPackLoad(t *testing.T, root, pins string) *policy.Registry {
	t.Helper()
	t.Setenv(residencyTestDirEnv, root)
	t.Setenv(residencyTestPinsEnv, pins)
	registry, err := loadResidencyPacks(config.Gateway{}, true)
	if err != nil || registry == nil {
		t.Fatalf("loadResidencyPacks = (%p, %v), want (non-nil registry, nil)", registry, err)
	}
	return registry
}

func assertResidencyRegistry(t *testing.T, registry *policy.Registry) {
	t.Helper()
	if got := len(registry.List()); got != 4 {
		t.Errorf("startup registry contains %d packs, want 4", got)
	}
	for region, id := range map[policy.Region]string{
		"SG": residencyTestSG, "IN": residencyTestIN, "ID": residencyTestID, "JP": residencyTestJP,
	} {
		pack := registry.Get(region)
		selected, ok := pack.(*policy.MembershipPack)
		if !ok || selected == nil {
			t.Fatalf("pack for %s has type %T, want non-nil *policy.MembershipPack", region, pack)
		}
		if selected.ID() != id || selected.Version() != "1" {
			t.Errorf("pack for %s has ID %q and version %q, want %q and version 1", region, selected.ID(), selected.Version(), id)
		}
	}
}
