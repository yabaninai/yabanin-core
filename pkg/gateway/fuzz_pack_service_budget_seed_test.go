package cli

// The budget seeds pin what one pack service hop may price, reserve and plan:
// every refusal names its own error and leaves nothing reserved.

import (
	"context"
	"errors"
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

func fuzzSeedPackServiceBudget(f *fuzzSeedRegistrar) {
	adGapDispatch(f,
		packServiceSeedPricedAndReserved,
		packServiceSeedRefusesWithoutDeadline,
		packServiceSeedProjectionRefused,
		packServiceSeedForeignOrgRefused,
		packServiceSeedAbsentPrice,
		packServiceSeedNonCanonicalPriceAsOf,
		packServiceSeedWrongUnit,
		packServiceSeedUnboundedPrice,
		packServiceSeedCostLimitExceeded,
		packServiceSeedReservationRefused,
		packServiceSeedAdmissionMissing,
		packServiceSeedDeadlineBeforeAdmission,
		packServiceSeedDeadlineDuringPlanning,
		packServiceSeedLateReservationReleased,
		packServiceSeedCheckPrepared,
		packServiceSeedCheckRefused,
	)
}

func packServiceSeedPricedAndReserved(t *testing.T, _ string) {
	t.Helper()
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
	plan, err := hop.plan(hop.ctx, hop.meter)
	require.NoError(t, err)
	require.Equal(t, 4, plan.Quantity)
	require.Equal(t, money.MicroUSD(10_000), plan.Bound)
	require.Equal(t, pricing.UnitPerCharacter, plan.Unit)
	require.Equal(t, "2026-12-19", plan.PriceAsOf)
	require.Equal(t, hop.binding.Price.SHA256, plan.PriceDigest)
	deadline, ok := hop.ctx.Deadline()
	require.True(t, ok)
	require.NotNil(t, plan.dispatch)
	require.Equal(t, deadline, plan.dispatch.deadline, "the permit keeps the planning deadline")
	require.Equal(t, []budget.Request{withUnitDemand(budget.Request{OrgID: hop.binding.OrgID, TeamID: "team", AgentID: "agent", SessionKeyID: "session",
		Chain: []budget.ChainHop{{Provider: "pack-service", Model: "test-check"}}}, pricing.UnitPerCharacter, 4)}, hop.meter.planned)
	require.Len(t, hop.meter.reserved, 1)
	require.Equal(t, "pack service: wrong price unit", errPackServiceUnit.Error())
}

func packServiceSeedRefusesWithoutDeadline(t *testing.T, _ string) {
	t.Helper()
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
	plan, err := planPackServiceHop(t.Context(), hop.meter, hop.prices, hop.binding, hop.decl, hop.sealed, hop.parent)
	require.ErrorIs(t, err, errPackServiceReservation)
	require.Zero(t, plan)
	require.Empty(t, hop.meter.planned, "a plan without a deadline cannot carry a permit")
}

func packServiceSeedProjectionRefused(t *testing.T, _ string) {
	t.Helper()
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
	plan, err := planPackServiceHop(hop.ctx, hop.meter, hop.prices, hop.binding, hop.decl, []byte(`{"text":"é X7","decoy":"other"}`), hop.parent)
	require.ErrorIs(t, err, errPackServiceProjection)
	require.Zero(t, plan)
	// The sealed projection is billed by code points under the tighter byte cap.
	qty, err := packServiceQuantity([]byte(`{"text":"é X7"}`), "text", 15)
	require.ErrorIs(t, err, errPackServiceProjection)
	require.Zero(t, qty)
	require.Empty(t, hop.meter.planned)
}

func packServiceSeedForeignOrgRefused(t *testing.T, _ string) {
	t.Helper()
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
	hop.parent.OrgID = "bbb01111-1111-4111-8111-111111111111"
	plan, err := hop.plan(hop.ctx, hop.meter)
	require.ErrorIs(t, err, errPackServiceReservation)
	require.Zero(t, plan)
	require.Empty(t, hop.meter.planned)
}

func packServiceSeedAbsentPrice(t *testing.T, _ string) {
	t.Helper()
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
	pinned := hop.binding.Price
	for _, tc := range []struct {
		name string
		pin  config.PackServicePricePin
	}{
		{name: "no pin", pin: config.PackServicePricePin{}},
		{name: "unknown model", pin: config.PackServicePricePin{Provider: "pack-service", Model: "absent", SHA256: pinned.SHA256}},
		{name: "foreign snapshot", pin: config.PackServicePricePin{Provider: pinned.Provider, Model: pinned.Model, SHA256: "sha256:" + strings.Repeat("a", 64)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hop.binding.Price = tc.pin
			plan, err := hop.plan(hop.ctx, hop.meter)
			require.ErrorIs(t, err, errPackServiceUnpriced)
			require.Zero(t, plan)
			require.Empty(t, hop.meter.planned)
		})
	}
	plan, err := planPackServiceHop(hop.ctx, hop.meter, nil, hop.binding, hop.decl, hop.sealed, hop.parent)
	require.ErrorIs(t, err, errPackServiceUnpriced)
	require.Zero(t, plan)
}

func packServiceSeedNonCanonicalPriceAsOf(t *testing.T, _ string) {
	t.Helper()
	raw := `{"source":"operator test fixture","date":"2026-12-19T00:00:00Z","currency":"USD","units":[{"provider":"pack-service","model":"test-check","unit":"per_character","rate":0.0025}]}`
	file, digest, err := pricing.ParseUnitFile(strings.NewReader(raw))
	require.NoError(t, err)
	prices, err := pricing.NewUnitFilePricer(file, digest)
	require.NoError(t, err)
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
	hop.prices, hop.binding.Price = prices, config.PackServicePricePin{Provider: "pack-service", Model: "test-check", SHA256: digest}
	plan, err := hop.plan(hop.ctx, hop.meter)
	require.ErrorIs(t, err, errPackServiceUnpriced)
	require.Zero(t, plan)
	require.Empty(t, hop.meter.planned)
}

func packServiceSeedWrongUnit(t *testing.T, _ string) {
	t.Helper()
	hop := newPackServiceSeedHop(t, pricing.UnitPerImage, 0.0025)
	plan, err := hop.plan(hop.ctx, hop.meter)
	require.ErrorIs(t, err, errPackServiceUnit)
	require.Zero(t, plan)
	require.Empty(t, hop.meter.planned)
}

func packServiceSeedUnboundedPrice(t *testing.T, _ string) {
	t.Helper()
	// Four characters at 1e13 USD each exceed the largest micro-USD amount.
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 1e13)
	plan, err := hop.plan(hop.ctx, hop.meter)
	require.ErrorIs(t, err, errPackServiceUnpriced)
	require.ErrorIs(t, err, budget.ErrUnpricedModel)
	require.Zero(t, plan)
	require.Empty(t, hop.meter.planned)
}

