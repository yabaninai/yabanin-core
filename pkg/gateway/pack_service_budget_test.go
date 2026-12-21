package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/money"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
	"github.com/stretchr/testify/require"
)

type packServiceAdmissionFixture struct {
	planned       []budget.Request
	reserved      []*budget.Plan
	planErr       error
	reserveErr    error
	inactive      bool
	noReservation bool
	wouldDeny     *budget.Denial
	bound         money.MicroUSD
	spend         []packServiceSpend
}

func (a *packServiceAdmissionFixture) Plan(_ context.Context, req budget.Request) (*budget.Plan, error) {
	a.planned = append(a.planned, req)
	if a.inactive {
		return &budget.Plan{Mode: budget.ModeOff}, nil
	}
	plan := &budget.Plan{Mode: budget.ModeEnforce, OrgID: req.OrgID, Scopes: []budget.ScopeBound{
		{Scope: budget.ScopeWallet, Key: req.OrgID, Bound: a.bound},
	}}
	if a.wouldDeny != nil {
		plan.Mode = budget.ModeShadow
		plan.WouldDeny = []*budget.Denial{a.wouldDeny}
	}
	return plan, a.planErr
}

func (a *packServiceAdmissionFixture) Reserve(_ context.Context, plan *budget.Plan) (*budget.Reservation, error) {
	a.reserved = append(a.reserved, plan)
	if a.reserveErr != nil || a.noReservation {
		return nil, a.reserveErr
	}
	return &budget.Reservation{OrgID: plan.OrgID, Mode: plan.Mode, Scopes: []budget.ScopeReserve{
		{Scope: budget.ScopeWallet, Key: plan.OrgID, Bound: a.bound, AllowanceID: 9},
	}}, nil
}

func (a *packServiceAdmissionFixture) Finalize(rsv *budget.Reservation, wallet, base money.MicroUSD) {
	a.spend = append(a.spend, packServiceSpend{rsv, wallet, base})
}

func packServicePriceFixture(t *testing.T, unit string, rate float64) *pricing.UnitFilePricer {
	t.Helper()
	raw := fmt.Sprintf(`{"source":"operator test fixture","date":"2026-12-19","currency":"USD","units":[{"provider":"pack-service","model":"test-check","unit":%q,"rate":%g}]}`, unit, rate)
	file, digest, err := pricing.ParseUnitFile(strings.NewReader(raw))
	require.NoError(t, err)
	pricer, err := pricing.NewUnitFilePricer(file, digest)
	require.NoError(t, err)
	return pricer
}

func packServiceBudgetFixture(t *testing.T, prompt string) (resolver.ServiceBinding, profile.ServiceDecl, []byte, budget.Request) {
	t.Helper()
	decl := profile.ServiceDecl{
		Input:          profile.SchemaPin{ID: "service.text-input.v1", SHA256: "190dc6cb959c4f4d22d83a1ed04b34490f32b9d3cfbb27bf5f92a776e1632ef7"},
		Output:         profile.SchemaPin{ID: "service.findings.v1", SHA256: "2f50aebc6ef16b10a443956dc6f7e47a1c42e31e7ae4d6d374094edb2b0fbfa5"},
		Projection:     profile.ServiceProjection{Field: "prompt", Wire: "text", Type: "string"},
		RequestByteCap: 64, MaxCost: 10_000, Deadline: 5 * time.Second,
	}
	binding := resolver.ServiceBinding{OrgID: "aaa01111-1111-4111-8111-111111111111", ID: "sample-service", Target: "sample-node", Revision: "v1", MaxCost: 10_000, RequestByteCap: 64}
	schemas, err := profile.CompileServiceSchemas(decl)
	require.NoError(t, err)
	sealed, err := schemas.ProjectInput(decl, verticals.Request{Prompt: prompt, SystemPrompt: "not billable"}, binding.RequestByteCap)
	require.NoError(t, err)
	parent := budget.Request{OrgID: binding.OrgID, TeamID: "team", AgentID: "agent", SessionKeyID: "session",
		Chain: []budget.ChainHop{{Provider: "parent", Model: "chat"}}, UnitKind: pricing.UnitPerImage}
	return binding, decl, sealed, parent
}

