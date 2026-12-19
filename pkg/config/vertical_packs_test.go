package config

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

const (
	verticalTestDirEnv  = "YABANIN_VERTICAL_PACK_DIR"
	verticalTestPinsEnv = "YABANIN_VERTICAL_PACK_PINS"
	verticalTestSHA     = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
)

func TestVerticalPacksDisabled(t *testing.T) {
	for _, key := range []string{verticalTestDirEnv, verticalTestPinsEnv} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	gw := Gateway{}
	requireVerticalPacks(t, gw, "", nil)
	t.Setenv(verticalTestDirEnv, "")
	t.Setenv(verticalTestPinsEnv, "")
	requireVerticalPacks(t, gw, "", nil)
}

func TestVerticalPacksSettingsAreIndependent(t *testing.T) {
	gw := Gateway{}
	root := t.TempDir()
	verticalDir := root + "/uncreated//../vertical-dir-canary with space/"
	t.Setenv(verticalTestDirEnv, verticalDir)
	t.Setenv(verticalTestPinsEnv, "Unregistered-v.2="+verticalTestSHA+",custom_7="+residencyTestSHA)
	t.Setenv(residencyTestDirEnv, "")
	t.Setenv(residencyTestPinsEnv, "")
	verticalPins := map[string]string{"Unregistered-v.2": verticalTestSHA, "custom_7": residencyTestSHA}
	requireVerticalPacks(t, gw, verticalDir, verticalPins)
	requireResidencyPacks(t, gw, "", nil)

	t.Setenv(residencyTestDirEnv, root)
	t.Setenv(residencyTestPinsEnv, "Other="+residencyTestOtherSHA)
	requireVerticalPacks(t, gw, verticalDir, verticalPins)
	requireResidencyPacks(t, gw, root, map[string]string{"Other": residencyTestOtherSHA})

	t.Setenv(verticalTestDirEnv, "")
	t.Setenv(verticalTestPinsEnv, "")
	requireVerticalPacks(t, gw, "", nil)
	requireResidencyPacks(t, gw, root, map[string]string{"Other": residencyTestOtherSHA})
}

func TestVerticalPacksBounds(t *testing.T) {
	dir := t.TempDir() + "/vertical-dir-canary"
	var longPins, shortPins []string
	want := make(map[string]string)
	for i := range 32 {
		id := fmt.Sprintf("%03d", i)
		shortPins = append(shortPins, id+"="+verticalTestSHA)
		longID := strings.Repeat("z", 120) + id
		longPins = append(longPins, longID+"="+verticalTestSHA)
		want[longID] = verticalTestSHA
	}

	maxLengthPins := strings.Join(longPins, ",")
	t.Setenv(verticalTestDirEnv, dir)
	t.Setenv(verticalTestPinsEnv, maxLengthPins)
	requireVerticalPacks(t, Gateway{}, dir, want)

	requireVerticalPacksRejected(t, dir, maxLengthPins+"0", verticalTestPinsEnv)
	tooMany := strings.Join(append(shortPins, "extra="+verticalTestSHA), ",")
	requireVerticalPacksRejected(t, dir, tooMany, verticalTestPinsEnv)
	requireVerticalPacksRejected(t, dir, strings.Repeat("z", 124)+"="+verticalTestSHA, verticalTestPinsEnv)
}

func TestVerticalPacksRejectsMalformedSettings(t *testing.T) {
	dir := t.TempDir() + "/vertical-dir-canary"
	pin := "Quartz_7=" + verticalTestSHA
	for _, tc := range []struct{ name, dir, pins, env string }{
		{"missing directory", "", pin, verticalTestDirEnv},
		{"whitespace-only directory", " \t", "", verticalTestDirEnv},
		{"relative directory", "vertical-dir-canary/pack", pin, verticalTestDirEnv},
		{"surrounding directory whitespace", dir + "\u00a0", pin, verticalTestDirEnv},
		{"directory control character", dir + "\x7f/pack", pin, verticalTestDirEnv},
		{"missing pins", dir, "", verticalTestPinsEnv},
		{"whitespace-only pins", dir, " \t", verticalTestPinsEnv},
		{"missing equals", dir, "Quartz_7" + verticalTestSHA, verticalTestPinsEnv},
		{"empty entry", dir, pin + ",", verticalTestPinsEnv},
		{"whitespace in pins", dir, pin + ", Fern=" + verticalTestSHA, verticalTestPinsEnv},
		{"malformed ID", dir, "Quartz_7/x=" + verticalTestSHA, verticalTestPinsEnv},
		{"duplicate ID", dir, pin + ",Quartz_7=" + residencyTestOtherSHA, verticalTestPinsEnv},
		{"uppercase digest", dir, "Quartz_7=" + strings.ToUpper(verticalTestSHA), verticalTestPinsEnv},
		{"short digest", dir, pin[:len(pin)-1], verticalTestPinsEnv},
		{"nonhex digest", dir, pin[:len(pin)-1] + "g", verticalTestPinsEnv},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireVerticalPacksRejected(t, tc.dir, tc.pins, tc.env)
		})
	}
}

func requireVerticalPacks(t *testing.T, gw Gateway, wantDir string, wantPins map[string]string) {
	t.Helper()
	dir, pins, err := gw.VerticalPacks()
	if err != nil || dir != wantDir || !reflect.DeepEqual(pins, wantPins) {
		t.Fatalf("VerticalPacks() = (%q, %#v, %v), want (%q, %#v, nil)", dir, pins, err, wantDir, wantPins)
	}
}

func requireVerticalPacksRejected(t *testing.T, dir, pins, wantEnv string) {
	t.Helper()
	t.Setenv(verticalTestDirEnv, dir)
	t.Setenv(verticalTestPinsEnv, pins)
	gotDir, gotPins, err := (Gateway{}).VerticalPacks()
	if err == nil {
		t.Fatal("VerticalPacks() accepted invalid configuration")
	}
	if gotDir != "" || gotPins != nil {
		t.Error("VerticalPacks() returned configuration alongside an error")
	}
	if !strings.HasPrefix(err.Error(), wantEnv+" ") {
		t.Errorf("VerticalPacks() error did not identify %s", wantEnv)
	}
	message := strings.ToLower(err.Error())
	for _, canary := range []string{"vertical-dir-canary", "quartz_7", "fern", "abcdef0123456789", "fedcba9876543210", "zzzzzzzzzzzzzzzz"} {
		if strings.Contains(message, canary) {
			t.Fatal("VerticalPacks() error disclosed configuration data")
		}
	}
}