func packServiceSeedCostLimitExceeded(t *testing.T, _ string) {
	t.Helper()
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
	hop.binding.MaxCost = 9_999
	plan, err := hop.plan(hop.ctx, hop.meter)
	require.ErrorIs(t, err, errPackServiceCostLimit)
	require.Zero(t, plan)
	hop.binding.MaxCost, hop.decl.MaxCost = 10_000, 9_999
	plan, err = hop.plan(hop.ctx, hop.meter)
	require.ErrorIs(t, err, errPackServiceCostLimit)
	require.Zero(t, plan)
	require.Empty(t, hop.meter.planned)
}

func packServiceSeedReservationRefused(t *testing.T, _ string) {
	t.Helper()
	storeErr := errors.New("fixture store unavailable")
	for _, tc := range []struct {
		name     string
		meter    packServiceAdmissionFixture
		noPlan   bool
		cause    error
		plans    int
		reserves int
	}{
		{name: "planning failed", meter: packServiceAdmissionFixture{planErr: &budget.Denial{Scope: budget.ScopeWallet, Err: budget.ErrInsufficientCapacity}}, cause: budget.ErrInsufficientCapacity, plans: 1},
		{name: "shadow denial", meter: packServiceAdmissionFixture{wouldDeny: &budget.Denial{Scope: budget.ScopeWallet, Err: budget.ErrInsufficientCapacity}}, cause: budget.ErrInsufficientCapacity, plans: 1},
		{name: "reservations off", meter: packServiceAdmissionFixture{inactive: true}, plans: 1},
		{name: "no plan", noPlan: true, plans: 1},
		{name: "different quote", meter: packServiceAdmissionFixture{bound: 9_999}, plans: 1},
		{name: "reservation failed", meter: packServiceAdmissionFixture{bound: 10_000, reserveErr: storeErr}, cause: storeErr, plans: 1, reserves: 1},
		{name: "reservation missing", meter: packServiceAdmissionFixture{bound: 10_000, noReservation: true}, plans: 1, reserves: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
			meter := &packServiceSeedMeter{packServiceAdmissionFixture: tc.meter, noPlan: tc.noPlan}
			plan, err := hop.plan(hop.ctx, meter)
			require.ErrorIs(t, err, errPackServiceReservation)
			if tc.cause != nil {
				require.ErrorIs(t, err, tc.cause)
			}
			require.Zero(t, plan)
			require.Len(t, meter.planned, tc.plans)
			require.Len(t, meter.reserved, tc.reserves)
			require.Empty(t, meter.spend)
		})
	}
}

