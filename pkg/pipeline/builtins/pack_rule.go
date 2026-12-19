package builtins

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/pipeline"
)

// PackRule pins one reviewed weighted rule. Digest is the lowercase canonical
// manifest SHA-256. A nil verifier accepts only unsigned preview.1 packs.
type PackRule struct {
	ManifestPath string
	Verifier     guardhooks.SignatureVerifier
	Digest       string
	Rule         guardhooks.RuleVersion
}

// RegisterPackRule verifies the pack once and returns its policy detector name.
// The factory retains only the selected evaluator. Its sole optional policy
// parameter is action ("flag" by default, or "deny").
func RegisterPackRule(reg *pipeline.Registry, cfg PackRule) (string, error) {
	if reg == nil {
		return "", errors.New("pack rule: missing registry")
	}
	pack, detectors, err := guardhooks.LoadDetectorPackPreview(cfg.ManifestPath, cfg.Verifier)
	if err != nil {
		return "", fmt.Errorf("pack rule: load: %w", err)
	}
	schema := pack.Manifest.SchemaVersion
	if schema != guardhooks.WeightedPackManifestVersion && schema != guardhooks.ReplacementPackManifestVersion {
		return "", errors.New("pack rule: weighted preview schema required")
	}
	if cfg.Digest != pack.Digest {
		return "", errors.New("pack rule: canonical digest mismatch")
	}
	evaluator, err := selectPackRule(detectors, cfg.Rule)
	if err != nil {
		return "", err
	}
	// The policy hash covers the detector name. The digest binds both versions.
	name := "pack/" + pack.Digest + "/" + cfg.Rule.RuleID
	if err := reg.Register(name, func(params map[string]any) (pipeline.Step, error) {
		action, err := packRuleAction(params)
		if err != nil {
			return nil, err
		}
		return &packRuleStep{name: name, evaluator: evaluator, action: action, rule: cfg.Rule}, nil
	}); err != nil {
		return "", err
	}
	return name, nil
}

func selectPackRule(detectors []guardhooks.VersionedDetector, id guardhooks.RuleVersion) (*guardhooks.Evaluator, error) {
	var selected guardhooks.VersionedDetector
	for _, detector := range detectors {
		if detector.Identity() != id {
			continue
		}
		if selected != nil {
			return nil, errors.New("pack rule: ambiguous rule identity")
		}
		selected = detector
	}
	if selected == nil {
		return nil, errors.New("pack rule: exact rule identity not found")
	}
	return guardhooks.NewEvaluator(selected)
}

func packRuleAction(params map[string]any) (pipeline.Action, error) {
	if len(params) == 0 {
		return pipeline.ActionFlag, nil
	}
	raw, ok := params["action"].(string)
	if !ok || len(params) != 1 {
		return "", errors.New("pack rule: only a string action parameter is supported")
	}
	action := pipeline.Action(raw)
	if action != pipeline.ActionFlag && action != pipeline.ActionDeny {
		return "", errors.New("pack rule: action must be flag or deny")
	}
	return action, nil
}

type packRuleStep struct {
	rule guardhooks.RuleVersion
	pipeline.DetectorBase
	name      string
	evaluator *guardhooks.Evaluator
	action    pipeline.Action
}

func (s *packRuleStep) PolicyRuleBinding() (packID, ruleID, source string) {
	return s.rule.PackID, s.rule.RuleID, s.name
}

func (s *packRuleStep) Name() string { return s.name }

func (s *packRuleStep) Run(ctx context.Context, p *pipeline.Pipeline, in *pipeline.Payload, out *pipeline.Result) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if in == nil || in.Kind != pipeline.KindRequest {
		return nil
	}
	text, err := packRuleText(in)
	if err != nil {
		return err
	}
	result, err := s.evaluator.Evaluate(guardhooks.Invocation{
		Context: ctx, Version: guardhooks.RuntimeVersion, Phase: guardhooks.PhaseBefore,
		Kind: guardhooks.ContentText, Text: text,
	})
	if err != nil {
		return err
	}

	pending := make([]pipeline.Finding, len(result.Findings))
	for i, f := range result.Findings {
		pending[i] = finding(p.StepID(), string(f.Category), sevHigh, span(f.Start, f.End), "", s.action)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	out.Findings = append(out.Findings, pending...)
	return nil
}

// Bound the selected projection before payloadText allocates a joined string.
func packRuleText(in *pipeline.Payload) (string, error) {
	const limit = defRegexMaxInput
	size := 0
	for _, m := range in.Messages {
		if m.Content == "" {
			continue
		}
		if size != 0 {
			size++
		}
		if len(m.Content) > limit-size {
			return "", errors.New("pack rule: message text exceeds 1 MiB")
		}
		size += len(m.Content)
	}
	if size == 0 && len(in.Body) > limit {
		return "", errors.New("pack rule: body exceeds 1 MiB")
	}
	text := payloadText(in)
	if len(text) > limit || !utf8.ValidString(text) || strings.IndexByte(text, 0) >= 0 {
		return "", errors.New("pack rule: expected at most 1 MiB of UTF-8 text without NUL")
	}
	return text, nil
}
