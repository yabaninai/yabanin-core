package cli

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/reireirei/yabanin/pkg/budget"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/provider"
)

// packServiceMatch is what the sender proved about a validated reply. Zero is
// what the transport leaves: a succeeded send without it has no provable outcome
// and its terminal receipt is rejected.
type packServiceMatch uint8

const (
	packServiceMatchNone packServiceMatch = iota + 1
	packServiceMatchFound
)

type packServiceHop struct {
	gw      *gateway
	id      *invocationIdentity
	plan    packServiceHopPlan
	event   *eventpub.Event
	outcome eventpub.PackServiceOutcome
	once    sync.Once
	err     error
}

// send runs synchronously: once admitted, even a refused send needs a terminal.
func (gw *gateway) beginPackServiceHop(ctx context.Context, plan packServiceHopPlan, send func(context.Context, *packServiceDispatch) packServiceOutcome) (*packServiceHop, packServiceOutcome, error) {
	d := plan.dispatch
	if d == nil || !d.state.CompareAndSwap(packServiceReserved, packServiceStarting) {
		return nil, packServiceOutcome{}, errPackServiceReservation
	}
	defer d.state.Store(packServiceSpent)
	parent := invocationIdentityFrom(ctx)
	org := d.binding.OrgID
	if parent == nil || parent.orgID != org || d.reservation.OrgID != org || send == nil {
		d.admission.Finalize(d.reservation, 0, 0)
		return nil, packServiceOutcome{}, errPackServiceBinding
	}
	ctx, cancel := context.WithDeadline(ctx, d.deadline)
	defer cancel()
	if err := ctx.Err(); err != nil {
		d.admission.Finalize(d.reservation, 0, 0)
		return nil, packServiceOutcome{}, err
	}
	id := newInvocationIdentity(org, parent.clientRequestID, parent.sessionID, parent.apiKeyID, parent.sessionKeyID, d.binding.Price.Model)
	start := time.Now()
	if err := id.beginPaidDispatch(ctx, gw.invocations, invocationKindChat); err != nil {
		d.admission.Finalize(d.reservation, 0, 0)
		return nil, packServiceOutcome{}, err
	}
	d.state.Store(packServiceReady)
	out := send(ctx, d)
	hop := &packServiceHop{gw: gw, id: id, plan: plan, outcome: packServiceReceiptOutcome(out)}
	hop.event = hop.terminalEvent(out, time.Since(start))
	return hop, out, nil
}

func (h *packServiceHop) terminalEvent(out packServiceOutcome, duration time.Duration) *eventpub.Event {
	d := h.plan.dispatch
	b := eventBase{RequestID: h.id.clientRequestID, OrgID: d.binding.OrgID, SessionID: h.id.sessionID,
		APIKeyID: h.id.apiKeyID, SessionKeyID: h.id.sessionKeyID, TeamID: d.team, AgentID: d.agent,
		ModelRequested: d.binding.Price.Model, ModelUsed: d.binding.Price.Model, Method: http.MethodPost, Endpoint: "pack_service",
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
	ev.Reservations = d.reservation.TuplesJSON()
	ev.Termination = string(termination)
	return ev
}

// packServiceReceiptOutcome maps a send result onto the fixed receipt outcome.
// Zero means nothing is provable: the receipt is then rejected instead of guessed.
func packServiceReceiptOutcome(out packServiceOutcome) eventpub.PackServiceOutcome {
	switch {
	case out.state == packServiceSucceeded && out.match == packServiceMatchFound:
		return eventpub.PackServiceCheckedMatch
	case out.state == packServiceSucceeded && out.match == packServiceMatchNone:
		return eventpub.PackServiceCheckedNoMatch
	case out.state == packServiceAttemptFailed:
		return eventpub.PackServiceDegraded
	case out.state == packServiceRefused:
		return eventpub.PackServiceBlocked
	}
	return ""
}

// receipt binds the outcome to the serving identity and the price facts pinned
// at dispatch. The sealed request, the reply and its findings never ride it.
func (h *packServiceHop) receipt() *eventpub.PackServiceReceipt {
	b := h.plan.dispatch.binding
	return &eventpub.PackServiceReceipt{
		Outcome: h.outcome, ServiceID: b.ID, Target: b.Target, Revision: b.Revision,
		PriceUnit: h.plan.Unit, Quantity: h.plan.Quantity, PriceDigest: h.plan.PriceDigest, PriceAsOf: h.plan.PriceAsOf,
		CostStatus: h.event.CostStatus,
	}
}

// Repeated finishes observe the first accounting result; only the durable writer may retry identical facts.
func (h *packServiceHop) finishPackServiceHop(ctx context.Context) error {
	h.once.Do(func() {
		h.event.PackService = h.receipt()
		wallet, base := reservationActuals(0, h.event.EstimatedCostUSD)
		d := h.plan.dispatch
		d.admission.Finalize(d.reservation, wallet, base)
		ctx = withInvocationIdentity(ctx, h.id)
		h.err = h.gw.stampAndCommitInvocationTerminal(ctx, h.event, h.gw.log)
		if h.err == nil {
			publishEventWithContext(ctx, h.gw.publisher, h.gw.log, h.event)
		}
	})
	return h.err
}
