package cli

import (
	"crypto/sha256"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/verticals"
)

const (
	educationID = "education_ferpa"
	legalID     = "legal_privilege"
)

func TestPinnedProgramCannotRegister(t *testing.T) {
	shipped := verticalTestEnv(t)
	packs, err := loadVerticalPacks(config.Gateway{}, true)
	if err != nil {
		t.Fatal(err)
	}
	active := findVertical(t, packs, educationID)
	header, _, _ := strings.Cut(string(verticalAsset(t, shipped, educationID)), `"transform":`)
	data := []byte(header + `"program":{"version":1,"requires":{"local_operators":{"min_major":1,"max_major":1}},"evaluate":{"reason":"empty","checks":[]},"transform":{"metadata_init":"on_write","steps":[]},"report":{"encoding":"json_v1","fields":[{"name":"test","kind":"number","value":1}]}}}`)
	// The first revision remains the only one available to serving traffic.
	dir := t.TempDir()
	writeVerticalAsset(t, dir, educationID, data)
	t.Setenv("YABANIN_VERTICAL_PACK_DIR", dir)
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", verticalPin(educationID, data))
	registry, err := loadVerticalRegistry(config.Gateway{}, true, slog.Default())
	if registry != nil || err == nil || !strings.Contains(err.Error(), "unsupported program") {
		t.Fatalf("registry=%v err=%v", registry, err)
	}
	requireEducationTransform(t, active, "student", true)
}

func verticalTestEnv(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs("../../packs/verticals")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("YABANIN_VERTICAL_ASSETS", dir)
	t.Setenv("YABANIN_VERTICAL_PACK_DIR", "")
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", "")
	return dir
}

func verticalAsset(t *testing.T, dir, id string) []byte {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := root.ReadFile(id + ".json")
	if closeErr := root.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func writeVerticalAsset(t *testing.T, dir, id string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func verticalPin(id string, data []byte) string {
	return fmt.Sprintf("%s=%x", id, sha256.Sum256(data))
}

func requireVerticalFailure(t *testing.T, hasDB bool, contains string) {
	t.Helper()
	packs, err := loadVerticalPacks(config.Gateway{}, hasDB)
	if err == nil || !strings.Contains(err.Error(), contains) || len(packs) != 0 {
		t.Fatalf("packs=%v error=%v, want no packs and error containing %q", packs, err, contains)
	}
}

func TestLoadVerticalPacksRegistration(t *testing.T) {
	verticalTestEnv(t)
	packs, err := loadVerticalPacks(config.Gateway{}, true)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(packs))
	for _, pack := range packs {
		got = append(got, pack.ID())
	}
	want := []string{"halal_bpjph", "carbon_brsr", "healthcare_phi", "finance_rbi",
		"defense_itar", "education_ferpa", "legal_privilege", "retail_pci"}
	if !slices.Equal(got, want) {
		t.Fatalf("registered IDs = %v, want %v", got, want)
	}
	t.Setenv("YABANIN_VERTICAL_ASSETS", t.TempDir())
	packs, err = loadVerticalPacks(config.Gateway{}, false)
	if err != nil || len(packs) != 0 {
		t.Fatalf("without DB: packs=%v error=%v", packs, err)
	}
}

func TestLoadVerticalPacksRejectsSettings(t *testing.T) {
	dir := verticalTestEnv(t)
	pin := verticalPin(educationID, verticalAsset(t, dir, educationID))
	for _, tc := range []struct {
		name, pins, message string
		db                  bool
	}{
		{"no database", pin, "database", false},
		{"malformed", "education_ferpa=bad", "YABANIN_VERTICAL_PACK_PINS", true},
		{"malformed ID", verticalPin("../bad", []byte("bad")), "YABANIN_VERTICAL_PACK_PINS", true},
		{"unknown", verticalPin("unknown_pack", []byte("unknown")), "unsupported", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("YABANIN_VERTICAL_PACK_DIR", dir)
			t.Setenv("YABANIN_VERTICAL_PACK_PINS", tc.pins)
			requireVerticalFailure(t, tc.db, tc.message)
		})
	}
}

