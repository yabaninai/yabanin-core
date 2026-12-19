// Package health adapts the pinned healthcare pattern-redaction profile.
package health

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/internal/installed"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// These constants remain source-compatible; runtime rules and display text come from the profile.
const (
	ID          = "healthcare_phi"
	RegionName  = policy.Region("GLOBAL")
	PackName    = "Healthcare PHI Redaction"
	Description = "PHI redaction for DPDP/PDPA/HIPAA compliance: detects and redacts health-related PII before upstream inference, returns structured violation counts."
)

const (
	shippedDigest = "82d48215455fde9c9e44f469a0e1cdecf1e7ea17cbf59317dd2da1de59045767"
	matcherName   = "phi"
)

// ResidencyRule mirrors policy.ResidencyRule.
type ResidencyRule struct {
	AllowedJurisdictions []policy.Region `json:"allowed_jurisdictions"`
	AllowedModelFamilies []string        `json:"allowed_model_families"`
	DataResidency        policy.Region   `json:"data_residency"`
	CrossBorderAllowed   bool            `json:"cross_border_allowed"`
	BlacklistedCountries []policy.Region `json:"blacklisted_countries"`
}

// DefaultRules returns a copy of the shipped defaults, or an empty rule if unavailable.
func DefaultRules() ResidencyRule { return ResidencyRule(New().DefaultRules()) }

// PHIError describes a pattern match. Sanitized is a legacy flag, not proof of a rewrite.
type PHIError struct {
	Type         string `json:"type"`
	Sanitized    bool   `json:"sanitized"`
	OriginalHint string `json:"original_hint"`
}

// Pack holds a pinned snapshot. The zero value is unavailable.
// Use New or Load for independent instances; value copies share rules and program state.
type Pack struct {
	revision *installed.Revision
	program  *profile.Program
	err      error
}

// New loads the shipped profile. Verification failure leaves the pack unavailable.
func New() *Pack { return bind("", "") }

// Load verifies an operator-pinned file. Pass two empty strings for the shipped file.
func Load(dir, digest string) (*Pack, error) {
	p := bind(dir, digest)
	if p.err != nil {
		return nil, p.err
	}
	return p, nil
}

func bind(dir, digest string) *Pack {
	if dir == "" && digest == "" {
		dir, digest = shippedDirectory(), shippedDigest
		if dir == "" {
			return &Pack{err: fmt.Errorf("vertical pack %s: %w", ID, profile.ErrUnavailable)}
		}
	}
	var snapshot installed.Snapshot
	r := snapshot.Bind(installed.Asset{ID: ID, Region: RegionName, Digest: shippedDigest, AllowProgram: true}, dir, digest)
	program, err := r.Program()
	if err != nil {
		return &Pack{err: err}
	}
	if err := verifyRedactionBinding(dir, r.Digest()); err != nil {
		return &Pack{err: err}
	}
	return &Pack{revision: r, program: program}
}

func shippedDirectory() string {
	if dir, ok := os.LookupEnv("YABANIN_VERTICAL_ASSETS"); ok {
		return dir
	}
	path, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(path), "packs", "verticals")
}

func (p *Pack) unavailable() error {
	if p == nil {
		return profile.ErrUnavailable
	}
	if p.err != nil {
		return p.err
	}
	if p.revision == nil {
		return profile.ErrUnavailable
	}
	return nil
}

// ID returns the stable pack identifier.
func (p *Pack) ID() string { return ID }

// Region returns the registration jurisdiction, not the set of allowed destinations.
func (p *Pack) Region() policy.Region { return RegionName }

// Name returns the verified title or an empty string when unavailable.
func (p *Pack) Name() string {
	if p.unavailable() != nil {
		return ""
	}
	return p.revision.Name()
}

// Description returns the verified summary or an empty string when unavailable.
func (p *Pack) Description() string {
	if p.unavailable() != nil {
		return ""
	}
	return p.revision.Description()
}

// DefaultRules returns a copy of the active residency rules.
func (p *Pack) DefaultRules() policy.ResidencyRule {
	if p.unavailable() != nil {
		return policy.ResidencyRule{}
	}
	return p.revision.DefaultRules()
}

// SetRules replaces this instance's residency rules without changing its pin.
func (p *Pack) SetRules(r ResidencyRule) {
	if p.unavailable() == nil {
		p.revision.SetRules(policy.ResidencyRule(r))
	}
}

// Evaluate checks the verified policy, preferring a call override to the instance rules.
func (p *Pack) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	if p.unavailable() != nil {
		return policy.Decision{PackID: ID, Region: RegionName, Reason: profile.ErrUnavailable.Error()}
	}
	return p.revision.Evaluate(ctx, in, override)
}

// DetectPHI preserves the legacy signature and panics instead of hiding a host failure.
func (p *Pack) DetectPHI(text string) []PHIError {
	findings, err := p.DetectPHIChecked(text)
	if err != nil {
		panic(err)
	}
	return findings
}

// DetectPHIChecked returns findings in rule order and then in occurrence order.
func (p *Pack) DetectPHIChecked(text string) ([]PHIError, error) {
	if err := p.unavailable(); err != nil {
		return nil, err
	}
	findings, err := p.program.Findings(matcherName, verticals.Request{Prompt: text})
	if err != nil {
		return nil, err
	}
	return phiErrors(findings), nil
}

// RedactPHI preserves the legacy signature and panics instead of returning unchecked text.
func (p *Pack) RedactPHI(text string) (string, []PHIError) {
	redacted, findings, err := p.RedactPHIChecked(text)
	if err != nil {
		panic(err)
	}
	return redacted, findings
}

// RedactPHIChecked returns verified rewritten text and findings from the original input.
func (p *Pack) RedactPHIChecked(text string) (string, []PHIError, error) {
	if err := p.unavailable(); err != nil {
		return "", nil, err
	}
	redacted, findings, err := p.program.Redact(matcherName, text)
	if err != nil {
		return "", nil, err
	}
	return redacted, phiErrors(findings), nil
}

func phiErrors(findings []profile.Finding) []PHIError {
	if len(findings) == 0 {
		return nil
	}
	out := make([]PHIError, len(findings))
	for i, f := range findings {
		out[i] = PHIError{Type: f.Type, Sanitized: true, OriginalHint: f.Hint}
	}
	return out
}

// Transform runs the verified redaction pipeline.
func (p *Pack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	if err := p.unavailable(); err != nil {
		return ctx, verticals.Response{Deny: true, DenyReason: profile.ErrUnavailable.Error()}, err
	}
	return p.revision.Transform(ctx, in)
}

// Report returns the verified export for the supplied arguments.
func (p *Pack) Report(ctx context.Context, orgID, from, until, mode string) ([]byte, error) {
	if err := p.unavailable(); err != nil {
		return nil, err
	}
	return p.revision.Report(ctx, orgID, from, until, mode)
}

var _ verticals.Vertical = (*Pack)(nil)
