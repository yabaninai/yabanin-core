// Package finance adapts the verified finance vertical profile.
package finance

import (
	"context"
	"sync"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/internal/installed"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

const (
	// ID is the registry and asset identifier of the finance profile.
	ID = "finance_rbi"
	// RegionName is the finance profile's registration region.
	RegionName = policy.Region("IN")
	// PackName is the shipped finance profile's display name.
	PackName = "Finance RBI Compliance"
	// Description is the shipped finance profile's summary.
	Description = "Indian financial services compliance: model allow-listing, human-in-the-loop regulatory approval for sensitive requests, and RBI audit trail generation."

	allowListState = "allowed_models"
)

// ResidencyRule mirrors policy.ResidencyRule.
type ResidencyRule struct {
	AllowedJurisdictions []policy.Region `json:"allowed_jurisdictions"`
	AllowedModelFamilies []string        `json:"allowed_model_families"`
	DataResidency        policy.Region   `json:"data_residency"`
	CrossBorderAllowed   bool            `json:"cross_border_allowed"`
	BlacklistedCountries []policy.Region `json:"blacklisted_countries"`
}

// DefaultRules reads a new copy of the shipped defaults.
func DefaultRules() ResidencyRule { return ResidencyRule(New().DefaultRules()) }

// ApprovalRequest is a transport type; the pack does not persist approvals.
type ApprovalRequest struct {
	RequestID string `json:"request_id"`
	OrgID     string `json:"org_id"`
	ModelUsed string `json:"model_used"`
	Reason    string `json:"reason"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
}

// Pack keeps a verified snapshot. Its zero value is unavailable; do not copy it after first use.
type Pack struct {
	revision *installed.Revision
	// Membership changes cannot invalidate an in-flight transform's epoch.
	mu        sync.RWMutex
	updateErr error
}

func bind(dir, digest string) *installed.Revision {
	var snapshot installed.Snapshot
	return snapshot.Bind(installed.Asset{ID: ID, Region: RegionName, Digest: "08d62e661c549f412d62fe4f11a7d0c3767f63d42fa34aebfeec6a685238bc2f", AllowProgram: true}, dir, digest)
}

// New loads the shipped profile. An unavailable profile denies all operations.
func New() *Pack {
	return &Pack{revision: bind("", "")}
}

// Load verifies an operator-pinned file. Pass two empty strings for the shipped file.
func Load(dir, digest string) (*Pack, error) {
	p := &Pack{revision: bind(dir, digest)}
	if _, err := p.program(); err != nil {
		return nil, err
	}
	if err := p.revision.VerifyBindings(dir,
		[]installed.Binding{{Op: "set_allow", State: allowListState, Field: "model_requested"}},
		[]installed.Binding{
			{Op: "require_member", State: allowListState, Field: "model_requested"},
			{Op: "annotate", Matcher: "sensitive"},
			{Op: "put_on_match", State: "pending_approvals", Field: "model_requested", Matcher: "sensitive"},
		}); err != nil {
		return nil, err
	}
	return p, nil
}

// ID returns the finance profile identifier even when the profile is unavailable.
func (p *Pack) ID() string { return ID }

// Region returns the finance profile's registration region.
func (p *Pack) Region() policy.Region { return RegionName }

// Name returns the selected revision's display name, or empty if unavailable.
func (p *Pack) Name() string {
	if p.revision == nil {
		return ""
	}
	return p.revision.Name()
}

// Description returns the selected revision's summary, or empty if unavailable.
func (p *Pack) Description() string {
	if p.revision == nil {
		return ""
	}
	return p.revision.Description()
}

// DefaultRules returns a copy including any instance override.
func (p *Pack) DefaultRules() policy.ResidencyRule {
	if p.revision == nil {
		return policy.ResidencyRule{}
	}
	return p.revision.DefaultRules()
}

// SetRules replaces this instance's residency settings without changing the file pin.
func (p *Pack) SetRules(r ResidencyRule) {
	if p.revision != nil {
		p.revision.SetRules(policy.ResidencyRule(r))
	}
}

func (p *Pack) program() (*profile.Program, error) {
	if p.revision == nil {
		return nil, profile.ErrUnavailable
	}
	return p.revision.Program()
}

// AddToAllowList adds an exact model string to this instance's allow-list.
// A failed addition blocks admission because this API cannot return the error.
func (p *Pack) AddToAllowList(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if program, err := p.program(); err == nil {
		if err := program.Add(allowListState, model); err != nil {
			p.updateErr = err
		}
	}
}

// RemoveFromAllowList removes a model from this instance's allow-list.
func (p *Pack) RemoveFromAllowList(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if program, err := p.program(); err == nil {
		_ = program.Remove(allowListState, model)
	}
}

// IsModelAllowed accepts every model when the verified allow-list is empty.
func (p *Pack) IsModelAllowed(model string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	program, err := p.program()
	if err != nil || p.updateErr != nil {
		return false
	}
	allowed, err := program.Contains(allowListState, model)
	return err == nil && allowed
}

// Evaluate applies the finance admission checks with an optional residency override.
func (p *Pack) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.revision == nil {
		return policy.Decision{PackID: ID, Region: RegionName, Reason: "vertical pack unavailable"}
	}
	if p.updateErr != nil {
		return policy.Decision{PackID: ID, Region: RegionName}
	}
	return p.revision.Evaluate(ctx, in, override)
}

// Transform applies finance request checks and returns any denial detail in the error.
func (p *Pack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.revision == nil {
		return ctx, verticals.Response{Deny: true}, profile.ErrUnavailable
	}
	if p.updateErr != nil {
		return ctx, verticals.Response{Deny: true}, p.updateErr
	}
	ctx, out, err := p.revision.Transform(ctx, in)
	// The legacy adapter returned the denial detail only in the error.
	out.DenyReason = ""
	return ctx, out, err
}

// Report preserves the legacy instance-wide count; orgID is a label, not a tenant filter.
func (p *Pack) Report(_ context.Context, orgID, from, until, _ string) ([]byte, error) {
	program, err := p.program()
	if err != nil {
		return nil, err
	}
	return program.Report(orgID, from, until, profile.ReportOptions{AllowAggregate: true})
}

var _ verticals.Vertical = (*Pack)(nil)
