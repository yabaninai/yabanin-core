package config

import (
	"strings"
	"testing"
)

func TestGuardPackStartup(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  GuardPackStartupMode
	}{
		{"empty defaults to database", "", "database"},
		{"explicit env", "env", "env"},
		{"whitespace defaults to database", " \t\n", "database"},
		{"normalizes env", " \tEnV\n", "env"},
		{"explicit database", "database", "database"},
		{"normalizes database", " \tDataBase\n", "database"},
	}
	gw := Gateway{}
	for _, tc := range tests {
		t.Setenv("YABANIN_GUARD_PACK_STARTUP", tc.value)
		got, err := gw.GuardPackStartup()
		if err != nil || got != tc.want {
			t.Errorf("%s: GuardPackStartup() = (%q, %v), want (%q, nil)", tc.name, got, err, tc.want)
		}
	}
}

func TestGuardPackStartupInvalidValue(t *testing.T) {
	t.Setenv("YABANIN_GUARD_PACK_STARTUP", " \tPrivate-Startup-Value\n")
	mode, err := (Gateway{}).GuardPackStartup()
	if err == nil {
		t.Fatal("GuardPackStartup() accepted an invalid value")
	}
	if mode != "" {
		t.Error("GuardPackStartup() returned a mode for an invalid value")
	}
	message := err.Error()
	for _, want := range []string{"YABANIN_GUARD_PACK_STARTUP", "database", "env"} {
		if !strings.Contains(message, want) {
			t.Errorf("GuardPackStartup() error does not mention %q", want)
		}
	}
	if strings.Contains(strings.ToLower(message), "private-startup-value") {
		t.Error("GuardPackStartup() error disclosed the invalid value")
	}
}
