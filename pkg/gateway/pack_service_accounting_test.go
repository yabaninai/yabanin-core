package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/config"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/money"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/stretchr/testify/require"
)

type packServiceSpend struct {
	rsv          *budget.Reservation
	wallet, base money.MicroUSD
}

type serviceAccountingFixture struct {
	gw     *gateway
	ctx    context.Context
	parent *invocationIdentity
	plan   packServiceHopPlan
	meter  *packServiceAdmissionFixture
	events []*eventpub.Event
}

func newServiceAccountingFixture(t *testing.T, store invocationStore) *serviceAccountingFixture {
	t.Helper()
	b, _, _, _ := packServiceBudgetFixture(t, "é X7")
	return newServiceAccountingFixtureForBinding(t, store, &b)
}

func newServiceAccountingFixtureForBinding(t *testing.T, store invocationStore, b *resolver.ServiceBinding) *serviceAccountingFixture {
	t.Helper()
	_, decl, sealed, scopes := packServiceBudgetFixture(t, "é X7")
	scopes.OrgID = b.OrgID
	prices := packServicePriceFixture(t, pricing.UnitPerCharacter, 0.0025)
	b.Price = config.PackServicePricePin{Provider: "pack-service", Model: "test-check", SHA256: prices.Provenance().SHA256}
	m := &packServiceAdmissionFixture{bound: 10_000}
	plan, err := planPackServiceHop(packServiceTestContext(t, t.Context()), m, prices, *b, decl, sealed, scopes)
	require.NoError(t, err)
	parent := newInvocationIdentity(scopes.OrgID, "shared-correlation", "session", "7", "9", "parent-model")
	f := &serviceAccountingFixture{gw: &gateway{gatewayCore: gatewayCore{invocations: store, log: slog.Default()}},
		ctx: withInvocationIdentity(t.Context(), parent), parent: parent, plan: plan, meter: m}
	t.Cleanup(observeEvent(func(ev *eventpub.Event) { f.events = append(f.events, ev) }))
	return f
}

// sendOutsideHopContext dispatches from the fixture's own context, which
// carries no hop deadline, the way a broader caller context would.
func (f *serviceAccountingFixture) sendOutsideHopContext(tr *packServiceTransport, req *preparedPackServiceRequest, permit *packServiceDispatch, validate func(context.Context, []byte) (packServiceMatch, error)) packServiceOutcome {
	return sendPackServiceRequest(f.ctx, tr, req, permit, packServiceTestCredential, validate)
}

// packServiceReceiptJSON is the hand-derived durable receipt of the accounting
// fixture: its binding identity, four billable characters and pinned snapshot.
func packServiceReceiptJSON(outcome, costStatus string) string {
	return `{"outcome":"` + outcome + `","service_id":"sample-service","target":"sample-node","revision":"v1","unit":"per_character","quantity":4,` +
		`"price_digest":"sha256:d706b22397d0406e4856c0ef823619d72a727ce2337f3084f6486fb73ff3cc13","price_as_of":"2026-12-19","cost_status":"` + costStatus + `"}`
}

func TestPackServiceStartRefusalNeverSends(t *testing.T) {
	store := &fakeInvocationStore{admitErr: io.EOF}
	f := newServiceAccountingFixture(t, store)
	sends := 0
	send := func(context.Context, *packServiceDispatch) packServiceOutcome {
		sends++
		return packServiceOutcome{state: packServiceSucceeded}
	}
	_, _, err := f.gw.beginPackServiceHop(f.ctx, f.plan, send)
	require.ErrorIs(t, err, ErrInvocationStoreUnavailable)
	store.admitErr = nil
	_, _, err = f.gw.beginPackServiceHop(f.ctx, f.plan, send)
	require.Error(t, err)
	require.Zero(t, sends)
	require.Empty(t, store.facts)
	require.Empty(t, f.events)
	require.Equal(t, []packServiceSpend{{f.plan.dispatch.reservation, 0, 0}}, f.meter.spend)
}

