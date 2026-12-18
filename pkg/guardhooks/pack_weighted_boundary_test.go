package guardhooks

import (
	"bytes"
	"strings"
	"testing"
)

func TestWeightedLegacyBoundary(t *testing.T) {
	const prefix = `{"detectors":[{` + weightedRuleFields
	const suffix = `}]}`
	for _, tc := range []struct {
		name, content string
		wantDetectors int
	}{
		{"weighted digits", prefix + weightedCheckJSON + suffix, 0},
		{"null weighted digits", prefix + `,"weighted_digits":null` + suffix, 0},
		{"wrong case weighted digits", prefix + `,"WEIGHTED_DIGITS":[` + weightedStepJSON + `]` + suffix, 0},
		{"file weighted digits", prefix + `}],"weighted_digits":null}`, 0},
		{"mixed rule formats", prefix + `}],"rules":[` + weightedRuleJSON + `]}`, 0},
		{"ordinary unknown member", prefix + `,"extra":true` + suffix, 1},
		{"case-insensitive legacy fields", `{"DETECTORS":[{` + strings.Replace(weightedRuleFields, `"pattern":`, `"PATTERN":`, 1) + suffix, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, manifest := writeWeightedPack(t, GuardPackManifestVersion, tc.content)
			assertWeightedBoundaryLoad(t, root, manifest, tc.wantDetectors)
		})
	}
}

func TestWeightedManifestBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, member, replacement string
		wantDetectors             int
	}{
		{"ordinary weighted manifest", "", "", 1},
		{"wrong case schema version", `"schema_version":`, `"SCHEMA_VERSION":`, 0},
		{"wrong case file digest", `"sha256":`, `"SHA256":`, 0},
		{"null signature", `"files":`, `"signature":null,"files":`, 0},
		{"unknown member", `"files":`, `"extra":true,"files":`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, manifest := writeWeightedPack(t, weightedPackSchema, weightedPackJSON)
			if tc.member != "" {
				manifest = bytes.Replace(manifest, []byte(tc.member), []byte(tc.replacement), 1)
			}
			assertWeightedBoundaryLoad(t, root, manifest, tc.wantDetectors)
		})
	}
}

func assertWeightedBoundaryLoad(t *testing.T, root string, manifest []byte, wantDetectors int) {
	t.Helper()
	_, detectors, err := LoadDetectorPack(root, manifest)
	wantErr := wantDetectors == 0
	if len(detectors) != wantDetectors || (err != nil) != wantErr {
		t.Fatalf("load returned %d detectors and error %v; want %d detectors and error present=%t", len(detectors), err, wantDetectors, wantErr)
	}
}

func TestWeightedCandidateBoundaries(t *testing.T) {
	// Without word boundaries a failed match on 11234 can hide the 12340 suffix.
	for _, pattern := range []string{`[0-9]{5}`, `\\b[0-9]{6}\\b`, `[0-9]+`, `.*`} {
		payload := strings.Replace(weightedPackJSON, `\\b[0-9]{5}\\b`, pattern, 1)
		root, manifest := writeWeightedPack(t, weightedPackSchema, payload)
		assertWeightedBoundaryLoad(t, root, manifest, 0)
	}
}
