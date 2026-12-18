package guardhooks

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestRequestHookSelection(t *testing.T) {
	h := replacementParityHook(t)
	first := WithRequestHook(t.Context(), h)
	next := WithRequestHook(first, New(ModeDeny))
	if got, bound := RequestHook(next); !bound || got != h {
		t.Fatal("changed an in-flight selection")
	}
	absent := WithRequestHook(t.Context(), nil)
	if got, bound := RequestHook(WithRequestHook(absent, h)); !bound || got != nil {
		t.Fatal("changed an absent selection")
	}
	if _, bound := RequestHook(t.Context()); bound {
		t.Fatal("wrote request state to parent")
	}
}
func TestRequestPolicyScope(t *testing.T) {
	next := WithRequestHook(t.Context(), replacementParityHook(t))
	absent := WithRequestHook(t.Context(), nil)
	const text = "500100732217 500100732259"
	actual, err := PolicyFindings(next, text)
	if err != nil {
		t.Fatal(err)
	}
	if len(actual) != 1 || actual[0].Start != 13 || actual[0].End != 25 || actual[0].Detector != "pack:ru:inn12" {
		t.Error("unexpected selected rule or range")
	}
	defaults, err := PolicyFindings(absent, text)
	if err != nil || !slices.Equal(defaults, FindAll(text, DefaultDetectors())) {
		t.Error("changed unbound policy")
	}
}

func TestRequestPolicyFailure(t *testing.T) {
	h := replacementParityHook(t)
	ctx := WithRequestHook(t.Context(), h)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := PolicyFindings(canceled, ""); !errors.Is(err, context.Canceled) {
		t.Error("ignored cancellation")
	}
	excessive := strings.Repeat("500100732258 ", MaxFindingsPerDetection+1)
	if findings, err := PolicyFindings(ctx, excessive); err == nil || len(findings) != 0 {
		t.Error("candidate budget returned partial findings")
	}
	source, verifier := replacementParitySource(t, ReplacementPackManifestVersion, true)
	_, detectors, err := LoadDetectorPackWithVerifier(source.Root, source.Manifest, verifier)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := NewEvaluator(detectors...)
	if err != nil {
		t.Fatal(err)
	}
	unapproved := WithRequestHook(t.Context(), NewWithEvaluator(ModeLog, preview))
	if _, err := PolicyFindings(unapproved, ""); !errors.Is(err, errUnapprovedReplacement) {
		t.Error("unapproved policy replacement")
	}
}