func TestPackServiceDispatchRequiresPermit(t *testing.T) {
	sink := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	req := packServiceTestPrepare(t, sink.binding())
	out := sendPackServiceRequest(t.Context(), sink.transport(t, true), req, nil, packServiceTestCredential, packServiceTestValidate)
	require.Zero(t, sink.count.Load())
	requirePackServiceFailure(t, out, packServiceRefused, errPackServiceReservation)
}

type packServiceLateReservation struct{ packServiceAdmissionFixture }

func (a *packServiceLateReservation) Reserve(ctx context.Context, p *budget.Plan) (*budget.Reservation, error) {
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		return nil, context.Canceled
	}
	return a.packServiceAdmissionFixture.Reserve(ctx, p)
}

func TestPackServiceAdmissionDeadlineReleasesLateReservation(t *testing.T) {
	sink := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	b := sink.binding()
	f := newServiceAccountingFixtureForBinding(t, &fakeInvocationStore{}, &b)
	_, decl, sealed, _ := packServiceBudgetFixture(t, "é X7")
	prices := packServicePriceFixture(t, pricing.UnitPerCharacter, 0.0025)
	meter := &packServiceLateReservation{packServiceAdmissionFixture{bound: 10_000}}
	ctx, cancel := context.WithTimeout(f.ctx, 250*time.Millisecond)
	defer cancel()
	plan, err := planPackServiceHop(ctx, meter, prices, b, decl, sealed, budget.Request{OrgID: b.OrgID})
	if err == nil {
		req, tr := packServiceTestPrepare(t, b), sink.transport(t, true)
		_, _, _ = f.gw.beginPackServiceHop(f.ctx, plan, func(ctx context.Context, permit *packServiceDispatch) packServiceOutcome {
			return sendPackServiceRequest(ctx, tr, req, permit, packServiceTestCredential, packServiceTestValidate)
		})
	}
	require.Zero(t, sink.count.Load())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Zero(t, plan)
	require.Len(t, meter.reserved, 1)
	require.Len(t, meter.spend, 1)
	require.NotNil(t, meter.spend[0].rsv)
	require.Zero(t, meter.spend[0].wallet)
	require.Zero(t, meter.spend[0].base)
}

func TestPackServiceTransportKeepsAdmissionDeadline(t *testing.T) {
	sink := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	b := sink.binding()
	store := &fakeInvocationStore{}
	f := newServiceAccountingFixtureForBinding(t, store, &b)
	_, decl, sealed, _ := packServiceBudgetFixture(t, "é X7")
	prices := packServicePriceFixture(t, pricing.UnitPerCharacter, 0.0025)
	absolute := time.Now().Add(3 * time.Second)
	ctx, cancel := context.WithDeadline(f.ctx, absolute)
	defer cancel()
	plan, err := planPackServiceHop(ctx, f.meter, prices, b, decl, sealed, budget.Request{OrgID: b.OrgID})
	require.NoError(t, err)
	req, tr := packServiceTestPrepare(t, b), sink.transport(t, true)
	seen := make(chan time.Time, 1)
	validate := func(ctx context.Context, _ []byte) (packServiceMatch, error) {
		d, _ := ctx.Deadline()
		seen <- d
		return packServiceMatchNone, nil
	}
	// A broader transport context must not override the deadline attached to the permit.
	hop, out, err := f.gw.beginPackServiceHop(f.ctx, plan, func(_ context.Context, permit *packServiceDispatch) packServiceOutcome {
		return f.sendOutsideHopContext(tr, req, permit, validate)
	})
	require.NoError(t, err)
	require.Equal(t, packServiceSucceeded, out.state)
	require.EqualValues(t, 1, sink.count.Load())
	require.True(t, receivePackServiceTest(t, seen).Equal(absolute))
	require.NoError(t, hop.finishPackServiceHop(f.ctx))
	require.Len(t, store.facts, 1)
	require.Equal(t, packServiceReceiptJSON("checked/no-match", "priced"), store.facts[0].Fields["pack_service"])
}

