package cli

import (
	"context"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/stretchr/testify/require"
)

type packServiceDeadlineMeter struct {
	packServiceAdmissionFixture
	plannedBy, reservedBy time.Time
}

func (m *packServiceDeadlineMeter) Plan(ctx context.Context, req budget.Request) (*budget.Plan, error) {
	m.plannedBy, _ = ctx.Deadline()
	return m.packServiceAdmissionFixture.Plan(ctx, req)
}

func (m *packServiceDeadlineMeter) Reserve(ctx context.Context, plan *budget.Plan) (*budget.Reservation, error) {
	m.reservedBy, _ = ctx.Deadline()
	return m.packServiceAdmissionFixture.Reserve(ctx, plan)
}

func TestPackServiceCheckTightensDeadlineFromBeforeResolution(t *testing.T) {
	_, decl, _, parent := packServiceBudgetFixture(t, "é X7")
	sink := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	binding := sink.binding()
	binding.Deadline = decl.Deadline - time.Second
	parent.OrgID, decl.ID = binding.OrgID, binding.ID
	prices := packServicePriceFixture(t, pricing.UnitPerCharacter, 0.0025)
	binding.Price = config.PackServicePricePin{Provider: "pack-service", Model: "test-check", SHA256: prices.Provenance().SHA256}
	meter := &packServiceDeadlineMeter{packServiceAdmissionFixture: packServiceAdmissionFixture{bound: 10_000}}
	var resolveBy time.Time
	planner := packServicePlanner{admission: meter, prices: prices, resolve: func(ctx context.Context, org, id string) (resolver.ServiceBinding, error) {
		require.Equal(t, binding.OrgID, org)
		require.Equal(t, binding.ID, id)
		var ok bool
		resolveBy, ok = ctx.Deadline()
		require.True(t, ok)
		return binding, nil
	}}
	started := time.Now()
	_, plan, err := planner.prepare(t.Context(), decl, verticals.Request{Prompt: "é X7"}, parent)
	require.NoError(t, err)
	require.False(t, resolveBy.Before(started.Add(decl.Deadline)))
	require.True(t, resolveBy.Equal(meter.plannedBy.Add(time.Second)))
	require.True(t, meter.plannedBy.Equal(meter.reservedBy))
	require.True(t, meter.plannedBy.Equal(plan.dispatch.deadline))
}

func TestPackServiceCheckPreservesEarlierParentDeadline(t *testing.T) {
	_, decl, _, _ := packServiceBudgetFixture(t, "é X7")
	absolute := time.Now().Add(time.Second)
	ctx, cancel := context.WithDeadline(t.Context(), absolute)
	defer cancel()
	planner := packServicePlanner{resolve: func(ctx context.Context, _, _ string) (resolver.ServiceBinding, error) {
		d, _ := ctx.Deadline()
		require.True(t, d.Equal(absolute))
		return resolver.ServiceBinding{Deadline: 3 * time.Second}, nil
	}}
	bound, stop, _, err := planner.resolveCheck(ctx, "org", decl)
	require.NoError(t, err)
	defer stop()
	d, _ := bound.Deadline()
	require.True(t, d.Equal(absolute))
}
