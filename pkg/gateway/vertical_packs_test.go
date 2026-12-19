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
	"github.com/reireirei/yabanin/pkg/verticals/profile"
	"github.com/stretchr/testify/require"
)

const (
	educationID = "education_ferpa"
	legalID     = "legal_privilege"
)

func TestPinnedProgramCannotRegister(t *testing.T) {
	for _, id := range []string{educationID, legalID} {
		t.Run(id, func(t *testing.T) { checkPinnedProgram(t, id) })
	}
}

func checkPinnedProgram(t *testing.T, id string) {
	t.Helper()
	shipped := verticalTestEnv(t)
	packs, err := loadVerticalPacks(config.Gateway{}, true)
	if err != nil {
		t.Fatal(err)
	}
	active := findVertical(t, packs, educationID)
	header, _, _ := strings.Cut(string(verticalAsset(t, shipped, id)), `"transform":`)
	data := []byte(header + `"program":{"version":1,"requires":{"local_operators":{"min_major":1,"max_major":1}},"evaluate":{"reason":"empty","checks":[]},"transform":{"metadata_init":"on_write","steps":[]},"report":{"encoding":"json_v1","fields":[{"name":"test","kind":"number","value":1}]}}}`)
	// The first revision remains the only one available to serving traffic.
	dir := t.TempDir()
	writeVerticalAsset(t, dir, id, data)
	t.Setenv("YABANIN_VERTICAL_PACK_DIR", dir)
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", verticalPin(id, data))
	registry, err := loadVerticalRegistry(config.Gateway{}, true, slog.Default())
	if registry != nil || err == nil || !strings.Contains(err.Error(), "unsupported program") {
		t.Fatalf("registry=%v err=%v", registry, err)
	}
	requireEducationTransform(t, active, "student", true)
}

func TestVerticalRejectsUndeclaredProgramAdapter(t *testing.T) {
	checkUndeclaredProgram(t)
}

func checkUndeclaredProgram(t *testing.T) {
	t.Helper()
	dir := verticalTestEnv(t)
	id := "future_program"
	data := []byte(strings.Replace(string(verticalAsset(t, dir, "healthcare_phi")), `"healthcare_phi"`, `"future_program"`, 1))
	external := t.TempDir()
	writeVerticalAsset(t, external, id, data)
	p, err := profile.Load(external, id, "GLOBAL", fmt.Sprintf("%x", sha256.Sum256(data)))
	require.NoError(t, err)
	_, err = p.Program()
	require.NoError(t, err)
	previous := verticalDescriptors
	verticalDescriptors = append(slices.Clone(previous), packDescriptor{id: id, trafficEligible: true, load: func(string, string) (verticals.Vertical, error) { return p, nil }})
	t.Cleanup(func() { verticalDescriptors = previous })
	reg, err := loadVerticalRegistry(config.Gateway{}, true, testLogger())
	require.ErrorContains(t, err, id)
	require.Nil(t, reg)
}

var libraryIDs = []string{"halal_bpjph", "carbon_brsr", "healthcare_phi", "finance_rbi", "defense_itar"}

func verticalAssetsExcept(t *testing.T, source, absent string) string {
	t.Helper()
	dir := t.TempDir()
	for _, id := range slices.Concat(libraryIDs, []string{educationID, legalID}) {
		if id != absent {
			writeVerticalAsset(t, dir, id, verticalAsset(t, source, id))
		}
	}
	return dir
}

func TestVerticalLibraryAssets(t *testing.T) {
	shipped := verticalTestEnv(t)
	for _, id := range libraryIDs {
		t.Run(id, func(t *testing.T) {
			assets := verticalAssetsExcept(t, shipped, id)
			t.Setenv("YABANIN_VERTICAL_ASSETS", assets)
			requireVerticalFailure(t, true, id)
			data := append(verticalAsset(t, shipped, id), '\n')
			writeVerticalAsset(t, assets, id, data)
			requireVerticalFailure(t, true, id)
			external := t.TempDir()
			writeVerticalAsset(t, external, id, data)
			pin := verticalPin(id, data)
			t.Setenv("YABANIN_VERTICAL_PACK_DIR", external)
			t.Setenv("YABANIN_VERTICAL_PACK_PINS", pin)
			reg, err := loadVerticalRegistry(config.Gateway{}, true, testLogger())
			require.NoError(t, err)
			require.NotNil(t, reg.Get(id))
			require.ErrorIs(t, reg.EnableFor(verticalOrgA, id), verticals.ErrTrafficIneligible)
			in := verticals.Request{Prompt: "student"}
			_, out, err := reg.PreTransform(t.Context(), verticalOrgA, in)
			require.NoError(t, err)
			require.Equal(t, in, out)
			_, response, err := verticals.EvaluateRequest(t.Context(), reg.Get(id), in, nil)
			require.ErrorIs(t, err, verticals.ErrTrafficIneligible)
			require.True(t, response.Deny)
			_, response, err = reg.Get(id).Transform(t.Context(), in)
			require.ErrorIs(t, err, verticals.ErrTrafficIneligible)
			require.True(t, response.Deny)
			requireAssignmentFailure(t, verticalShippedAssignment+","+assignment(verticalOrgA, id, strings.TrimPrefix(pin, id+"=")), true, verticalOrgA)
		})
	}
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
				external, assets := t.TempDir(), verticalAssetsExcept(t, shipped, other)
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