func TestPackServiceDispatchRejectsMismatchedBindingOrBody(t *testing.T) {
	for _, change := range []struct {
		name string
		edit func(*preparedPackServiceRequest)
	}{
		{"endpoint path", func(p *preparedPackServiceRequest) { p.binding.Path = "/different" }},
		{"binding revision", func(p *preparedPackServiceRequest) { p.binding.Revision = "v2" }},
		{"sealed body bytes", func(p *preparedPackServiceRequest) { p.body = []byte(`{"text": "é X7"}`) }},
	} {
		t.Run(change.name, func(t *testing.T) {
			sink := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
			b := sink.binding()
			b.RequestByteCap = 64
			store := &fakeInvocationStore{}
			f := newServiceAccountingFixtureForBinding(t, store, &b)
			req := packServiceTestPrepare(t, b)
			change.edit(req)
			tr := sink.transport(t, true)
			hop, out, err := f.gw.beginPackServiceHop(f.ctx, f.plan, func(ctx context.Context, permit *packServiceDispatch) packServiceOutcome {
				return sendPackServiceRequest(ctx, tr, req, permit, packServiceTestCredential, packServiceTestValidate)
			})
			require.NoError(t, err)
			require.Zero(t, sink.count.Load())
			requirePackServiceFailure(t, out, packServiceRefused, errPackServiceReservation)
			require.NoError(t, hop.finishPackServiceHop(f.ctx))
			require.Len(t, store.facts, 1)
			require.Equal(t, packServiceReceiptJSON("blocked", "unknown_price"), store.facts[0].Fields["pack_service"])
		})
	}
}

func TestPackServiceConcurrentDispatchConsumesOnePermit(t *testing.T) {
	const sends = 8
	sink := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	store := &fakeInvocationStore{}
	b := sink.binding()
	b.MaxInFlight = sends
	f := newServiceAccountingFixtureForBinding(t, store, &b)
	req, tr := packServiceTestPrepare(t, b), sink.transport(t, true)
	hop, out, err := f.gw.beginPackServiceHop(f.ctx, f.plan, func(ctx context.Context, permit *packServiceDispatch) packServiceOutcome {
		success := testConcurrentPackServiceSends(t, sends, func() packServiceOutcome {
			return sendPackServiceRequest(ctx, tr, req, permit, packServiceTestCredential, packServiceTestValidate)
		})
		require.EqualValues(t, 1, sink.count.Load())
		return success
	})
	require.NoError(t, err)
	require.Equal(t, packServiceSucceeded, out.state)
	require.NoError(t, hop.finishPackServiceHop(f.ctx))
	require.Len(t, store.admitted, 1)
	require.Len(t, store.facts, 1)
	require.Equal(t, packServiceReceiptJSON("checked/no-match", "priced"), store.facts[0].Fields["pack_service"])
	require.Len(t, f.meter.spend, 1)
}

func testConcurrentPackServiceSends(t *testing.T, sends int, send func() packServiceOutcome) packServiceOutcome {
	t.Helper()
	start := make(chan struct{})
	done := make(chan packServiceOutcome, sends)
	for range sends {
		go func() {
			<-start
			done <- send()
		}()
	}
	close(start)
	var success packServiceOutcome
	count := 0
	for range sends {
		got := receivePackServiceTest(t, done)
		if got.state == packServiceSucceeded {
			success = got
			count++
		} else {
			requirePackServiceFailure(t, got, packServiceRefused, errPackServiceReservation)
		}
	}
	require.Equal(t, 1, count)
	return success
}

