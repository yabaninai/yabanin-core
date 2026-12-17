package trcli

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGuardsSummary_CarriesCountersAndGateState(t *testing.T) {
	report := guardReport{
		TP: 3, FP: 0, FN: 1, TN: 2,
		Precision: 1, Recall: 0.75,
		ByType: map[string]guardTypeStat{
			"secret": {TP: 2, FN: 1},
			"pan":    {TP: 1},
			"clean":  {TN: 2},
		},
		DatasetID: "demo",
	}
	summary, err := guardsSummaryFromReport(report, 0.98, 0.90)
	if err != nil {
		t.Fatal(err)
	}
	if [4]int{summary.TP, summary.FP, summary.FN, summary.TN} != [4]int{3, 0, 1, 2} {
		t.Fatalf("counters not carried over: %+v", summary)
	}
	if summary.GatesPassed {
		t.Fatal("recall 0.75 must not pass a 0.90 gate")
	}
	if summary.DatasetID != "demo" || summary.RevisionID != "" {
		t.Fatalf("unexpected identifiers: %+v", summary)
	}
	if summary.ByType["clean"].TN != 2 || summary.ByType["secret"].FN != 1 {
		t.Fatalf("by-type counters not carried over: %+v", summary.ByType)
	}
}

func TestGuardsSummary_PassingGates(t *testing.T) {
	report := guardReport{TP: 1, TN: 1, Precision: 1, Recall: 1, ByType: map[string]guardTypeStat{}}
	summary, err := guardsSummaryFromReport(report, 0.98, 0.90)
	if err != nil {
		t.Fatal(err)
	}
	if !summary.GatesPassed {
		t.Fatal("perfect scores must pass the gates")
	}
}

func TestGuardsSummary_EmitsOneDocumentWithoutSampleText(t *testing.T) {
	secret := "sk-abcdefghijklmnop12345678"
	report := guardReport{
		TP: 1, FP: 1, Precision: 0.5, Recall: 1,
		ByType:        map[string]guardTypeStat{"clean": {FP: 1}},
		Misclassified: []string{"FP(clean): " + secret},
	}
	var out strings.Builder
	err := writeGuardsSummary(&out, report, 0.98, 0.90)
	if err == nil || !strings.Contains(err.Error(), "gate failed") {
		t.Fatalf("expected the shared gate error, got %v", err)
	}
	doc := out.String()
	if strings.Contains(doc, secret) || strings.Contains(doc, "misclassified") {
		t.Fatalf("summary leaked sample-derived details: %s", doc)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(doc), &parsed); err != nil {
		t.Fatalf("output is not one JSON document: %v (%q)", err, doc)
	}
	for _, key := range []string{"tp", "fp", "fn", "true_negatives", "precision", "recall", "by_type", "gates_passed"} {
		if _, ok := parsed[key]; !ok {
			t.Fatalf("missing %q in %s", key, doc)
		}
	}
	if parsed["gates_passed"] != false || parsed["fp"] != float64(1) {
		t.Fatalf("unexpected summary on threshold failure: %s", doc)
	}
}

func TestGuardsSummary_RejectsUnsafeLabels(t *testing.T) {
	for name, label := range map[string]string{
		"file": "/tmp/input", "whitespace": "sample text", "email": "test@example.invalid",
		"control character": "type\x1f",
		"over the bound":    strings.Repeat("a", guardSummaryMaxLabel+1),
	} {
		report := guardReport{ByType: map[string]guardTypeStat{label: {TP: 1}}}
		if _, err := guardsSummaryFromReport(report, 0.98, 0.90); err == nil {
			t.Fatalf("%s: expected unsafe label rejection", name)
		}
	}
	safe := guardReport{ByType: map[string]guardTypeStat{"": {TP: 1}, strings.Repeat("a", guardSummaryMaxLabel): {TN: 1}}}
	if _, err := guardsSummaryFromReport(safe, 0.98, 0.90); err != nil {
		t.Fatalf("bounded and empty labels must be accepted: %v", err)
	}
}

func TestGuardsSummary_RejectsUnsafeIdentifiers(t *testing.T) {
	report := guardReport{DatasetID: "demo\x01", RevisionID: "abc"}
	if _, err := guardsSummaryFromReport(report, 0.98, 0.90); err == nil {
		t.Fatal("expected unsafe dataset_id rejection")
	}
}
