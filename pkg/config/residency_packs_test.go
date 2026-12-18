package config

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

const (
	residencyTestDirEnv   = "YABANIN_RESIDENCY_PACK_DIR"
	residencyTestPinsEnv  = "YABANIN_RESIDENCY_PACK_PINS"
	residencyTestSHA      = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	residencyTestOtherSHA = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

func TestResidencyPacksDisabled(t *testing.T) {
	for _, key := range []string{residencyTestDirEnv, residencyTestPinsEnv} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	gw := Gateway{}
	requireResidencyPacks(t, gw, "", nil)
	t.Setenv(residencyTestDirEnv, "")
	t.Setenv(residencyTestPinsEnv, "")
	requireResidencyPacks(t, gw, "", nil)
}

func TestResidencyPacksWhitespaceDoesNotDisable(t *testing.T) {
	requireResidencyPacksRejected(t, " \t", "")
	requireResidencyPacksRejected(t, "", " \t")
}

func TestResidencyPacksReadsCurrentEnvironment(t *testing.T) {
	gw := Gateway{}
	root := t.TempDir()
	dir := root + "/uncreated//../residency-dir-canary with space/"
	t.Setenv(residencyTestDirEnv, dir)
	t.Setenv(residencyTestPinsEnv, "Cinder_7-v.2="+residencyTestSHA+
		",cinder_7-v.2="+residencyTestOtherSHA+",7="+residencyTestSHA)
	requireResidencyPacks(t, gw, dir, map[string]string{
		"Cinder_7-v.2": residencyTestSHA,
		"cinder_7-v.2": residencyTestOtherSHA,
		"7":            residencyTestSHA,
	})

	t.Setenv(residencyTestPinsEnv, "Cinder_7-v.2="+residencyTestOtherSHA)
	want := map[string]string{"Cinder_7-v.2": residencyTestOtherSHA}
	requireResidencyPacks(t, gw, dir, want)

	t.Setenv(residencyTestDirEnv, root)
	requireResidencyPacks(t, gw, root, want)

	t.Setenv(residencyTestDirEnv, "")
	t.Setenv(residencyTestPinsEnv, "")
	requireResidencyPacks(t, gw, "", nil)
}

func TestResidencyPacksExactUpperBounds(t *testing.T) {
	dir := t.TempDir() + "/residency-dir-canary"
	longID := strings.Repeat("z", 123)
	entries := []string{longID + "=" + residencyTestSHA}
	want := map[string]string{longID: residencyTestSHA}
	for i := 1; i < 32; i++ {
		id := fmt.Sprintf("Cinder_7-%02d", i)
		entries = append(entries, id+"="+residencyTestOtherSHA)
		want[id] = residencyTestOtherSHA
	}

	t.Setenv(residencyTestDirEnv, dir)
	t.Setenv(residencyTestPinsEnv, strings.Join(entries, ","))
	requireResidencyPacks(t, Gateway{}, dir, want)

	tooMany := append(entries, "Cinder_7-extra="+residencyTestSHA)
	requireResidencyPacksRejected(t, dir, strings.Join(tooMany, ","))
}

func TestResidencyPacksRejectsInvalidDirectory(t *testing.T) {
	dir := t.TempDir() + "/residency-dir-canary"
	for _, tc := range []struct{ name, dir string }{
		{"missing", ""},
		{"relative", "residency-dir-canary/pack"},
		{"leading space", " " + dir},
		{"trailing unicode space", dir + "\u00a0"},
		{"ASCII control", dir + "\x7f/pack"},
		{"unicode control", dir + "\u0085/pack"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireResidencyPacksRejected(t, tc.dir, "Cinder_7="+residencyTestSHA)
		})
	}
}

func TestResidencyPacksRejectsInvalidPins(t *testing.T) {
	dir := t.TempDir() + "/residency-dir-canary"
	sha := residencyTestSHA
	pin := "Cinder_7=" + sha
	for _, tc := range []struct{ name, pins string }{
		{"missing", ""},
		{"missing equals", "Cinder_7" + sha},
		{"extra equals", "Cinder_7==" + sha},
		{"empty entry", pin + ",,Fern=" + sha},
		{"trailing comma", pin + ","},
		{"leading space", " " + pin},
		{"trailing whitespace", pin + "\t"},
		{"space after comma", pin + ", Fern=" + sha},
		{"space before equals", "Cinder_7 =" + sha},
		{"space after equals", "Cinder_7= " + sha},
		{"empty id", "=" + sha},
		{"leading dot", "." + pin},
		{"leading underscore", "_" + pin},
		{"leading hyphen", "-" + pin},
		{"unicode id", "Cinder_7é=" + sha},
		{"slash in id", "Cinder_7/x=" + sha},
		{"adjacent dots", "Cinder_7..x=" + sha},
		{"trailing dot", "Cinder_7.=" + sha},
		{"id too long", strings.Repeat("z", 124) + "=" + sha},
		{"duplicate id", pin + ",Cinder_7=" + residencyTestOtherSHA},
		{"empty digest", "Cinder_7="},
		{"short digest", "Cinder_7=" + sha[:63]},
		{"long digest", pin + "0"},
		{"uppercase hex", "Cinder_7=" + strings.ToUpper(sha)},
		{"nonhex digit", "Cinder_7=" + sha[:63] + "g"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireResidencyPacksRejected(t, dir, tc.pins)
		})
	}
}

func requireResidencyPacks(t *testing.T, gw Gateway, wantDir string, wantPins map[string]string) {
	t.Helper()
	dir, pins, err := gw.ResidencyPacks()
	if err != nil || dir != wantDir || !reflect.DeepEqual(pins, wantPins) {
		t.Fatalf("ResidencyPacks() = (%q, %#v, %v), want (%q, %#v, nil)", dir, pins, err, wantDir, wantPins)
	}
}

func requireResidencyPacksRejected(t *testing.T, dir, pins string) {
	t.Helper()
	t.Setenv(residencyTestDirEnv, dir)
	t.Setenv(residencyTestPinsEnv, pins)
	gotDir, gotPins, err := (Gateway{}).ResidencyPacks()
	if err == nil {
		t.Fatal("ResidencyPacks() accepted invalid configuration")
	}
	if gotDir != "" || gotPins != nil {
		t.Error("ResidencyPacks() returned configuration alongside an error")
	}
	message := strings.ToLower(err.Error())
	for _, canary := range []string{
		"residency-dir-canary", "cinder_7", "fern", "0123456789abcdef", "fedcba9876543210", "zzzzzzzzzzzzzzzz",
	} {
		if strings.Contains(message, canary) {
			t.Fatal("ResidencyPacks() error disclosed configuration data")
		}
	}
}
