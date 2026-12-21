// Package profile loads digest-pinned vertical policies and their local operators.
// Successful program transforms may update and return caller-owned metadata; callers must serialize access.
// Units and key prefixes count bytes (keys may split UTF-8); hints count runes.
// legacy_raw_strings may emit malformed JSON; consumers requiring safe JSON must use json_v1.
package profile

import (
	"context"
	jsonv2 "encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
)

// Pack binds immutable profile instructions to instance-local state.
type Pack struct {
	id, version       string
	name, description string
	region            policy.Region
	defaults          policy.ResidencyRule
	matcher           matcher
	report            reportLabels
	program           *Program
}

var _ verticals.Vertical = (*Pack)(nil)

// ID returns the selected pack identifier.
func (p *Pack) ID() string { return p.id }

// Version returns the document's pack revision.
func (p *Pack) Version() string { return p.version }

// Region returns the registration jurisdiction.
func (p *Pack) Region() policy.Region { return p.region }

// Name returns the display name.
func (p *Pack) Name() string { return p.name }

// Description returns the description supplied by the pack.
func (p *Pack) Description() string { return p.description }

// DefaultRules returns a copy that callers may change independently.
func (p *Pack) DefaultRules() policy.ResidencyRule {
	rules := p.defaults
	rules.AllowedJurisdictions = slices.Clone(rules.AllowedJurisdictions)
	rules.AllowedModelFamilies = slices.Clone(rules.AllowedModelFamilies)
	rules.BlacklistedCountries = slices.Clone(rules.BlacklistedCountries)
	return rules
}

// Evaluate checks admission; a call override replaces residency data without changing the evaluator.
func (p *Pack) Evaluate(_ context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	if p == nil || p.id == "" {
		return policy.Decision{Reason: ErrUnavailable.Error()}
	}
	if p.program != nil {
		if override == nil {
			override = &p.defaults
		}
		return p.program.evaluate(in, override, policy.Decision{PackID: p.id, Region: p.region})
	}
	allowed := p.defaults.AllowedJurisdictions
	if override != nil {
		allowed = override.AllowedJurisdictions
	}
	result := policy.Decision{PackID: p.id, Region: p.region}
	result.Allowed = len(allowed) == 0 || policy.RegionIn(in.ModelRegion, allowed)
	if !result.Allowed {
		result.Violations = []string{fmt.Sprintf("model region %q not in allowed jurisdictions", in.ModelRegion)}
	}
	return result
}

type marker struct {
	literal, folded string
}

type matcher struct {
	source   string
	markers  []marker
	metadata map[string]string
	deny     denial
}

func (m *matcher) match(in verticals.Request) string {
	text := in.Prompt
	if m.source == "prompt_system" {
		text += " " + in.SystemPrompt
	}
	folded := strings.ToLower(text)
	for _, term := range m.markers {
		if strings.Contains(folded, term.folded) {
			return term.literal
		}
	}
	return ""
}

// Transform preserves the caller's context and writes annotations to its metadata map.
func (p *Pack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	if p == nil || p.id == "" {
		return ctx, verticals.Response{Deny: true, DenyReason: ErrUnavailable.Error()}, ErrUnavailable
	}
	if p.program != nil {
		resp, err := p.program.transform(ctx, in)
		return ctx, resp, err
	}
	term := p.matcher.match(in)
	if term != "" {
		if in.Metadata == nil {
			in.Metadata = make(map[string]string)
		}
		maps.Copy(in.Metadata, p.matcher.metadata)
		if d := p.matcher.deny; d.MarkerKey != "" {
			in.Metadata[d.MarkerKey] = term
			reason := d.ReasonPrefix + " " + strconv.Quote(term) + " " + d.ReasonSuffix
			return ctx, verticals.Response{Deny: true, DenyReason: reason, Metadata: in.Metadata},
				fmt.Errorf("%s %s", d.ErrorPrefix, term)
		}
	}
	return ctx, verticals.Response{Model: in.ModelRequested, Prompt: in.Prompt, Metadata: in.Metadata}, nil
}

// Report preserves the vertical export's field order and declared string encoding.
func (p *Pack) Report(_ context.Context, orgID, from, until, _ string) ([]byte, error) {
	if p == nil || p.id == "" {
		return nil, ErrUnavailable
	}
	if p.program != nil {
		return p.program.Report(orgID, from, until, ReportOptions{})
	}
	report := struct {
		Vertical   string `json:"vertical"`
		OrgID      string `json:"org_id"`
		From       string `json:"from"`
		Until      string `json:"until"`
		Compliance string `json:"compliance"`
	}{p.report.Vertical, orgID, from, until, p.report.Compliance}
	data, err := jsonv2.Marshal(report)
	if err != nil {
		return nil, ErrInvalid
	}
	return data, nil
}
