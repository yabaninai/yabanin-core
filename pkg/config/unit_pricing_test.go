package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// unitPricingSnapshot is the smallest table the unit price format accepts.
const unitPricingSnapshot = `{"source":"operator test fixture","date":"2026-12-19","currency":"USD","units":[{"provider":"openai","model":"tts-1","unit":"per_character","rate":0.0025}]}`

func TestUnitPricingFileUnsetConfiguresNoTable(t *testing.T) {
	t.Setenv("YABANIN_UNIT_PRICING_FILE", "")
	raw, err := (Gateway{}).UnitPricingFile()
	require.NoError(t, err)
	require.Empty(t, raw)
}

func TestUnitPricingFileReturnsSnapshotBytes(t *testing.T) {
	name := filepath.Join(t.TempDir(), "units.json")
	require.NoError(t, os.WriteFile(name, []byte(unitPricingSnapshot), 0o600))
	t.Setenv("YABANIN_UNIT_PRICING_FILE", name)
	raw, err := (Gateway{}).UnitPricingFile()
	require.NoError(t, err)
	require.Zero(t, bytes.Compare(raw, []byte(unitPricingSnapshot)), "the file is returned byte for byte; its digest is the table's identity")
}

func TestUnitPricingFileSizeLimit(t *testing.T) {
	name := filepath.Join(t.TempDir(), "units.json")
	t.Setenv("YABANIN_UNIT_PRICING_FILE", name)
	atLimit := unitPricingSnapshot + strings.Repeat(" ", maxUnitPricingFile-len(unitPricingSnapshot))
	t.Run("exact limit", func(t *testing.T) {
		require.NoError(t, os.WriteFile(name, []byte(atLimit), 0o600))
		raw, err := (Gateway{}).UnitPricingFile()
		require.NoError(t, err)
		require.Len(t, raw, maxUnitPricingFile)
	})
	t.Run("one byte over", func(t *testing.T) {
		require.NoError(t, os.WriteFile(name, []byte(atLimit+" "), 0o600))
		raw, err := (Gateway{}).UnitPricingFile()
		require.ErrorContains(t, err, "unit pricing: "+name+": file size limit")
		require.Nil(t, raw)
	})
}

func TestUnitPricingFileRefusesUnusableFile(t *testing.T) {
	t.Run("relative path", func(t *testing.T) {
		t.Setenv("YABANIN_UNIT_PRICING_FILE", "units.json")
		raw, err := (Gateway{}).UnitPricingFile()
		require.ErrorContains(t, err, "unit pricing: expected absolute file path")
		require.Nil(t, raw)
	})
	dir := t.TempDir()
	link := filepath.Join(dir, "link.json")
	require.NoError(t, os.Symlink(filepath.Join(dir, "real.json"), link))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "real.json"), []byte(unitPricingSnapshot), 0o600))
	empty := filepath.Join(dir, "empty.json")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	for _, tc := range []struct{ name, path, reason string }{
		{"missing file", filepath.Join(dir, "absent.json"), "no such file or directory"},
		{"symlink", link, "expected a regular file"},
		{"directory", dir, "expected a regular file"},
		{"empty file", empty, "file is empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("YABANIN_UNIT_PRICING_FILE", tc.path)
			raw, err := (Gateway{}).UnitPricingFile()
			require.ErrorContains(t, err, "unit pricing: "+tc.path)
			require.ErrorContains(t, err, tc.reason)
			require.Nil(t, raw)
		})
	}
}
