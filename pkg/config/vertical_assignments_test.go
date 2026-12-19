package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVerticalAssignmentsBounded(t *testing.T) {
	var cfg Gateway
	const env = "YABANIN_VERTICAL_ASSIGNMENTS"
	t.Setenv(env, "")
	none, err := cfg.VerticalAssignments()
	require.NoError(t, err)
	require.Empty(t, none)

	id := strings.Repeat("a", 123)
	pin := strings.Repeat("f", 64)
	entries := make([]string, 256)
	for i := range entries {
		entries[i] = fmt.Sprintf("e10c0191-8cee-4019-8f72-%012x=%s@%s", i, id, pin)
	}
	t.Setenv(env, strings.Join(entries, ","))
	got, err := cfg.VerticalAssignments()
	require.NoError(t, err)
	require.Len(t, got, 256)
	require.Equal(t, VerticalAssignment{OrgID: "e10c0191-8cee-4019-8f72-0000000000ff", PackID: id, Digest: pin}, got[255])

	entries = append(entries, "16edb70b-2b16-43ed-a9ef-000000000000=x@"+pin)
	t.Setenv(env, strings.Join(entries, ","))
	got, err = cfg.VerticalAssignments()
	require.Error(t, err)
	require.Nil(t, got)
}

func TestVerticalAssignmentsRefuseInvalidTail(t *testing.T) {
	const org = "2428a1ba-6886-4587-b521-2ac73a5ae15c"
	pin := strings.Repeat("c", 64)
	first := org + "=education_ferpa@" + pin
	valid := org + "=legal_privilege@" + pin
	for name, invalid := range map[string]string{
		"empty":                "",
		"whitespace":           " " + valid,
		"wildcard":             "*=legal_privilege@" + pin,
		"uppercase UUID":       strings.Replace(valid, org, strings.ToUpper(org), 1),
		"nil UUID":             strings.Replace(valid, org, "00000000-0000-0000-0000-000000000000", 1),
		"relative path":        org + "=../legal_privilege@" + pin,
		"case of digest":       org + "=legal_privilege@" + strings.ToUpper(pin),
		"missing digest":       org + "=legal_privilege",
		"repeated approval":    first,
		"conflicting approval": org + "=education_ferpa@" + strings.Repeat("a", 64),
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", first+","+invalid)
			result, err := (Gateway{}).VerticalAssignments()
			require.Error(t, err)
			require.Nil(t, result)
			require.NotContains(t, err.Error(), org)
			require.NotContains(t, err.Error(), pin)
		})
	}
}