func packServiceTestContext(t *testing.T, parent context.Context) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestPackServiceHopPricesAndReservesCodePoints(t *testing.T) {
	prices := packServicePriceFixture(t, pricing.UnitPerCharacter, 0.0025)
	binding, decl, sealed, parent := packServiceBudgetFixture(t, "é X7")
	binding.Price = config.PackServicePricePin{Provider: "pack-service", Model: "test-check", SHA256: prices.Provenance().SHA256}
	require.Equal(t, packServiceTestBody, string(sealed))
	admission := &packServiceAdmissionFixture{bound: 10_000}
	ctx := packServiceTestContext(t, t.Context())
	for range 2 {
		plan, err := planPackServiceHop(ctx, admission, prices, binding, decl, sealed, parent)
		require.NoError(t, err)
		require.NotNil(t, plan.dispatch)
		require.Equal(t, 4, plan.Quantity)
		require.Equal(t, money.MicroUSD(10_000), plan.Bound)
		require.Equal(t, pricing.UnitPerCharacter, plan.Unit)
		require.InDelta(t, 0.0025, plan.RateUSD, 0)
		require.Equal(t, binding.Price.SHA256, plan.PriceDigest)
		require.Equal(t, "2026-12-19", plan.PriceAsOf)
		require.Equal(t, money.MicroUSD(10_000), plan.dispatch.reservation.Scopes[0].Bound)
	}
	qty := 4.0
	req := budget.Request{OrgID: parent.OrgID, TeamID: "team", AgentID: "agent", SessionKeyID: "session",
		Chain: []budget.ChainHop{{Provider: "pack-service", Model: "test-check"}}, UnitKind: pricing.UnitPerCharacter, UnitQty: &qty}
	require.Equal(t, []budget.Request{req, req}, admission.planned)
	require.Len(t, admission.reserved, 2)
}

func TestPackServiceHopWalletAdmission(t *testing.T) {
	prices := packServicePriceFixture(t, pricing.UnitPerCharacter, 0.0025)
	binding, decl, sealed, _ := packServiceBudgetFixture(t, "é X7")
	binding.Price = config.PackServicePricePin{Provider: "pack-service", Model: "test-check", SHA256: prices.Provenance().SHA256}
	for _, tc := range []struct {
		name    string
		credits int64
		denied  bool
	}{
		{name: "exact capacity", credits: 1},
		{name: "no capacity", denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &adGapWalletDB{balanceCents: tc.credits}
			store := budget.NewReservationStoreWithConfig(db, nil, budget.ReservationConfig{})
			rates := budget.ScopedRateSource{Base: budget.BaseRateSource{Units: prices}}
			admission := budget.NewAdmission(store, rates, nil, "service-test", budget.ModeEnforce, g2EnforceLoader, budget.AdmissionConfig{})
			plan, err := planPackServiceHop(packServiceTestContext(t, t.Context()), admission, prices, binding, decl, sealed, budget.Request{OrgID: binding.OrgID})
			if tc.denied {
				require.ErrorIs(t, err, budget.ErrInsufficientCapacity)
				require.Zero(t, plan)
				require.Zero(t, db.commits)
				require.Zero(t, db.durableReserved)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, plan.dispatch)
			require.Equal(t, 1, db.commits)
			require.EqualValues(t, 10_000, db.durableReserved)
		})
	}
}

func TestPackServiceHopRequiresSealedTextAndMatchingOrg(t *testing.T) {
	binding, decl, sealed, parent := packServiceBudgetFixture(t, "é X7")
	admission := &packServiceAdmissionFixture{}
	ctx := packServiceTestContext(t, t.Context())
	plan, err := planPackServiceHop(ctx, admission, nil, binding, decl, []byte(`{"text":"é X7","decoy":"other"}`), parent)
	require.ErrorIs(t, err, errPackServiceProjection)
	require.Zero(t, plan)
	parent.OrgID = "bbb01111-1111-4111-8111-111111111111"
	plan, err = planPackServiceHop(ctx, admission, nil, binding, decl, sealed, parent)
	require.ErrorIs(t, err, errPackServiceReservation)
	require.Zero(t, plan)
	require.Empty(t, admission.planned)
	require.Empty(t, admission.reserved)
}

func TestPackServiceHopExplicitZeroPrice(t *testing.T) {
	prices := packServicePriceFixture(t, pricing.UnitPerCharacter, 0)
	binding, decl, sealed, parent := packServiceBudgetFixture(t, "é X7")
	binding.Price = config.PackServicePricePin{Provider: "pack-service", Model: "test-check", SHA256: prices.Provenance().SHA256}
	binding.MaxCost, decl.MaxCost = 0, 0
	admission := &packServiceAdmissionFixture{}
	plan, err := planPackServiceHop(packServiceTestContext(t, t.Context()), admission, prices, binding, decl, sealed, parent)
	require.NoError(t, err)
	require.NotNil(t, plan.dispatch)
	require.Zero(t, plan.Bound)
	require.Len(t, admission.reserved, 1)
}

