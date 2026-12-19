// Package finance adapts the verified finance vertical profile.
package finance

import (
	"context"
	"sync"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/internal/installed"
)

const (
	ID          = "finance_rbi"
	RegionName  = policy.Region("IN")
	PackName    = "Finance RBI Compliance"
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

// Pack keeps a verified snapshot. Do not copy it after first use.
type Pack struct {
	snapshot installed.Snapshot
	// Membership changes cannot invalidate an in-flight transform's epoch.
	mu        sync.RWMutex
	updateErr error
}

func asset() installed.Asset {
	return installed.Asset{ID: ID, Region: RegionName, Digest: "a1030c0dc863cf4b3011dab2fee44d8612d7d49387d5d8b9ae9c1cf5fbd4ff72"}
}

func (p *Pack) current() *installed.Revision { return p.snapshot.Bind(asset(), "", "") }

// New loads the shipped profile. An unavailable profile denies all operations.
func New() *Pack {
	p := &Pack{}
	p.current()
	return p
}

// Load verifies an operator-pinned file. Pass two empty strings for the shipped file.
func Load(dir, digest string) (*Pack, error) {
	p := &Pack{}
	rev := p.snapshot.Bind(asset(), dir, digest)
	program, err := rev.Program()
	if err != nil {
		return nil, err
	}
	if _, err := program.Contains(allowListState, ""); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Pack) ID() string            { return ID }
func (p *Pack) Region() policy.Region { return RegionName }
func (p *Pack) Name() string          { return p.current().Name() }
func (p *Pack) Description() string   { return p.current().Description() }

// DefaultRules returns a copy including any instance override.
func (p *Pack) DefaultRules() policy.ResidencyRule { return p.current().DefaultRules() }

// Digest identifies the verified file. It is empty when the profile is unavailable.
func (p *Pack) Digest() string { return p.current().Digest() }

// SetRules replaces this instance's residency settings without changing the file pin.
func (p *Pack) SetRules(r ResidencyRule) { p.current().SetRules(policy.ResidencyRule(r)) }

// AddToAllowList adds an exact model string to this instance's allow-list.
// A failed addition blocks admission because this API cannot return the error.
func (p *Pack) AddToAllowList(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if program, err := p.current().Program(); err == nil {
		if err := program.Add(allowListState, model); err != nil {
			p.updateErr = err
		}
	}
}

// RemoveFromAllowList removes a model from this instance's allow-list.
func (p *Pack) RemoveFromAllowList(model string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if program, err := p.current().Program(); err == nil {
		_ = program.Remove(allowListState, model)
	}
}

// IsModelAllowed accepts every model when the verified allow-list is empty.
func (p *Pack) IsModelAllowed(model string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	program, err := p.current().Program()
	if err != nil || p.updateErr != nil {
		return false
	}
	allowed, err := program.Contains(allowListState, model)
	return err == nil && allowed
}

func (p *Pack) Evaluate(ctx context.Context, in policy.EvalContext, override *policy.ResidencyRule) policy.Decision {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.updateErr != nil {
		return policy.Decision{PackID: ID, Region: RegionName}
	}
	return p.current().Evaluate(ctx, in, override)
}

func (p *Pack) Transform(ctx context.Context, in verticals.Request) (context.Context, verticals.Response, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.updateErr != nil {
		return ctx, verticals.Response{Deny: true}, p.updateErr
	}
	ctx, out, err := p.current().Transform(ctx, in)
	// The legacy adapter returned the denial detail only in the error.
	out.DenyReason = ""
	return ctx, out, err
}

func (p *Pack) Report(ctx context.Context, orgID, from, until, mode string) ([]byte, error) {
	return p.current().Report(ctx, orgID, from, until, mode)
}

var _ verticals.Vertical = (*Pack)(nil)
