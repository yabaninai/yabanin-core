package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/verticals"
)

const (
	assignmentOrgA  = "123e4567-e89b-42d3-a456-426614174000"
	assignmentOrgB  = "223e4567-e89b-42d3-a456-426614174001"
	assignmentOrgC  = "323e4567-e89b-42d3-a456-426614174002"
	educationDigest = "67fad89602578ea42165400d304376ca6f8c7d2bde322f19ab3547b485e19612"
	legalDigest     = "3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424"
)

func assignment(org, pack, digest string) string {
	return org + "=" + pack + "@" + digest
}

func requireAssignmentFailure(t *testing.T, value string, hasDB bool, sensitive ...string) {
	t.Helper()
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", value)
	registry, err := loadVerticalRegistry(config.Gateway{}, hasDB, testLogger())
	if err == nil || registry != nil {
		t.Fatalf("registry=%v error=%v; want error and no registry", registry, err)
	}
	for _, secret := range sensitive {
		if secret != "" && strings.Contains(err.Error(), secret) {
			t.Fatal("assignment error reflected tenant or digest")
		}
	}
}

func requireEnabled(t *testing.T, registry *verticals.Registry, org string, want []string) {
	t.Helper()
	if got := registry.EnabledFor(org); !slices.Equal(got, want) {
		t.Fatalf("EnabledFor(%s) = %v, want %v", org, got, want)
	}
}

func TestVerticalAssignmentsWithoutDatabase(t *testing.T) {
	verticalTestEnv(t)
	t.Setenv("YABANIN_VERTICAL_ASSETS", t.TempDir())
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", "")
	registry, err := loadVerticalRegistry(config.Gateway{}, false, testLogger())
	if err != nil || registry == nil {
		t.Fatalf("registry=%v error=%v", registry, err)
	}
	if got := registry.List(); len(got) != 0 {
		t.Fatalf("unexpected packs without database: %v", got)
	}
	requireEnabled(t, registry, assignmentOrgA, nil)
}

func TestVerticalAssignmentsShipped(t *testing.T) {
	verticalTestEnv(t)
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", strings.Join([]string{
		assignment(assignmentOrgA, legalID, legalDigest),
		assignment(assignmentOrgB, educationID, educationDigest),
		assignment(assignmentOrgA, educationID, educationDigest),
	}, ","))
	registry, err := loadVerticalRegistry(config.Gateway{}, true, testLogger())
	if err != nil || registry == nil {
		t.Fatalf("registry=%v error=%v", registry, err)
	}
	requireEnabled(t, registry, assignmentOrgA, []string{legalID, educationID})
	requireEnabled(t, registry, assignmentOrgB, []string{educationID})
	requireEnabled(t, registry, assignmentOrgC, nil)
}

func TestVerticalAssignmentsDefaultInactive(t *testing.T) {
	verticalTestEnv(t)
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", "")
	registry, err := loadVerticalRegistry(config.Gateway{}, true, testLogger())
	if err != nil || registry == nil {
		t.Fatalf("registry=%v error=%v", registry, err)
	}
	requireEnabled(t, registry, assignmentOrgA, nil)
	requireEnabled(t, registry, assignmentOrgB, nil)
}

func TestVerticalAssignmentsRejectInvalid(t *testing.T) {
	verticalTestEnv(t)
	valid := assignment(assignmentOrgA, educationID, educationDigest)
	wrongDigest := strings.Repeat("a", 64)
	upperOrg := strings.ToUpper(assignmentOrgB)
	nilOrg := "00000000-0000-0000-0000-000000000000"
	for _, tc := range []struct {
		name, value string
		db          bool
	}{
		{"no database", valid, false},
		{"duplicate after valid", valid + "," + valid, true},
		{"unknown after valid", valid + "," + assignment(assignmentOrgB, "unknown_pack", legalDigest), true},
		{"malformed pack", assignment(assignmentOrgA, "../bad", educationDigest), true},
		{"uppercase pack", assignment(assignmentOrgA, "Education_Ferpa", educationDigest), true},
		{"malformed org", assignment("not-a-uuid", educationID, educationDigest), true},
		{"uppercase org", assignment(upperOrg, educationID, educationDigest), true},
		{"nil org", assignment(nilOrg, educationID, educationDigest), true},
		{"missing digest", assignment(assignmentOrgA, educationID, ""), true},
		{"missing separator", assignmentOrgA + "=" + educationID, true},
		{"short digest", assignment(assignmentOrgA, educationID, "abcd"), true},
		{"uppercase digest", assignment(assignmentOrgA, educationID, strings.ToUpper(educationDigest)), true},
		{"mismatched digest", assignment(assignmentOrgA, educationID, wrongDigest), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireAssignmentFailure(t, tc.value, tc.db, assignmentOrgA, assignmentOrgB, upperOrg, nilOrg,
				educationDigest, legalDigest, wrongDigest, strings.ToUpper(educationDigest))
		})
	}
}

func TestVerticalAssignmentsReplacement(t *testing.T) {
	shipped := verticalTestEnv(t)
	education := verticalAsset(t, shipped, educationID)
	changed := []byte(strings.Replace(string(education), `"student", "grade"`, `"synthetic-thistle", "grade"`, 1))
	if string(changed) == string(education) {
		t.Fatal("education marker fixture not found")
	}
	external := t.TempDir()
	writeVerticalAsset(t, external, educationID, changed)
	t.Setenv("YABANIN_VERTICAL_PACK_DIR", external)
	pin := verticalPin(educationID, changed)
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", pin)
	requireAssignmentFailure(t, assignment(assignmentOrgA, educationID, educationDigest), true, assignmentOrgA, educationDigest)
	digest := strings.TrimPrefix(pin, educationID+"=")
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", assignment(assignmentOrgA, educationID, digest))
	registry, err := loadVerticalRegistry(config.Gateway{}, true, testLogger())
	if err != nil || registry == nil {
		t.Fatalf("registry=%v error=%v", registry, err)
	}
	for _, tc := range []struct {
		prompt  string
		flagged bool
	}{{"synthetic-thistle", true}, {"student", false}} {
		_, got, err := registry.PreTransform(t.Context(), assignmentOrgA, verticals.Request{OrgID: assignmentOrgA, Prompt: tc.prompt, ModelRequested: "test-model"})
		if err != nil || (got.Metadata["ferpa_flagged"] == "true") != tc.flagged {
			t.Fatalf("PreTransform(%q) = %+v, %v; flagged want %t", tc.prompt, got, err, tc.flagged)
		}
	}
}
