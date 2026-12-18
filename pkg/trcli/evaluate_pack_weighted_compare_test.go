package trcli

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestEvaluatePackWeightedComparison(t *testing.T) {
	plain := `{"detectors":[{"rule_id":"inventory","rule_version":"1","category":"secret","pattern":"\\b[0-9]{5}\\b"}]}`
	previous, previousDigest := writeCompareFixture(t, "synthetic.rules", "0.9", plain)
	current, currentDigest := writeWeightedPreviewFixture(t, weightedPreviewFixtureSchema, weightedPreviewFixture)
	out, stderr, err := executePackPreview(weightedPreviewSample, "--manifest", current, "--previous-manifest", previous)
	if err != nil || stderr != "" {
		t.Fatalf("comparison failed: %v; stderr %q", err, stderr)
	}
	var got packPreviewComparison
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	want := packPreviewComparison{
		packPreviewReport: packPreviewReport{Offline: true, PackID: "synthetic.rules", PackVersion: "1", Digest: currentDigest, Matches: []packPreviewMatch{
			{RuleID: "inventory", RuleVersion: "1", Start: 3, End: 8},
		}},
		Previous: packPreviewReport{Offline: true, PackID: "synthetic.rules", PackVersion: "0.9", Digest: previousDigest, Matches: []packPreviewMatch{
			{RuleID: "inventory", RuleVersion: "1", Start: 3, End: 8},
			{RuleID: "inventory", RuleVersion: "1", Start: 9, End: 14},
		}},
		MatchesChanged: true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("comparison = %#v, want %#v", got, want)
	}
}

func TestEvaluatePackWeightedComparisonRejectsPreviousCombinedOverflow(t *testing.T) {
	alternate := strings.NewReplacer(`"inventory"`, `"alternate"`, `[3,1,7,9]`, `[3,1,7,6]`).Replace(weightedPreviewFixture)
	payload := strings.TrimSuffix(weightedPreviewFixture, `]}`) + "," + strings.TrimPrefix(alternate, `{"rules":[`)
	previous, _ := writeWeightedPreviewFixture(t, weightedPreviewFixtureSchema, payload)
	current, _ := writeCompareFixture(t, "synthetic.rules", "2", previewFixture)
	args := []string{"--manifest", current, "--previous-manifest", previous}
	// Both rules accept 31000 because the only weight that differs is applied to a zero digit.
	input := "TOKEN_42 " + strings.Repeat("31000 ", 5000)
	out, stderr, err := executePackPreview(input, args...)
	if err != nil || stderr != "" {
		t.Fatalf("comparison at combined limit failed: %v; stderr %q", err, stderr)
	}
	var got packPreviewComparison
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if !got.ComparisonAtLimit || !got.Previous.AtLimit || len(got.Previous.Matches) != 10000 {
		t.Fatalf("expected 10000 previous matches at the combined limit, got %d (previous at limit %t, comparison at limit %t)", len(got.Previous.Matches), got.Previous.AtLimit, got.ComparisonAtLimit)
	}
	assertPackPreviewRejected(t, input+"12340", args...)
}
