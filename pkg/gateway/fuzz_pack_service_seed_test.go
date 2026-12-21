package cli

// Shared fixtures of the pack service seed sets. A set records how one paid
// service hop is priced, sent and accounted; the postures stay in their own
// files.

import (
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// packServiceSeedMeter is the admission fixture with a step that runs once Plan
// or Reserve has answered, so a seed can expire its context mid-admission.
type packServiceSeedMeter struct {
	packServiceAdmissionFixture
	afterPlan, afterReserve func()
	noPlan                  bool
}

func (m *packServiceSeedMeter) Plan(ctx context.Context, req budget.Request) (*budget.Plan, error) {
	plan, err := m.packServiceAdmissionFixture.Plan(ctx, req)
	if m.noPlan {
		plan = nil
	}
	if m.afterPlan != nil {
		m.afterPlan()
	}
	return plan, err
}

func (m *packServiceSeedMeter) Reserve(ctx context.Context, plan *budget.Plan) (*budget.Reservation, error) {
	rsv, err := m.packServiceAdmissionFixture.Reserve(ctx, plan)
	if m.afterReserve != nil {
		m.afterReserve()
	}
	return rsv, err
}

// packServiceSeedHop is one priced hop: the sealed four-character request, a
// pinned snapshot row and the admission fixture quoting the full bound.
type packServiceSeedHop struct {
	binding resolver.ServiceBinding
	decl    profile.ServiceDecl
	sealed  []byte
	parent  budget.Request
	prices  *pricing.UnitFilePricer
	meter   *packServiceSeedMeter
	ctx     context.Context
}

func newPackServiceSeedHop(t *testing.T, unit string, rate float64) *packServiceSeedHop {
	t.Helper()
	hop := &packServiceSeedHop{meter: &packServiceSeedMeter{packServiceAdmissionFixture: packServiceAdmissionFixture{bound: 10_000}}}
	hop.binding, hop.decl, hop.sealed, hop.parent = packServiceBudgetFixture(t, "é X7")
	hop.prices = packServicePriceFixture(t, unit, rate)
	hop.binding.Price = config.PackServicePricePin{Provider: "pack-service", Model: "test-check", SHA256: hop.prices.Provenance().SHA256}
	var cancel context.CancelFunc
	hop.ctx, cancel = context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	return hop
}

func (h *packServiceSeedHop) plan(ctx context.Context, admission packServiceAdmission) (packServiceHopPlan, error) {
	return planPackServiceHop(ctx, admission, h.prices, h.binding, h.decl, h.sealed, h.parent)
}

// packServiceSeedPermit is a ready permit bound to the request's binding and
// body bytes, usable until deadline.
func packServiceSeedPermit(req *preparedPackServiceRequest, deadline time.Time) *packServiceDispatch {
	permit := &packServiceDispatch{binding: req.binding, bodyDigest: sha256.Sum256(req.body), deadline: deadline}
	permit.state.Store(packServiceReady)
	return permit
}