func TestPackServiceValidatedMatchSettlesBeforeParentDenial(t *testing.T) {
	store := &fakeInvocationStore{}
	match := `{"revision":"v1","findings":[{"field":"text","start":3,"end":5,"type":"marker"}]}`
	sink := newPackServiceFixture(t, packServiceTestReply(match))
	b := sink.binding()
	b.OrgID, b.ReplyByteCap = "aaa01111-1111-4111-8111-111111111111", len(match)
	f := newServiceAccountingFixtureForBinding(t, store, &b)
	req, transport := packServiceTestPrepare(t, b), sink.transport(t, true)
	validateMatch := func(_ context.Context, reply []byte) (packServiceMatch, error) {
		if !bytes.Equal(reply, []byte(match)) {
			return 0, errPackServiceValidation
		}
		return packServiceMatchFound, nil
	}
	// The validator alone proves the match; the real transport carries it to the committed receipt.
	hop, out, err := f.gw.beginPackServiceHop(f.ctx, f.plan, func(ctx context.Context, permit *packServiceDispatch) packServiceOutcome {
		require.Len(t, store.admitted, 1)
		require.Equal(t, "chat", store.admitted[0].Kind)
		require.NotEqual(t, f.parent.ID(), store.admitted[0].InvocationID)
		return sendPackServiceRequest(ctx, transport, req, permit, packServiceTestCredential, validateMatch)
	})
	require.NoError(t, err)
	require.Equal(t, packServiceMatchFound, out.match)
	require.Equal(t, match, string(out.reply))
	require.EqualValues(t, 1, sink.count.Load())
	require.NoError(t, hop.finishPackServiceHop(f.ctx))
	parentReq := httptest.NewRequestWithContext(f.ctx, http.MethodPost, "/v1/chat/completions", nil)
	parentReq.Header.Set("X-Org-Id", f.parent.orgID)
	f.gw.publishPolicyDenial(parentReq, "chat.completions", "parent-model", "", "match denied")
	require.NoError(t, hop.finishPackServiceHop(f.ctx))
	require.Len(t, store.facts, 1)
	facts := store.facts[0]
	require.Equal(t, store.admitted[0].InvocationID, facts.InvocationID)
	require.Equal(t, "shared-correlation", facts.ClientRequestID)
	require.Equal(t, "pack_service", facts.Fields["endpoint"])
	require.Equal(t, "completed", facts.Fields["termination"])
	require.Equal(t, "priced", facts.Fields["cost_status"])
	require.Equal(t, "0.01", facts.Fields["estimated_cost_usd"])
	require.JSONEq(t, `[{"scope_kind":"wallet","scope_key":"aaa01111-1111-4111-8111-111111111111","period":"","allowance_id":9,"bound_micro_usd":10000}]`, facts.Fields["reservations"])
	require.Equal(t, []packServiceSpend{{f.plan.dispatch.reservation, 10_000, 10_000}}, f.meter.spend)
	require.Len(t, f.events, 2)
	require.Equal(t, facts.InvocationID, f.events[0].InvocationID)
	published, err := json.Marshal(f.events[0].PackService)
	require.NoError(t, err)
	require.Equal(t, packServiceReceiptJSON("checked/match", "priced"), facts.Fields["pack_service"])
	require.Equal(t, facts.Fields["pack_service"], string(published), "the published event carries the receipt the facts row stored")
	require.Equal(t, "request.invalid", f.events[1].EventType)
	require.Zero(t, f.events[1].EstimatedCostUSD)
	require.False(t, f.parent.Admitted())
}

func TestPackServiceForeignParentCannotClaimPaidSend(t *testing.T) {
	store := &fakeInvocationStore{}
	f := newServiceAccountingFixture(t, store)
	ctx := withInvocationIdentity(f.ctx, newTestIdentity())
	_, _, err := f.gw.beginPackServiceHop(ctx, f.plan, func(context.Context, *packServiceDispatch) packServiceOutcome {
		t.Fatal("sent under a different tenant's reservation")
		return packServiceOutcome{}
	})
	require.ErrorIs(t, err, errPackServiceBinding)
	require.Empty(t, store.admitted)
	require.Empty(t, store.facts)
	require.Equal(t, []packServiceSpend{{f.plan.dispatch.reservation, 0, 0}}, f.meter.spend)
}

// The row lands before the disconnect; only an identical terminal projection may be replayed.
type serviceAckLossStore struct{ fakeInvocationStore }

func (s *serviceAckLossStore) RecordTerminalFacts(ctx context.Context, rec terminalFactsRecord) error {
	if err := s.fakeInvocationStore.RecordTerminalFacts(ctx, rec); err != nil {
		return err
	}
	return io.EOF
}

