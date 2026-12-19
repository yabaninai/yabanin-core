package packpreview_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/reireirei/yabanin/internal/packpreview"
	"github.com/reireirei/yabanin/pkg/guardhooks"
)

type previewDetector struct {
	id     guardhooks.RuleVersion
	detect func(guardhooks.Invocation) ([]guardhooks.Finding, error)
}

func (d previewDetector) Identity() guardhooks.RuleVersion { return d.id }

func (d previewDetector) Detect(in guardhooks.Invocation) ([]guardhooks.Finding, error) {
	if d.detect == nil {
		return nil, nil
	}
	return d.detect(in)
}

func TestEvaluatePreservesRuleVersionsAndByteOffsets(t *testing.T) {
	type contextKey struct{}
	ctx := context.WithValue(t.Context(), contextKey{}, "preview")
	const text = "é kiwi fig"
	detector := func(version, token string) previewDetector {
		return previewDetector{
			id: guardhooks.RuleVersion{PackID: "sample", PackVersion: "1", RuleID: "fruit", RuleVersion: version},
			detect: func(in guardhooks.Invocation) ([]guardhooks.Finding, error) {
				if in.Context == nil || in.Context.Value(contextKey{}) != "preview" {
					return nil, errors.New("detector did not receive the caller context value")
				}
				if in.Version != guardhooks.RuntimeVersion || in.Phase != guardhooks.PhaseBefore || in.Kind != guardhooks.ContentText || in.Text != text {
					return nil, errors.New("detector did not receive a before-phase text invocation")
				}
				start := strings.Index(in.Text, token)
				return []guardhooks.Finding{{Detector: "fruit", Start: start, End: start + len(token)}}, nil
			},
		}
	}
	evaluator, err := packpreview.New([]guardhooks.VersionedDetector{detector("2", "kiwi"), detector("1", "fig")})
	if err != nil {
		t.Fatal(err)
	}
	got, err := evaluator.Evaluate(ctx, text)
	if err != nil {
		t.Fatal(err)
	}
	want := []packpreview.Match{
		{RuleID: "fruit", RuleVersion: "1", Start: 8, End: 11},
		{RuleID: "fruit", RuleVersion: "2", Start: 3, End: 7},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("matches = %+v, want %+v", got, want)
	}
}

func TestMatchJSONShape(t *testing.T) {
	data, err := json.Marshal(packpreview.Match{RuleID: "fruit", RuleVersion: "2", Start: 0, End: 4})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"rule_id": "fruit", "rule_version": "2", "start_byte": float64(0), "end_byte": float64(4)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("match JSON = %s, want fields %v", data, want)
	}
}

func TestEvaluateNoMatchesMarshalsEmptyArray(t *testing.T) {
	detector := previewDetector{
		id: guardhooks.RuleVersion{PackID: "sample", PackVersion: "1", RuleID: "fruit", RuleVersion: "1"},
	}
	evaluator, err := packpreview.New([]guardhooks.VersionedDetector{detector})
	if err != nil {
		t.Fatal(err)
	}
	matches, err := evaluator.Evaluate(t.Context(), "plain text")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(matches)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "[]" {
		t.Fatalf("no matches marshaled as %s, want []", data)
	}
}

func TestNewRejectsInvalidIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   guardhooks.RuleVersion
	}{
		{"unsafe pack ID", guardhooks.RuleVersion{PackID: "sample/path", PackVersion: "1", RuleID: "fruit", RuleVersion: "1"}},
		{"missing pack version", guardhooks.RuleVersion{PackID: "sample", RuleID: "fruit", RuleVersion: "1"}},
		{"unsafe rule ID", guardhooks.RuleVersion{PackID: "sample", PackVersion: "1", RuleID: "fruit/path", RuleVersion: "1"}},
		{"missing rule version", guardhooks.RuleVersion{PackID: "sample", PackVersion: "1", RuleID: "fruit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := packpreview.New([]guardhooks.VersionedDetector{previewDetector{id: tc.id}}); err == nil {
				t.Fatal("New accepted an invalid detector identity")
			}
		})
	}
}

func TestEvaluateDiscardsEarlierMatchOnDetectorError(t *testing.T) {
	var matched, failedAfterMatch atomic.Bool
	first := previewDetector{
		id: guardhooks.RuleVersion{PackID: "sample", PackVersion: "1", RuleID: "a-match", RuleVersion: "1"},
		detect: func(guardhooks.Invocation) ([]guardhooks.Finding, error) {
			matched.Store(true)
			return []guardhooks.Finding{{Start: 0, End: 3}}, nil
		},
	}
	second := previewDetector{
		id: guardhooks.RuleVersion{PackID: "sample", PackVersion: "1", RuleID: "z-error", RuleVersion: "1"},
		detect: func(guardhooks.Invocation) ([]guardhooks.Finding, error) {
			failedAfterMatch.Store(matched.Load())
			return nil, errors.New("detector failed")
		},
	}
	evaluator, err := packpreview.New([]guardhooks.VersionedDetector{first, second})
	if err != nil {
		t.Fatal(err)
	}
	matches, err := evaluator.Evaluate(t.Context(), "fig")
	if !failedAfterMatch.Load() {
		t.Fatal("failing detector did not run after the matching detector")
	}
	if err == nil || len(matches) != 0 {
		t.Fatalf("Evaluate returned matches %+v, error %v; want an error and no matches", matches, err)
	}
}

func TestNewRejectsMissingDetectors(t *testing.T) {
	for _, d := range []guardhooks.VersionedDetector{nil, (*previewDetector)(nil)} {
		if _, err := packpreview.New([]guardhooks.VersionedDetector{d}); err == nil {
			t.Fatal("accepted missing detector")
		}
	}
}
