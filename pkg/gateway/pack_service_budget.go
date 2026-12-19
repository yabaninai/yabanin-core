package cli

import (
	"context"
	jsonv2 "encoding/json/v2"
	"fmt"
	"unicode/utf8"

	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/money"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

type packServiceBudgetError string

func (e packServiceBudgetError) Error() string { return string(e) }

const (
	errPackServiceUnit        packServiceBudgetError = "pack service: wrong price unit"
	errPackServiceUnpriced    packServiceBudgetError = "pack service: no pinned price"
	errPackServiceCostLimit   packServiceBudgetError = "pack service: cost limit exceeded"
	errPackServiceReservation packServiceBudgetError = "pack service: reservation required"
	errPackServiceProjection  packServiceBudgetError = "pack service: invalid sealed projection"
)

type packServiceAdmission interface {
	Plan(context.Context, budget.Request) (*budget.Plan, error)
	Reserve(context.Context, *budget.Plan) (*budget.Reservation, error)
	Finalize(*budget.Reservation, money.MicroUSD, money.MicroUSD)
}

type packServiceHopPlan struct {
	Unit        string
	Quantity    int
	RateUSD     float64
	Bound       money.MicroUSD
	PriceDigest string
	PriceAsOf   string
	Reservation *budget.Reservation
	dispatch    *packServiceDispatch
}

func (p packServiceHopPlan) allowsDispatch() bool {
	return p.Reservation != nil && p.dispatch != nil && !p.dispatch.claimed.Load()
}

// planPackServiceHop carries over only the parent's authenticated budget scopes.
// An unreserved plan never authorizes dispatch, regardless of reservation mode.
func planPackServiceHop(ctx context.Context, admission packServiceAdmission, prices *pricing.UnitFilePricer, binding resolver.ServiceBinding, decl profile.ServiceDecl, sealed []byte, parent budget.Request) (packServiceHopPlan, error) {
	qty, err := packServiceQuantity(sealed, decl.Projection.Wire, min(binding.RequestByteCap, decl.RequestByteCap))
	if err != nil {
		return packServiceHopPlan{}, err
	}
	if parent.OrgID == "" || parent.OrgID != binding.OrgID {
		return packServiceHopPlan{}, errPackServiceReservation
	}
	req := withUnitDemand(budget.Request{
		OrgID: parent.OrgID, TeamID: parent.TeamID, AgentID: parent.AgentID, SessionKeyID: parent.SessionKeyID,
		Chain: []budget.ChainHop{{Provider: binding.Price.Provider, Model: binding.Price.Model}},
	}, pricing.UnitPerCharacter, float64(qty))
	plan, err := pricePackServiceHop(ctx, prices, binding, req, qty)
	if err != nil {
		return packServiceHopPlan{}, err
	}
	if plan.Bound > money.MicroUSD(min(binding.MaxCost, decl.MaxCost)) {
		return packServiceHopPlan{}, errPackServiceCostLimit
	}
	plan.Reservation, err = reservePackServiceHop(ctx, admission, req, plan.Bound)
	if err != nil {
		return packServiceHopPlan{}, err
	}
	plan.dispatch = &packServiceDispatch{admission: admission, org: req.OrgID, team: req.TeamID, agent: req.AgentID, model: binding.Price.Model}
	return plan, nil
}

func packServiceQuantity(sealed []byte, field string, capBytes int) (int, error) {
	var projected map[string]*string
	if len(sealed) > capBytes || jsonv2.Unmarshal(sealed, &projected) != nil || len(projected) != 1 || projected[field] == nil || *projected[field] == "" {
		return 0, errPackServiceProjection
	}
	return utf8.RuneCountInString(*projected[field]), nil
}

func pricePackServiceHop(ctx context.Context, prices *pricing.UnitFilePricer, binding resolver.ServiceBinding, req budget.Request, qty int) (packServiceHopPlan, error) {
	if prices == nil || !binding.Price.Valid() || prices.Provenance().SHA256 != binding.Price.SHA256 {
		return packServiceHopPlan{}, errPackServiceUnpriced
	}
	price, ok := prices.LookupUnit(binding.Price.Provider, binding.Price.Model)
	if !ok || price.Provider != binding.Price.Provider || price.Model != binding.Price.Model {
		return packServiceHopPlan{}, errPackServiceUnpriced
	}
	if price.Unit != pricing.UnitPerCharacter {
		return packServiceHopPlan{}, errPackServiceUnit
	}
	rates := budget.ScopedRateSource{Base: budget.BaseRateSource{Units: prices}}
	est, err := budget.EstimateBound(ctx, rates, budget.PriceScopeWallet, req.OrgID, budget.EstimateRequest{
		Chain: req.Chain, UnitKind: req.UnitKind, UnitQty: req.UnitQty,
	})
	if err != nil {
		return packServiceHopPlan{}, fmt.Errorf("%w: %w", errPackServiceUnpriced, err)
	}
	return packServiceHopPlan{
		Unit: price.Unit, Quantity: qty, RateUSD: price.Rate, Bound: est.BoundMicroUSD,
		PriceDigest: binding.Price.SHA256, PriceAsOf: prices.Provenance().Date,
	}, nil
}

func reservePackServiceHop(ctx context.Context, admission packServiceAdmission, req budget.Request, bound money.MicroUSD) (*budget.Reservation, error) {
	if admission == nil {
		return nil, errPackServiceReservation
	}
	plan, err := admission.Plan(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPackServiceReservation, err)
	}
	if plan != nil && len(plan.WouldDeny) > 0 {
		return nil, fmt.Errorf("%w: %w", errPackServiceReservation, plan.WouldDeny[0])
	}
	if !packServiceScopesPriced(plan, req.OrgID, bound) {
		return nil, errPackServiceReservation
	}
	rsv, err := admission.Reserve(ctx, plan)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPackServiceReservation, err)
	}
	if rsv == nil || len(rsv.Scopes) == 0 {
		return nil, errPackServiceReservation
	}
	return rsv, nil
}

func packServiceScopesPriced(plan *budget.Plan, orgID string, bound money.MicroUSD) bool {
	if plan == nil || plan.Mode == budget.ModeOff || plan.OrgID != orgID {
		return false
	}
	// The controller prices scopes independently; never reserve against a different quote.
	wallet := false
	for _, scope := range plan.Scopes {
		if scope.Bound != bound {
			return false
		}
		if scope.Scope == budget.ScopeWallet && scope.Key == orgID {
			wallet = true
		}
	}
	return wallet
}
