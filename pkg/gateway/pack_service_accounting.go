package cli

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/reireirei/yabanin/pkg/budget"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/provider"
)

// Copies of a reserved plan share one dispatch right, including after an ambiguous write.
type packServiceDispatch struct {
	claimed                 atomic.Bool
	admission               packServiceAdmission
	org, team, agent, model string
}

type packServiceHop struct {
	gw    *gateway
	id    *invocationIdentity
	plan  packServiceHopPlan
	event *eventpub.Event
	once  sync.Once
	err   error
}

// send performs one prepared, validated round trip. Once admitted, even a failed send needs a terminal.
func (gw *gateway) beginPackServiceHop(ctx context.Context, plan packServiceHopPlan, send func() packServiceOutcome) (*packServiceHop, packServiceOutcome, error) {
	d := plan.dispatch
	if !plan.allowsDispatch() || !d.claimed.CompareAndSwap(false, true) {
		return nil, packServiceOutcome{}, errPackServiceReservation
	}
	parent := invocationIdentityFrom(ctx)
	if parent == nil || parent.orgID != d.org || plan.Reservation.OrgID != d.org || send == nil {
		d.admission.Finalize(plan.Reservation, 0, 0)
		return nil, packServiceOutcome{}, errPackServiceBinding
	}
	id := newInvocationIdentity(d.org, parent.clientRequestID, parent.sessionID, parent.apiKeyID, parent.sessionKeyID, d.model)
	start := time.Now()
	if err := id.beginPaidDispatch(ctx, gw.invocations, invocationKindChat); err != nil {
		d.admission.Finalize(plan.Reservation, 0, 0)
		return nil, packServiceOutcome{}, err
	}
	out := send()
	hop := &packServiceHop{gw: gw, id: id, plan: plan}
	hop.event = hop.terminalEvent(out, time.Since(start))
	return hop, out, nil
}

func (h *packServiceHop) terminalEvent(out packServiceOutcome, duration time.Duration) *eventpub.Event {
	d := h.plan.dispatch
	b := eventBase{RequestID: h.id.clientRequestID, OrgID: d.org, SessionID: h.id.sessionID,
		APIKeyID: h.id.apiKeyID, SessionKeyID: h.id.sessionKeyID, TeamID: d.team, AgentID: d.agent,
		ModelRequested: d.model, ModelUsed: d.model, Method: http.MethodPost, Endpoint: "pack_service",
		DurationMs: duration.Milliseconds(), UsageSource: provider.UsageSourceNone,
		// The consumer treats a numeric zero as unknown only under unknown_price.
		EventType: "request.failed", CostStatus: "unknown_price", StatusCode: http.StatusBadGateway}
	termination := budget.TerminationUpstreamErr
	switch {
	case out.state == packServiceSucceeded && len(out.reply) > 0 && out.err == nil:
		// A validated reply confirms processing of the sealed input. The escrow bound alone does not.
		b.EventType, b.CostStatus, b.StatusCode = "request.completed", "priced", http.StatusOK
		b.EstimatedCostUSD = float64(h.plan.Quantity) * h.plan.RateUSD
		termination = budget.TerminationCompleted
	case errors.Is(out.err, context.DeadlineExceeded):
		b.StatusCode = http.StatusGatewayTimeout
	}
	ev := b.build()
	ev.Reservations = h.plan.Reservation.TuplesJSON()
	ev.Termination = string(termination)
	return ev
}

// Repeated finishes observe the first accounting result; only the durable writer may retry identical facts.
func (h *packServiceHop) finishPackServiceHop(ctx context.Context) error {
	h.once.Do(func() {
		wallet, base := reservationActuals(0, h.event.EstimatedCostUSD)
		h.plan.dispatch.admission.Finalize(h.plan.Reservation, wallet, base)
		ctx = withInvocationIdentity(ctx, h.id)
		h.err = h.gw.stampAndCommitInvocationTerminal(ctx, h.event, h.gw.log)
		if h.err == nil {
			publishEventWithContext(ctx, h.gw.publisher, h.gw.log, h.event)
		}
	})
	return h.err
}
