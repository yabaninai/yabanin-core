package profile

import (
	"encoding/json/jsontext"
	"fmt"
	"strings"

	"github.com/reireirei/yabanin/pkg/policy"
)

type evaluation struct {
	Reason    string           `json:"reason"`
	Separator *string          `json:"separator"`
	Checks    []jsontext.Value `json:"checks"`
	compiled  []check
}
type instruction struct {
	Op      string `json:"op"`
	Message string `json:"message"`
}
type check struct {
	instruction
	State string `json:"state"`
	Field string `json:"field"`
}

func (e *evaluation) compile(p *Program) error {
	if e.Checks == nil || len(e.Checks) > 32 {
		return invalidField("program.evaluate.checks")
	}
	if !e.validReason() {
		return invalidField("program.evaluate.reason")
	}
	for i, raw := range e.Checks {
		c := check{}
		if !c.compile(raw, p) || c.Op == "require_member" {
			return invalidOperator(fmt.Sprintf("program.evaluate.checks[%d]", i), "op", discriminator(raw, "op"), "set_allow", "region_allow", "family_allow", "region_block_each")
		}
		e.compiled = append(e.compiled, c)
	}
	e.Checks = nil
	return nil
}

func (e evaluation) validReason() bool {
	switch e.Reason {
	case "join":
		return e.Separator != nil && len(*e.Separator) <= 64
	case "empty":
		return e.Separator == nil
	}
	return false
}

func (c *check) compile(raw jsontext.Value, p *Program) bool {
	switch discriminator(raw, "op") {
	case "region_allow", "family_allow", "region_block_each":
		if strict(raw, &c.instruction) != nil {
			return false
		}
	case "set_allow", "require_member":
		if strict(raw, c) != nil || p.sets[c.State] == nil || !keyField(c.Field) {
			return false
		}
	default:
		return false
	}
	return quotedMessage(c.Message)
}
func keyField(field string) bool { return field == "org_id" || field == "model_requested" }
func keyValue(field, org, model string) string {
	if field == "org_id" {
		return org
	}
	return model
}

func (p *Program) evaluate(in policy.EvalContext, r *policy.ResidencyRule, d policy.Decision) policy.Decision {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, c := range p.evaluation.compiled {
		d.Violations = c.appendViolations(p, in, r, d.Violations)
	}
	d.Allowed = len(d.Violations) == 0
	if p.evaluation.Reason == "join" {
		d.Reason = strings.Join(d.Violations, *p.evaluation.Separator)
	}
	return d
}
func (c check) appendViolations(p *Program, in policy.EvalContext, r *policy.ResidencyRule, out []string) []string {
	switch c.Op {
	case "region_allow":
		if len(r.AllowedJurisdictions) > 0 && !policy.RegionIn(in.ModelRegion, r.AllowedJurisdictions) {
			return append(out, fmt.Sprintf(c.Message, in.ModelRegion))
		}
	case "family_allow":
		if len(r.AllowedModelFamilies) > 0 && !policy.FamilyIn(in.UpstreamFamily, r.AllowedModelFamilies) {
			return append(out, fmt.Sprintf(c.Message, in.UpstreamFamily))
		}
	case "region_block_each":
		return c.blocked(in.ModelRegion, r.BlacklistedCountries, out)
	case "set_allow":
		v := keyValue(c.Field, in.OrgID, in.ModelRequested)
		if !member(p.sets[c.State], v) {
			return append(out, fmt.Sprintf(c.Message, v))
		}
	}
	return out
}
func (c check) blocked(region policy.Region, list []policy.Region, out []string) []string {
	for _, r := range list {
		if r == region {
			out = append(out, fmt.Sprintf(c.Message, r))
		}
	}
	return out
}