func TestPackServiceLostTerminalAckNeverResends(t *testing.T) {
	store := &serviceAckLossStore{}
	f := newServiceAccountingFixture(t, store)
	sends := 0
	send := func(context.Context, *packServiceDispatch) packServiceOutcome {
		sends++
		return packServiceOutcome{state: packServiceSucceeded, reply: []byte(`{"revision":"v1","findings":[]}`), match: packServiceMatchNone}
	}
	hop, _, err := f.gw.beginPackServiceHop(f.ctx, f.plan, send)
	require.NoError(t, err)
	for range 2 {
		require.ErrorIs(t, hop.finishPackServiceHop(f.ctx), io.EOF)
	}
	_, _, err = f.gw.beginPackServiceHop(f.ctx, f.plan, send)
	require.Error(t, err)
	require.Equal(t, 1, sends)
	require.Equal(t, terminalFactsAttempts, store.factsCalls)
	require.Len(t, store.facts, 1)
	require.Equal(t, packServiceReceiptJSON("checked/no-match", "priced"), store.facts[0].Fields["pack_service"])
	require.Equal(t, []packServiceSpend{{f.plan.dispatch.reservation, 10_000, 10_000}}, f.meter.spend)
	require.Empty(t, f.events)
}

// A validator that proves nothing leaves the send succeeded without a provable outcome.
func TestPackServiceUnprovenCheckWithholdsTerminal(t *testing.T) {
	store := &fakeInvocationStore{}
	sink := newPackServiceFixture(t, packServiceTestReply(`{"revision":"v1","findings":[]}`))
	b := sink.binding()
	b.ReplyByteCap = len(`{"revision":"v1","findings":[]}`)
	f := newServiceAccountingFixtureForBinding(t, store, &b)
	proveNothing := func(context.Context, []byte) (packServiceMatch, error) { return 0, nil }
	hop, out, err := f.gw.beginPackServiceHop(f.ctx, f.plan, func(ctx context.Context, permit *packServiceDispatch) packServiceOutcome {
		return sendPackServiceRequest(ctx, sink.transport(t, true), packServiceTestPrepare(t, b), permit, packServiceTestCredential, proveNothing)
	})
	require.NoError(t, err)
	require.Equal(t, packServiceSucceeded, out.state)
	require.Zero(t, out.match)
	require.Error(t, hop.finishPackServiceHop(f.ctx))
	require.Empty(t, store.facts, "an unproven check outcome never commits facts")
	require.Empty(t, f.events)
}

func TestPackServiceFailedAttemptReceiptIsDegraded(t *testing.T) {
	store := &fakeInvocationStore{}
	f := newServiceAccountingFixture(t, store)
	hop, _, err := f.gw.beginPackServiceHop(f.ctx, f.plan, func(context.Context, *packServiceDispatch) packServiceOutcome {
		return packServiceOutcome{state: packServiceAttemptFailed, err: errPackServiceStatus, match: packServiceMatchFound}
	})
	require.NoError(t, err)
	require.NoError(t, hop.finishPackServiceHop(f.ctx))
	require.Len(t, store.facts, 1)
	fields := store.facts[0].Fields
	require.Equal(t, "502", fields["status_code"])
	require.Equal(t, packServiceReceiptJSON("degraded", "unknown_price"), fields["pack_service"])
}

func TestPackServiceTimeoutWithoutUsageRemainsUnknown(t *testing.T) {
	store := &fakeInvocationStore{}
	f := newServiceAccountingFixture(t, store)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	hop, out, err := f.gw.beginPackServiceHop(ctx, f.plan, func(context.Context, *packServiceDispatch) packServiceOutcome {
		cancel()
		return packServiceOutcome{state: packServiceAttemptFailed, err: context.DeadlineExceeded}
	})
	require.NoError(t, err)
	require.ErrorIs(t, out.err, context.DeadlineExceeded)
	require.NoError(t, hop.finishPackServiceHop(ctx))
	require.Len(t, store.facts, 1)
	fields := store.facts[0].Fields
	require.Equal(t, "request.failed", fields["event_type"])
	require.Equal(t, "upstream_error", fields["termination"])
	require.Equal(t, "unknown_price", fields["cost_status"])
	require.Equal(t, "none", fields["usage_source"])
	require.Equal(t, "504", fields["status_code"])
	require.Equal(t, "0", fields["estimated_cost_usd"])
	require.Equal(t, packServiceReceiptJSON("degraded", "unknown_price"), fields["pack_service"])
	require.Equal(t, []packServiceSpend{{f.plan.dispatch.reservation, 0, 0}}, f.meter.spend)
}
