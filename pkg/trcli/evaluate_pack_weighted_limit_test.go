package trcli

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestEvaluatePackWeightedCombinedLimit(t *testing.T) {
	const suffix = `,{"rule_id":"short","rule_version":"1","category":"secret","pattern":"\\b[0-9]{3}\\b","weighted_digits":[{"weights":[1,1],"modulus":11,"remainder":10}]}]}`
	payload := strings.TrimSuffix(weightedPreviewFixture, `]}`) + suffix
	path, _ := writeWeightedPreviewFixture(t, weightedPreviewFixtureSchema, payload)
	out, stderr, err := executePackPreview(strings.Repeat("00000 ", 9999)+"123", "--manifest", path)
	if err != nil || stderr != "" {
		t.Fatalf("exact cap: err=%v stderr=%q", err, stderr)
	}
	var report packPreviewReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if !report.AtLimit || len(report.Matches) != 10000 || report.Matches[9999].RuleID != "short" {
		t.Fatalf("exact cap: limit=%t matches=%d", report.AtLimit, len(report.Matches))
	}
	out, stderr, err = executePackPreview(strings.Repeat("00000 ", 10000)+"123", "--manifest", path)
	if !errors.Is(err, errPackPreview) || out != "" || strings.Contains(stderr, "00000") {
		t.Fatalf("overflow: output=%d bytes stderr=%q err=%v", len(out), stderr, err)
	}
}

func TestEvaluatePackWeightedLimitHelp(t *testing.T) {
	out, _, err := executePackPreview("", "--help")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"guardpacks.v1", "guardpacks.v2-preview.1", "10,000", "without a report"} {
		if !strings.Contains(out, want) {
			t.Errorf("help is missing %q", want)
		}
	}
}
