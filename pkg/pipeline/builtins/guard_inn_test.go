package builtins

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

func pinnedINN12Request(t *testing.T) context.Context {
	t.Helper()
	cfg := signedINN12Pack(t)
	root := filepath.Dir(cfg.ManifestPath)
	manifest, err := guardhooks.ReadPackManifest(root)
	require.NoError(t, err)
	pinned, err := guardhooks.WithReplacementPins(cfg.Verifier, inn12ReplacementDigest)
	require.NoError(t, err)
	hook, err := guardhooks.LoadPackHookWithVerifier(guardhooks.ModeRedact, pinned,
		[]guardhooks.PackSource{{Root: root, Manifest: manifest}})
	require.NoError(t, err)
	return guardhooks.WithRequestHook(t.Context(), hook)
}

func TestNationalPIIRequestINN12(t *testing.T) {
	engine := testEngine(t)
	policy, err := engine.CompilePolicy(packRuleRegistrationPolicy(NameNationalPII, map[string]any{"action": "deny"}))
	require.NoError(t, err)
	pinned := pinnedINN12Request(t)
	const legacyOnly = "500100732217"
	const mixed = "ИНН 500100732259 / " + legacyOnly + " / 500100732258"
	corrected := pipeline.Finding{Step: "s1", Category: "innsnils", Severity: "high", Span: "7:19", Action: pipeline.ActionDeny}
	legacy := pipeline.Finding{Step: "s1", Category: "innsnils", Severity: "high", Span: "22:34", Action: pipeline.ActionDeny}
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		text    string
		verdict pipeline.Action
		want    []pipeline.Finding
	}{
		{"default", t.Context(), mixed, pipeline.ActionDeny, []pipeline.Finding{corrected, legacy}},
		{"replacement", pinned, mixed, pipeline.ActionDeny, []pipeline.Finding{corrected}},
		{"legacy-only", pinned, legacyOnly, pipeline.ActionAllow, nil},
		{"fresh-request", t.Context(), mixed, pipeline.ActionDeny, []pipeline.Finding{corrected, legacy}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := engine.Run(tc.ctx, []pipeline.Compiled{policy}, reqPayload(tc.text))
			assertRan(t, got)
			require.Equal(t, tc.verdict, got.Verdict)
			if !slices.Equal(got.Findings, tc.want) {
				t.Fatal("wrong INN-12 spans, action or evidence for the request selection")
			}
		})
	}
}

func TestNationalPIIOverlappingINN12Evidence(t *testing.T) {
	ctx := pinnedINN12Request(t)
	engine := testEngine(t)
	policy, err := engine.CompilePolicy(packRuleRegistrationPolicy(NameNationalPII, nil))
	require.NoError(t, err)
	// Both PANs pass Luhn. Only the first contains an independently matched INN-12.
	const unrelated = "4080 500100732258"
	got := engine.Run(ctx, []pipeline.Compiled{policy}, reqPayload("4030 500100732259 / "+unrelated))
	assertRan(t, got)
	want := []pipeline.Finding{
		{Step: "s1", Category: "pan", Severity: "high", Span: "0:17", Action: pipeline.ActionFlag},
		{Step: "s1", Category: "innsnils", Severity: "high", Span: "5:17", Action: pipeline.ActionFlag},
		{Step: "s1", Category: "pan", Severity: "high", Span: "20:37", Evidence: unrelated, Action: pipeline.ActionFlag},
	}
	if !slices.Equal(got.Findings, want) {
		t.Fatal("only findings overlapping the matched INN-12 must omit evidence")
	}
}

func TestNationalPIIRequestINN12Mask(t *testing.T) {
	engine := testEngine(t)
	spec := packRuleRegistrationPolicy(NameNationalPII, map[string]any{"action": "mask"})
	spec.Steps = append(spec.Steps, pipeline.StepSpec{ID: "s2", Mutator: NameRedact})
	policy, err := engine.CompilePolicy(spec)
	require.NoError(t, err)
	got := engine.Run(pinnedINN12Request(t), []pipeline.Compiled{policy},
		reqPayload("ИНН 500100732217 / 500100732259 / 7707083893"))
	require.Len(t, got.Trace, 2)
	assertAllRan(t, got)
	require.Equal(t, pipeline.ActionMask, got.Verdict)
	if content(t, got) != "ИНН 500100732217 / [REDACTED:innsnils:1] / [REDACTED:innsnils:2]" {
		t.Fatal("expected masking of the selected INN-12 and unchanged INN-10 rule")
	}
}

func TestNationalPIIRequestINN12Failures(t *testing.T) {
	ctx := pinnedINN12Request(t)
	step, err := NewNationalPII(nil)
	require.NoError(t, err)
	before := pipeline.Finding{Step: "prior"}
	out := &pipeline.Result{Findings: []pipeline.Finding{before}}
	overLimit := reqPayload(strings.Repeat("500100732259 ", 10001))
	require.ErrorContains(t, step.Run(ctx, &pipeline.Pipeline{}, overLimit, out), "weighted rule candidate limit exceeded")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, step.Run(canceled, &pipeline.Pipeline{}, reqPayload(validINN10), out), context.Canceled)
	if !slices.Equal(out.Findings, []pipeline.Finding{before}) {
		t.Fatal("failed or canceled scan changed prior findings")
	}
}