func packServiceSeedAdmissionMissing(t *testing.T, _ string) {
	t.Helper()
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
	plan, err := planPackServiceHop(hop.ctx, nil, hop.prices, hop.binding, hop.decl, hop.sealed, hop.parent)
	require.ErrorIs(t, err, errPackServiceReservation)
	require.Zero(t, plan)
}

func packServiceSeedDeadlineBeforeAdmission(t *testing.T, _ string) {
	t.Helper()
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
	expired, cancel := context.WithTimeout(hop.ctx, -time.Second)
	t.Cleanup(cancel)
	req := withUnitDemand(budget.Request{OrgID: hop.binding.OrgID}, pricing.UnitPerCharacter, 4)
	plan, err := planPackServiceReservation(expired, hop.meter, req, 10_000)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, plan)
	require.Empty(t, hop.meter.planned, "an expired deadline refuses before the admission is consulted")
}

func packServiceSeedDeadlineDuringPlanning(t *testing.T, _ string) {
	t.Helper()
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
	ctx, cancel := context.WithCancel(hop.ctx)
	t.Cleanup(cancel)
	hop.meter.afterPlan = cancel
	plan, err := hop.plan(ctx, hop.meter)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, plan)
	require.Len(t, hop.meter.planned, 1)
	require.Empty(t, hop.meter.reserved, "nothing is reserved once the deadline has passed")
}

func packServiceSeedLateReservationReleased(t *testing.T, _ string) {
	t.Helper()
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
	ctx, cancel := context.WithCancel(hop.ctx)
	t.Cleanup(cancel)
	hop.meter.afterReserve = cancel
	plan, err := hop.plan(ctx, hop.meter)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, plan)
	require.Len(t, hop.meter.reserved, 1)
	require.Len(t, hop.meter.spend, 1, "a reservation that landed after the deadline is released, not kept")
	require.NotNil(t, hop.meter.spend[0].rsv)
	require.Zero(t, hop.meter.spend[0].wallet)
	require.Zero(t, hop.meter.spend[0].base)
}

// packServiceSeedCheck is a planner whose resolver answers one binding.
type packServiceSeedCheck struct {
	planner    packServicePlanner
	binding    resolver.ServiceBinding
	decl       profile.ServiceDecl
	parent     budget.Request
	meter      *packServiceSeedMeter
	resolveErr error
	calls      int
	ctx        context.Context
}

