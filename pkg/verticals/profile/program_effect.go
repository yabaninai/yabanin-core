package profile

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
)

// ErrRedaction reports that a required pattern still matches the redacted text.
var ErrRedaction = errors.New("vertical profile: mandatory redaction still matches")

func (x *pipeline) validateEffect() error {
	if len(x.rewrites) == 0 {
		if x.Effect != "" || x.Conflict != nil {
			return invalidField("transform.effect requires a rewrite")
		}
		return nil
	}
	switch x.Effect {
	case "mandatory":
		return x.validateMandatory()
	case "advisory":
		if x.Conflict != nil {
			return invalidField("transform.conflict")
		}
		if x.Response != nil && x.Response.Prompt != "original" {
			return fmt.Errorf("%w: advisory transform.response.prompt", ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: transform.effect", ErrInvalid)
	}
	return nil
}

func (x *pipeline) validateMandatory() error {
	if x.Response != nil && x.Response.Prompt != "rewritten" {
		return invalidField("transform.response.prompt must be rewritten")
	}
	if x.Conflict == nil || *x.Conflict == "disjoint" {
		if !independentRules(x.rewrites) {
			return invalidField("potentially overlapping mandatory rewrites")
		}
		return nil
	}
	if *x.Conflict != "sequential" {
		return invalidField("transform.conflict")
	}
	checked := map[string]bool{}
	for _, r := range x.rewrites {
		if checked[r.Replacement] {
			continue
		}
		if !safeReplacement(r.Replacement, x.rewrites) {
			return invalidField("transform.conflict.sequential replacement")
		}
		checked[r.Replacement] = true
	}
	return nil
}

func safeReplacement(text string, rules []expression) bool {
	if text == "" {
		return false
	}
	for _, r := range rules {
		if r.re.MatchString(text) {
			return false
		}
	}
	return true
}

// Distinct mandatory rules must have provably disjoint consumed alphabets. A single rule uses RE2's non-overlapping spans.
func independentRules(rules []expression) bool {
	if len(rules) < 2 {
		return true
	}
	var used [129]bool
	for _, r := range rules {
		tree, err := syntax.Parse(r.Pattern, syntax.Perl)
		var chars [129]bool
		if err != nil || !consumedAlphabet(tree, &chars) {
			return false
		}
		for i, on := range chars {
			if used[i] && on {
				return false
			}
			used[i] = used[i] || on
		}
	}
	return true
}

// Non-ASCII shares one bucket; unsupported or nullable forms cannot establish disjointness.
func consumedAlphabet(r *syntax.Regexp, chars *[129]bool) bool {
	switch r.Op {
	case syntax.OpLiteral:
		if r.Flags&syntax.FoldCase != 0 {
			return false
		}
		for _, v := range r.Rune {
			chars[min(v, 128)] = true
		}
		return len(r.Rune) > 0
	case syntax.OpCharClass:
		for i := 0; i < len(r.Rune); i += 2 {
			for v := min(r.Rune[i], 128); v <= min(r.Rune[i+1], 128); v++ {
				chars[v] = true
			}
		}
		return true
	case syntax.OpPlus, syntax.OpConcat, syntax.OpCapture:
		for _, sub := range r.Sub {
			if !consumedAlphabet(sub, chars) {
				return false
			}
		}
		return true
	}
	return false
}

func (t *execution) verifyEffect() error {
	switch t.p.pipeline.Effect {
	case "advisory":
		t.text = t.in.Prompt
		t.annotate("redaction_effect", "advisory")
	case "mandatory":
		return verifyResidual(t.text, t.w, t.p.pipeline.rewrites)
	}
	return nil
}

func verifyResidual(text string, w *workBudget, groups ...[]expression) error {
	// Rule IDs are local to each matcher; copies of a rule share its compiled regexp.
	seen := map[*regexp.Regexp]bool{}
	for _, rules := range groups {
		for _, r := range rules {
			if seen[r.re] {
				continue
			}
			seen[r.re] = true
			if err := w.charge(len(text)); err != nil {
				return err
			}
			if r.re.MatchString(text) {
				return ErrRedaction
			}
		}
	}
	return nil
}
