//go:build integration

package handlers

import "testing"

func TestMountedPeerSchemaSafety(t *testing.T) {
	cases := []struct {
		name, setting, schema string
		path                  []string
		temp                  uint32
		want                  bool
	}{
		{"public", "public", "public", []string{"public"}, 0, true},
		{"missing schema", "public", "", nil, 0, false},
		{"different schema", "public", "other", []string{"other"}, 0, false},
		{"extra path", "public", "public", []string{"public", "other"}, 0, false},
		{"configured extra", "public, other", "public", []string{"public"}, 0, false},
		{"temporary shadow", "public", "public", []string{"public"}, 123, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mountedPeerSchemaSafe(tc.setting, tc.schema, tc.path, tc.temp); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMountedPeerCleanVersion(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rows        int
		version     int64
		dirty, want bool
	}{
		{"clean", 1, 37, false, true},
		{"dirty", 1, 37, true, false},
		{"old", 1, 36, false, false},
		{"empty", 0, 0, false, false},
		{"multiple", 2, 37, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mountedPeerCleanVersion(tc.rows, tc.version, tc.dirty); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
