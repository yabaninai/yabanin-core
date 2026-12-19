package profile_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

func rejectProfile(t *testing.T, dir, id string, region policy.Region, digest string, cause error) {
	t.Helper()
	p, err := profile.Load(dir, id, region, digest)
	require.Nil(t, p)
	require.ErrorIs(t, err, cause)
	require.EqualError(t, err, cause.Error())
}

func TestProfileFileSelection(t *testing.T) {
	dir := t.TempDir()
	pin := writeProfile(t, dir, example)
	rejectProfile(t, dir, "../example.local", policy.RegionGlobal, pin, profile.ErrInvalid)
	t.Chdir(dir)
	require.FileExists(t, "example.local.json")
	rejectProfile(t, ".", "example.local", policy.RegionGlobal, pin, profile.ErrUnavailable)
	rejectProfile(t, dir, "example.local", "AA", pin, profile.ErrInvalid)
	rejectProfile(t, dir, "example.local", policy.RegionGlobal, strings.ToUpper(pin), profile.ErrDigestMismatch)
	rejectProfile(t, dir, "example.local", policy.RegionGlobal, strings.Repeat("0", 64), profile.ErrDigestMismatch)
	rejectProfile(t, dir, "example.local", policy.RegionGlobal, "", profile.ErrDigestMismatch)
	rejectProfile(t, t.TempDir(), "example.local", policy.RegionGlobal, pin, profile.ErrUnavailable)
	target := filepath.Join(dir, "example.local.json")
	require.NoError(t, os.Rename(target, filepath.Join(dir, "renamed.json")))
	rejectProfile(t, dir, "renamed", policy.RegionGlobal, pin, profile.ErrInvalid)
	require.NoError(t, os.Symlink("renamed.json", target))
	rejectProfile(t, dir, "example.local", policy.RegionGlobal, pin, profile.ErrUnavailable)
}

func TestProfileChecksPinBeforeSchema(t *testing.T) {
	dir := t.TempDir()
	original := writeProfile(t, dir, example)
	changed := writeProfile(t, dir, `{"private_field":"private_value"}`)
	rejectProfile(t, dir, "example.local", policy.RegionGlobal, original, profile.ErrDigestMismatch)
	rejectProfile(t, dir, "example.local", policy.RegionGlobal, changed, profile.ErrInvalid)
}

func TestProfileSchema(t *testing.T) {
	for _, tc := range []struct{ name, from, to string }{
		{"unsupported schema", "vertical.profile.v1", "vertical.profile.v2"},
		{"case alias", `"pack_id"`, `"PACK_ID"`},
		{"duplicate escaped field", `"region":"GLOBAL"`, `"region":"GLOBAL","reg\u0069on":"GLOBAL"`},
		{"unexpected field", `"report":`, `"other":true,"report":`},
		{"unsupported version", `"2.3"`, `"bad version"`},
		{"nil header", `"Local profile"`, `null`},
		{"invalid UTF-8", "Synthetic markers", "bad\xff"},
		{"malformed Unicode", "Synthetic markers", `\udf00`},
		{"hidden name", "Local profile", `Local\u0000profile`},
		{"duplicate jurisdiction", `["AA","BB"]`, `["AA","AA"]`},
		{"empty list", `["provider"]`, `[]`},
		{"bad list item", `["provider"]`, `[null]`},
		{"invalid family", `"provider"`, `"bad item"`},
		{"bad residency", `"data_residency":"AA"`, `"data_residency":"aa"`},
		{"missing boolean", `"cross_border_allowed":false,`, ""},
		{"null boolean", `"cross_border_allowed":false`, `"cross_border_allowed":null`},
		{"null optional list", `["BB"]`, "null"},
		{"unknown source", "prompt_system", "system"},
		{"unknown action", `"action":"deny"`, `"action":"permit"`},
		{"conflicting action", `"action":"deny"`, `"action":"annotate"`},
		{"empty marker", "secondary", ""},
		{"repeated marker", "secondary", "PRIORITY FLAG"},
		{"marker control", "secondary", `pre\u0085post`},
		{"marker length", "secondary", strings.Repeat("a", 129)},
		{"metadata key control", `"matched":"yes"`, `"ma\tched":"yes"`},
		{"metadata value control", `"yes"`, `"y\nes"`},
		{"metadata alias", `"matched":"yes"`, `"matched":"yes","match\u0065d":"yes"`},
		{"null metadata", `"yes"`, "null"},
		{"metadata collision", `"label"`, `"matched"`},
		{"denial alias", `"error_prefix"`, `"ERROR_PREFIX"`},
		{"denial control", "blocked:", `bl\rocked:`},
		{"denial duplicate", `"marker_key":"label"`, `"marker_key":"label","marker_key":"label"`},
		{"report key", `"compliance"`, `"unexpected"`},
		{"report label", `"demo"`, `"bad/label"`},
		{"trailing JSON", `"demo"}`, `"demo"}} {`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := strings.Replace(example, tc.from, tc.to, 1)
			require.NotEqual(t, example, data)
			dir := t.TempDir()
			rejectProfile(t, dir, "example.local", policy.RegionGlobal, writeProfile(t, dir, data), profile.ErrInvalid)
		})
	}
}

func TestProfileLimits(t *testing.T) {
	for _, tc := range []struct {
		name, from, entry string
		max               int
	}{
		{"markers", `"Priority Flag","secondary"`, `"word_%d"`, 64},
		{"metadata", `"matched":"yes"`, `"field_%d":"yes"`, 16},
		{"families", `"provider"`, `"model_%d"`, 256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := make([]string, tc.max+1)
			for i := range items {
				items[i] = fmt.Sprintf(tc.entry, i)
			}
			loadExample(t, strings.Replace(example, tc.from, strings.Join(items[:tc.max], ","), 1))
			data := strings.Replace(example, tc.from, strings.Join(items, ","), 1)
			dir := t.TempDir()
			rejectProfile(t, dir, "example.local", policy.RegionGlobal, writeProfile(t, dir, data), profile.ErrInvalid)
		})
	}
	maximum := example + strings.Repeat(" ", (64<<10)-len(example))
	loadExample(t, maximum)
	dir := t.TempDir()
	rejectProfile(t, dir, "example.local", policy.RegionGlobal, writeProfile(t, dir, maximum+" "), profile.ErrUnavailable)
}
