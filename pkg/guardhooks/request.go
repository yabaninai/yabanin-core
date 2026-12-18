package guardhooks

import (
	"context"
)

type requestHookKey struct{}
type requestSnapshot struct {
	hook *Hook
}

// WithRequestHook keeps one selection through retries and policy evaluation.
// A nil hook records that no hook was configured at request admission.
func WithRequestHook(ctx context.Context, h *Hook) context.Context {
	if _, bound := RequestHook(ctx); bound {
		return ctx
	}
	return context.WithValue(ctx, requestHookKey{}, requestSnapshot{hook: h})
}

// RequestHook returns the original selection and whether admission pinned it.
func RequestHook(ctx context.Context) (*Hook, bool) {
	snapshot, ok := ctx.Value(requestHookKey{}).(requestSnapshot)
	return snapshot.hook, ok
}

// EvaluateRequestBuiltins preserves credential and taxonomy detectors while
// honoring the approved rule revision selected at admission.
func EvaluateRequestBuiltins(in Invocation) (Evaluation, error) {
	if in.Context == nil {
		return EvaluateBuiltins(in)
	}
	h, _ := RequestHook(in.Context)
	if h == nil || h.evaluator == nil || h.evaluator.replacement == nil {
		return EvaluateBuiltins(in)
	}
	rule := h.evaluator.replacement
	if !rule.authorized {
		return Evaluation{}, errUnapprovedReplacement
	}
	ds := wrapBuiltins(defaultDetectors(true))
	selected, err := newEvaluator(append(ds, rule), rule)
	if err != nil {
		return Evaluation{}, err
	}
	return selected.Evaluate(in)
}

// PolicyFindings applies the national PII detector set to the current request.
// Additive guard rules are outside this policy's scope.
func PolicyFindings(ctx context.Context, text string) ([]Finding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h, _ := RequestHook(ctx)
	if h == nil || h.evaluator == nil || h.evaluator.replacement == nil {
		return FindAll(text, DefaultDetectors()), nil
	}
	rule := h.evaluator.replacement
	if !rule.authorized {
		return nil, errUnapprovedReplacement
	}
	in := Invocation{Context: ctx, Version: RuntimeVersion, Phase: PhaseBefore, Kind: ContentText, Text: text}
	return rule.policyFindings(in)
}

func (r *inn12Replacement) policyFindings(in Invocation) ([]Finding, error) {
	result := Evaluation{Version: RuntimeVersion}
	e := Evaluator{requireComplete: true}
	if _, err := e.collectFindings(&result, r, in, len(in.Text)); err != nil {
		return nil, err
	}
	for _, d := range defaultDetectors(true) {
		if _, err := e.collectFindings(&result, builtinAdapter{d}, in, len(in.Text)); err != nil {
			return nil, err
		}
	}
	if err := in.Context.Err(); err != nil {
		return nil, err
	}
	return orderedFindings(result.Findings), nil
}
