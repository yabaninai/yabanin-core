// Package packpreview evaluates supplied pack detectors without activating them.
package packpreview

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"

	"github.com/reireirei/yabanin/pkg/guardhooks"
)

var errPreview = errors.New("pack preview: invalid input or evaluation failed")

// Match identifies a rule and its half-open byte span in the sample.
type Match struct {
	RuleID      string `json:"rule_id"`
	RuleVersion string `json:"rule_version"`
	Start       int    `json:"start_byte"`
	End         int    `json:"end_byte"`
}

// Evaluator runs only the detectors provided at construction.
type Evaluator struct {
	evaluator *guardhooks.Evaluator
	ids       []guardhooks.RuleVersion
}

type detector struct {
	guardhooks.VersionedDetector
	index string
}

func (d detector) RequiresCompleteFindings() bool {
	required, ok := d.VersionedDetector.(interface{ RequiresCompleteFindings() bool })
	return ok && required.RequiresCompleteFindings()
}

func (d detector) Detect(in guardhooks.Invocation) ([]guardhooks.Finding, error) {
	findings, err := d.VersionedDetector.Detect(in)
	for i := range findings {
		findings[i].Detector = d.index
	}
	return findings, err
}

func nilDetector(d guardhooks.VersionedDetector) bool {
	if d == nil {
		return true
	}
	v := reflect.ValueOf(d)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

func safeID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-:"
	for _, c := range s {
		if !strings.ContainsRune(alphabet, c) {
			return false
		}
	}
	return true
}

// New validates detector identities and constructs an offline evaluator.
func New(detectors []guardhooks.VersionedDetector) (*Evaluator, error) {
	wrapped := make([]guardhooks.VersionedDetector, 0, len(detectors))
	ids := make([]guardhooks.RuleVersion, 0, len(detectors))
	for i, d := range detectors {
		if nilDetector(d) {
			return nil, errPreview
		}
		id := d.Identity()
		if !safeID(id.PackID) || !safeID(id.PackVersion) || !safeID(id.RuleID) || !safeID(id.RuleVersion) {
			return nil, errPreview
		}
		ids = append(ids, id)
		wrapped = append(wrapped, detector{VersionedDetector: d, index: strconv.Itoa(i)})
	}
	evaluator, err := guardhooks.NewEvaluator(wrapped...)
	if err != nil {
		return nil, errPreview
	}
	return &Evaluator{evaluator: evaluator, ids: ids}, nil
}

// Evaluate returns ordered matches without exposing sample content in errors.
// The caller is responsible for validating the sample length.
func (e *Evaluator) Evaluate(ctx context.Context, text string) ([]Match, error) {
	if e == nil {
		return nil, errPreview
	}
	result, err := e.evaluator.Evaluate(guardhooks.Invocation{
		Context: ctx, Version: guardhooks.RuntimeVersion,
		Phase: guardhooks.PhaseBefore, Kind: guardhooks.ContentText, Text: text,
	})
	if err != nil {
		return nil, errPreview
	}
	return matches(result.Findings, e.ids)
}

func matches(findings []guardhooks.Finding, ids []guardhooks.RuleVersion) ([]Match, error) {
	out := make([]Match, 0, len(findings))
	for _, finding := range findings {
		index, err := strconv.Atoi(finding.Detector)
		if err != nil || index < 0 || index >= len(ids) {
			return nil, errPreview
		}
		id := ids[index]
		out = append(out, Match{RuleID: id.RuleID, RuleVersion: id.RuleVersion, Start: finding.Start, End: finding.End})
	}
	return out, nil
}