func newPackServiceSeedCheck(t *testing.T) *packServiceSeedCheck {
	t.Helper()
	hop := newPackServiceSeedHop(t, pricing.UnitPerCharacter, 0.0025)
	c := &packServiceSeedCheck{meter: hop.meter, decl: hop.decl, parent: hop.parent, ctx: hop.ctx}
	c.binding = newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`)).binding()
	c.binding.Price = hop.binding.Price
	c.decl.ID, c.parent.OrgID = c.binding.ID, c.binding.OrgID
	c.planner = packServicePlanner{admission: c.meter, prices: hop.prices, resolve: func(context.Context, string, string) (resolver.ServiceBinding, error) {
		c.calls++
		return c.binding, c.resolveErr
	}}
	return c
}

func (c *packServiceSeedCheck) prepare(ctx context.Context, prompt string) (*preparedPackServiceRequest, packServiceHopPlan, error) {
	return c.planner.prepare(ctx, c.decl, verticals.Request{Prompt: prompt}, c.parent)
}

func packServiceSeedCheckPrepared(t *testing.T, _ string) {
	t.Helper()
	c := newPackServiceSeedCheck(t)
	meter := &packServiceDeadlineMeter{packServiceAdmissionFixture: packServiceAdmissionFixture{bound: 10_000}}
	c.planner.admission = meter
	c.binding.Deadline = c.decl.Deadline - time.Second
	var resolveBy time.Time
	resolve := c.planner.resolve
	c.planner.resolve = func(ctx context.Context, org, id string) (resolver.ServiceBinding, error) {
		require.Equal(t, c.binding.OrgID, org)
		require.Equal(t, c.binding.ID, id)
		var ok bool
		resolveBy, ok = ctx.Deadline()
		require.True(t, ok)
		return resolve(ctx, org, id)
	}
	started := time.Now()
	prepared, plan, err := c.prepare(t.Context(), "é X7")
	require.NoError(t, err)
	require.Equal(t, packServiceTestBody, string(prepared.body))
	require.Equal(t, c.binding.ID, prepared.binding.ID)
	require.Equal(t, 4, plan.Quantity)
	// The tighter binding limit measures from before resolution and bounds planning, reserving and the permit alike.
	require.False(t, resolveBy.Before(started.Add(c.binding.Deadline)))
	require.True(t, resolveBy.Equal(meter.plannedBy.Add(time.Second)))
	require.True(t, meter.plannedBy.Equal(meter.reservedBy))
	require.True(t, meter.plannedBy.Equal(plan.dispatch.deadline))
}

func packServiceSeedCheckRefused(t *testing.T, _ string) {
	t.Helper()
	registryErr := errors.New("service registry unavailable")
	expired, cancel := context.WithTimeout(t.Context(), -time.Second)
	t.Cleanup(cancel)
	for _, tc := range []struct {
		name    string
		edit    func(*packServiceSeedCheck)
		ctx     func(context.Context) context.Context
		prompt  string
		want    error
		resolve int
	}{
		{name: "no resolver", edit: func(c *packServiceSeedCheck) { c.planner.resolve = nil }, want: errPackServiceBinding},
		{name: "parent expired", ctx: func(context.Context) context.Context { return expired }, want: context.DeadlineExceeded},
		{name: "resolution failed", edit: func(c *packServiceSeedCheck) { c.resolveErr = registryErr }, want: registryErr, resolve: 1},
		{name: "binding deadline passed", edit: func(c *packServiceSeedCheck) { c.binding.Deadline = -time.Second }, want: context.DeadlineExceeded, resolve: 1},
		{name: "unknown input schema", edit: func(c *packServiceSeedCheck) { c.decl.Input.SHA256 = strings.Repeat("a", 64) }, want: profile.ErrProjectionInputSchema, resolve: 1},
		{name: "prompt over byte cap", prompt: strings.Repeat("é", 7), want: profile.ErrProjectionOverflow, resolve: 1},
		{name: "binding disabled", edit: func(c *packServiceSeedCheck) { c.binding.Enabled = false }, prompt: "é X7", want: errPackServiceBinding, resolve: 1},
		{name: "no price snapshot", edit: func(c *packServiceSeedCheck) { c.planner.prices = nil }, prompt: "é X7", want: errPackServiceUnpriced, resolve: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPackServiceSeedCheck(t)
			if tc.edit != nil {
				tc.edit(c)
			}
			ctx := c.ctx
			if tc.ctx != nil {
				ctx = tc.ctx(ctx)
			}
			prepared, plan, err := c.prepare(ctx, tc.prompt)
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, prepared)
			require.Zero(t, plan)
			require.Equal(t, tc.resolve, c.calls)
			require.Empty(t, c.meter.planned)
			require.Empty(t, c.meter.reserved)
		})
	}
}
