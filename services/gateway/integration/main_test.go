//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"testing"
)

// The test executable runs outside the checkout's installed pack layout.
func TestMain(m *testing.M) {
	for key, subdir := range map[string]string{
		"YABANIN_RESIDENCY_ASSETS": "residency",
		"YABANIN_VERTICAL_ASSETS":  "verticals",
	} {
		if _, configured := os.LookupEnv(key); configured {
			continue
		}
		dir, err := filepath.Abs(filepath.Join("../../..", "packs", subdir))
		if err != nil {
			panic(err)
		}
		if err := os.Setenv(key, dir); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}