func TestPackServiceHopRefusesBeforeDispatch(t *testing.T) {
	prices := packServicePriceFixture(t, pricing.UnitPerCharacter, 0.0025)
	wrongUnit := packServicePriceFixture(t, pricing.UnitPerImage, 0.0025)
	storeErr := errors.New("fixture store unavailable")
	for _, tc := range []struct {
		name            string
		change          func(*resolver.ServiceBinding, *profile.ServiceDecl)
		prices          *pricing.UnitFilePricer
		admission       packServiceAdmissionFixture
		want            packServiceBudgetError
		cause           error
		plans, reserves int
	}{
		{name: "wrong unit", prices: wrongUnit, want: errPackServiceUnit},
		{name: "absent price", prices: prices, change: func(b *resolver.ServiceBinding, _ *profile.ServiceDecl) { b.Price.Model = "absent" }, want: errPackServiceUnpriced},
		{name: "missing snapshot", want: errPackServiceUnpriced},
		{name: "changed snapshot", prices: prices, change: func(b *resolver.ServiceBinding, _ *profile.ServiceDecl) {
			b.Price.SHA256 = "sha256:" + strings.Repeat("a", 64)
		}, want: errPackServiceUnpriced},
		{name: "binding cap", prices: prices, change: func(b *resolver.ServiceBinding, _ *profile.ServiceDecl) { b.MaxCost = 9_999 }, want: errPackServiceCostLimit},
		{name: "declaration cap", prices: prices, change: func(_ *resolver.ServiceBinding, d *profile.ServiceDecl) { d.MaxCost = 9_999 }, want: errPackServiceCostLimit},
		{name: "insufficient budget", prices: prices, admission: packServiceAdmissionFixture{planErr: &budget.Denial{Scope: budget.ScopeWallet, Err: budget.ErrInsufficientCapacity}}, want: errPackServiceReservation, cause: budget.ErrInsufficientCapacity, plans: 1},
		{name: "shadow denial", prices: prices, admission: packServiceAdmissionFixture{wouldDeny: &budget.Denial{Scope: budget.ScopeWallet, Err: budget.ErrInsufficientCapacity}}, want: errPackServiceReservation, cause: budget.ErrInsufficientCapacity, plans: 1},
		{name: "reservations off", prices: prices, admission: packServiceAdmissionFixture{inactive: true}, want: errPackServiceReservation, plans: 1},
		{name: "different reservation quote", prices: prices, admission: packServiceAdmissionFixture{bound: 9_999}, want: errPackServiceReservation, plans: 1},
		{name: "reservation failed", prices: prices, admission: packServiceAdmissionFixture{bound: 10_000, reserveErr: storeErr}, want: errPackServiceReservation, cause: storeErr, plans: 1, reserves: 1},
		{name: "reservation missing", prices: prices, admission: packServiceAdmissionFixture{bound: 10_000, noReservation: true}, want: errPackServiceReservation, plans: 1, reserves: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding, decl, sealed, parent := packServiceBudgetFixture(t, "é X7")
			if tc.prices != nil {
				binding.Price = config.PackServicePricePin{Provider: "pack-service", Model: "test-check", SHA256: tc.prices.Provenance().SHA256}
			}
			if tc.change != nil {
				tc.change(&binding, &decl)
			}
			plan, err := planPackServiceHop(packServiceTestContext(t, t.Context()), &tc.admission, tc.prices, binding, decl, sealed, parent)
			var denial packServiceBudgetError
			require.ErrorAs(t, err, &denial)
			require.ErrorIs(t, err, tc.want)
			if tc.cause != nil {
				require.ErrorIs(t, err, tc.cause)
			}
			require.Zero(t, plan)
			require.Len(t, tc.admission.planned, tc.plans)
			require.Len(t, tc.admission.reserved, tc.reserves)
		})
	}
}

// A receipt carries price_as_of as YYYY-MM-DD only. A snapshot dated any other
// way refuses before a reservation exists, because its receipt cannot commit.
func TestPackServiceHopRefusesNonCanonicalPriceAsOf(t *testing.T) {
	for _, date := range []string{"2026-12-19T00:00:00Z", "2026-12-9", "unknown"} {
		t.Run(date, func(t *testing.T) {
			raw := fmt.Sprintf(`{"source":"operator test fixture","date":%q,"currency":"USD","units":[{"provider":"pack-service","model":"test-check","unit":"per_character","rate":0.0025}]}`, date)
			file, digest, err := pricing.ParseUnitFile(strings.NewReader(raw))
			require.NoError(t, err, "the loader accepts any non-empty snapshot date")
			prices, err := pricing.NewUnitFilePricer(file, digest)
			require.NoError(t, err)
			binding, decl, sealed, parent := packServiceBudgetFixture(t, "é X7")
			binding.Price = config.PackServicePricePin{Provider: "pack-service", Model: "test-check", SHA256: digest}
			admission := &packServiceAdmissionFixture{bound: 10_000}
			plan, err := planPackServiceHop(packServiceTestContext(t, t.Context()), admission, prices, binding, decl, sealed, parent)
			require.ErrorIs(t, err, errPackServiceUnpriced)
			require.Zero(t, plan)
			require.Empty(t, admission.planned)
			require.Empty(t, admission.reserved)
		})
	}
}
