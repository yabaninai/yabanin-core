package guardhooks

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
	got, err := EvaluateRequestBuiltins(Invocation{
		Context: unapproved, Version: RuntimeVersion, Phase: PhaseBefore, Kind: ContentText, Text: "500100732259",
	})
	require.ErrorIs(t, err, errUnapprovedReplacement)
	require.Equal(t, Evaluation{}, got)
}

func TestEvaluateRequestBuiltinsKeepsCredentialsAndUsesPinnedINN(t *testing.T) {
	hook := replacementParityHook(t)
	const text = `500100732217 500100732259 {"api_key":"fixture"}`
	const (
		legacy = "ru:inn12"
		active = "pack:ru:inn12"
	)
	credential := Finding{Category: CatCredential, Start: 27, End: 46, Confidence: 1, Detector: "credential:key-value"}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want []Finding
	}{
		{"default", t.Context(), []Finding{
			credential,
			{Category: CatINNSNILS, Start: 0, End: 12, Confidence: 1, Locale: "ru", Detector: "ru:inn"},
			{Category: CatINNSNILS, Start: 0, End: 12, Confidence: 0.6, Locale: "ru", Detector: legacy},
			{Category: CatINNSNILS, Start: 13, End: 25, Confidence: 1, Locale: "ru", Detector: legacy},
		}},
		{"pinned", WithRequestHook(t.Context(), hook), []Finding{
			credential,
			{Category: CatINNSNILS, Start: 13, End: 25, Confidence: 1, Locale: "ru", Detector: active},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EvaluateRequestBuiltins(Invocation{
				Context: tc.ctx, Version: RuntimeVersion, Phase: PhaseBefore, Kind: ContentText, Text: text,
			})
			require.NoError(t, err)
			require.Equal(t, VerdictAllow, got.Verdict)
			require.ElementsMatch(t, tc.want, got.Findings)
		})
	}
	got, err := EvaluateRequestBuiltins(Invocation{Version: RuntimeVersion, Phase: PhaseBefore, Kind: ContentText, Text: text})
	require.EqualError(t, err, "guardrails: nil context")
	require.Equal(t, Evaluation{}, got)
}
