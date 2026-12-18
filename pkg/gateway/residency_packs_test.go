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
	residencyTestDirEnv  = "YABANIN_RESIDENCY_PACK_DIR"
	residencyTestPinsEnv = "YABANIN_RESIDENCY_PACK_PINS"
	residencyTestSG      = "sg_pdpa_mas"
	residencyTestIN      = "in_dpdp_rbi"
)

func TestLoadResidencyPacksDisabled(t *testing.T) {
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

func TestLoadResidencyPacksSelection(t *testing.T) {
	root := t.TempDir()
	sg := readResidencyPackFixture(t, residencyTestSG)
	in := readResidencyPackFixture(t, residencyTestIN)
	writeResidencyPackFixture(t, root, residencyTestSG, sg)
	writeResidencyPackFixture(t, root, residencyTestIN, in)

	sgPin := residencyPackTestPin(residencyTestSG, sg)
	sgOnly := map[policy.Region]string{"SG": residencyTestSG}
	first := requireResidencyPackLoad(t, root, sgPin)
	assertResidencyPackSelection(t, first, sgOnly)
	if first.Get("IN") == nil {
		t.Fatal("unselected IN pack is missing from the startup registry")
	}

	second := requireResidencyPackLoad(t, root, sgPin+","+residencyPackTestPin(residencyTestIN, in))
	if second == first {
		t.Fatal("startup loads share a registry")
	}
	assertResidencyPackSelection(t, second, map[policy.Region]string{"SG": residencyTestSG, "IN": residencyTestIN})
	assertResidencyPackSelection(t, first, sgOnly)
}

func TestLoadResidencyPacksRejectsInvalidConfig(t *testing.T) {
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

func TestLoadResidencyPacksMissingSecondFile(t *testing.T) {
	root := t.TempDir()
	in := readResidencyPackFixture(t, residencyTestIN)
	sg := readResidencyPackFixture(t, residencyTestSG)
	writeResidencyPackFixture(t, root, residencyTestIN, in)
	sgPin := residencyPackTestPin(residencyTestSG, sg)
	assertResidencyPackLoadFailure(t, root, residencyPackTestPin(residencyTestIN, in)+","+sgPin, true)

	writeResidencyPackFixture(t, root, residencyTestSG, sg)
	registry := requireResidencyPackLoad(t, root, sgPin)
	assertResidencyPackSelection(t, registry, map[policy.Region]string{"SG": residencyTestSG})
}

func readResidencyPackFixture(t *testing.T, id string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "packs", "residency", id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func writeResidencyPackFixture(t *testing.T, root, id string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func residencyPackTestPin(id string, data []byte) string {
	return fmt.Sprintf("%s=%x", id, sha256.Sum256(data))
}

func assertResidencyPacksDisabled(t *testing.T) {
	t.Helper()
	for _, hasDB := range []bool{false, true} {
		registry, err := loadResidencyPacks(config.Gateway{}, hasDB)
		if registry != nil || err != nil {
			t.Errorf("loadResidencyPacks with hasDB=%t = (%p, %v), want (nil, nil)", hasDB, registry, err)
		}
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

func assertResidencyPackSelection(t *testing.T, registry *policy.Registry, want map[policy.Region]string) {
	t.Helper()
	packs := registry.List()
	if len(packs) != 4 {
		t.Errorf("startup registry contains %d packs, want 4", len(packs))
	}
	for region, id := range want {
		pack := registry.Get(region)
		selected, ok := pack.(*policy.MembershipPack)
		if !ok || selected == nil {
			t.Fatalf("pack for %s has type %T, want non-nil *policy.MembershipPack", region, pack)
		}
		if selected.ID() != id || selected.Version() != "1" {
			t.Errorf("pack for %s has ID %q and version %q, want %q and version 1", region, selected.ID(), selected.Version(), id)
		}
	}
	for _, pack := range packs {
		if _, external := pack.(*policy.MembershipPack); external && want[pack.Region()] == "" {
			t.Errorf("unselected pack for %s is a membership pack, want a Go pack", pack.Region())
		}
	}
}