func TestLoadVerticalPacksUnselectedAssetFailure(t *testing.T) {
	shipped := verticalTestEnv(t)
	for _, selected := range []string{educationID, legalID} {
		for _, damaged := range []bool{false, true} {
			t.Run(fmt.Sprintf("selected=%s/modified=%t", selected, damaged), func(t *testing.T) {
				other := educationID
				if selected == educationID {
					other = legalID
				}
				external, assets := t.TempDir(), t.TempDir()
				data := verticalAsset(t, shipped, selected)
				writeVerticalAsset(t, external, selected, data)
				if damaged {
					writeVerticalAsset(t, assets, other, []byte("modified"))
				}
				t.Setenv("YABANIN_VERTICAL_ASSETS", assets)
				t.Setenv("YABANIN_VERTICAL_PACK_DIR", external)
				t.Setenv("YABANIN_VERTICAL_PACK_PINS", verticalPin(selected, data))
				requireVerticalFailure(t, true, other)
			})
		}
	}
}

func findVertical(t *testing.T, packs []verticals.Vertical, id string) verticals.Vertical {
	t.Helper()
	for _, pack := range packs {
		if pack.ID() == id {
			return pack
		}
	}
	t.Fatalf("missing pack %s", id)
	return nil
}

func requireEducationTransform(t *testing.T, pack verticals.Vertical, prompt string, flagged bool) {
	t.Helper()
	_, response, err := pack.Transform(t.Context(), verticals.Request{Prompt: prompt, ModelRequested: "test-model"})
	if err != nil || response.Deny || response.Prompt != prompt || response.Model != "test-model" {
		t.Fatalf("Transform(%q) = %+v, %v", prompt, response, err)
	}
	if got := response.Metadata["ferpa_flagged"] == "true"; got != flagged {
		t.Fatalf("Transform(%q) flagged=%t, want %t; metadata=%v", prompt, got, flagged, response.Metadata)
	}
}

func TestLoadVerticalPacksExternalSnapshot(t *testing.T) {
	shipped := verticalTestEnv(t)
	external := t.TempDir()
	education := verticalAsset(t, shipped, educationID)
	changed := []byte(strings.Replace(string(education), `"student", "grade"`, `"synthetic-thistle", "grade"`, 1))
	if string(changed) == string(education) {
		t.Fatal("education marker fixture not found")
	}
	legal := verticalAsset(t, shipped, legalID)
	writeVerticalAsset(t, external, educationID, changed)
	writeVerticalAsset(t, external, legalID, legal)
	t.Setenv("YABANIN_VERTICAL_PACK_DIR", external)
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", verticalPin(educationID, changed))
	packs, err := loadVerticalPacks(config.Gateway{}, true)
	if err != nil {
		t.Fatal(err)
	}
	old := findVertical(t, packs, educationID)
	requireEducationTransform(t, old, "synthetic-thistle", true)
	requireEducationTransform(t, old, "student", false)

	writeVerticalAsset(t, external, educationID, education)
	requireVerticalFailure(t, true, educationID)
	requireEducationTransform(t, old, "synthetic-thistle", true)
	requireEducationTransform(t, old, "student", false)
	if err := os.Remove(filepath.Join(external, educationID+".json")); err != nil {
		t.Fatal(err)
	}
	requireEducationTransform(t, old, "synthetic-thistle", true)
	requireEducationTransform(t, old, "student", false)

	writeVerticalAsset(t, external, educationID, changed)
	t.Setenv("YABANIN_VERTICAL_ASSETS", t.TempDir())
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", verticalPin(educationID, changed)+","+verticalPin(legalID, legal))
	packs, err = loadVerticalPacks(config.Gateway{}, true)
	if err != nil || len(packs) != 8 {
		t.Fatalf("external packs=%v error=%v", packs, err)
	}
	requireEducationTransform(t, findVertical(t, packs, educationID), "synthetic-thistle", true)
	findVertical(t, packs, legalID)
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", verticalPin(educationID, legal)+","+verticalPin(legalID, changed))
	requireVerticalFailure(t, true, educationID)
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", verticalPin(educationID, changed)+","+verticalPin(legalID, changed))
	requireVerticalFailure(t, true, legalID)
}
