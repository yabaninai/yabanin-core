//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"testing"
)

// The test executable runs outside the checkout's installed pack layout.
func TestMain(m *testing.M) {
	if _, configured := os.LookupEnv("YABANIN_RESIDENCY_ASSETS"); !configured {
		dir, err := filepath.Abs("../../../packs/residency")
		if err != nil {
			panic(err)
		}
		if err := os.Setenv("YABANIN_RESIDENCY_ASSETS", dir); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}
