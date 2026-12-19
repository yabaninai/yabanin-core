package cli

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/config"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/money"
	"github.com/reireirei/yabanin/pkg/pricing"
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
	b, decl, sealed, scopes := packServiceBudgetFixture(t, "é X7")
	prices := packServicePriceFixture(t, pricing.UnitPerCharacter, 0.0025)
	b.Price = config.PackServicePricePin{Provider: "pack-service", Model: "test-check", SHA256: prices.Provenance().SHA256}
	m := &packServiceAdmissionFixture{bound: 10_000}
	plan, err := planPackServiceHop(t.Context(), m, prices, b, decl, sealed, scopes)
	require.NoError(t, err)
	parent := newInvocationIdentity(scopes.OrgID, "shared-correlation", "session", "7", "9", "parent-model")
	f := &serviceAccountingFixture{gw: &gateway{gatewayCore: gatewayCore{invocations: store, log: slog.Default()}},
		ctx: withInvocationIdentity(t.Context(), parent), parent: parent, plan: plan, meter: m}
	t.Cleanup(observeEvent(func(ev *eventpub.Event) { f.events = append(f.events, ev) }))
	return f
}

func TestPackServiceStartRefusalNeverSends(t *testing.T) {
	store := &fakeInvocationStore{admitErr: io.EOF}
	f := newServiceAccountingFixture(t, store)
	sends := 0
	send := func() packServiceOutcome { sends++; return packServiceOutcome{state: packServiceSucceeded} }
	_, _, err := f.gw.beginPackServiceHop(f.ctx, f.plan, send)
	require.ErrorIs(t, err, ErrInvocationStoreUnavailable)
	store.admitErr = nil
	_, _, err = f.gw.beginPackServiceHop(f.ctx, f.plan, send)
	require.Error(t, err)
	require.Zero(t, sends)
	require.Empty(t, store.facts)
	require.Empty(t, f.events)
	require.Equal(t, []packServiceSpend{{f.plan.Reservation, 0, 0}}, f.meter.spend)
}

func TestPackServiceValidatedMatchSettlesBeforeParentDenial(t *testing.T) {
	store := &fakeInvocationStore{}
	f := newServiceAccountingFixture(t, store)
	const match = `{"revision":"v1","findings":[{"field":"text","start":3,"end":5,"type":"marker"}]}`
	sink := newPackServiceFixture(t, packServiceTestReply(match))
	b := sink.binding()
	b.OrgID, b.ReplyByteCap = f.parent.orgID, len(match)
	req, transport := packServiceTestPrepare(t, b), sink.transport(t, true)
	validateMatch := func(_ context.Context, reply []byte) error {
		if !bytes.Equal(reply, []byte(match)) {
			return errPackServiceValidation
		}
		return nil
	}
	hop, out, err := f.gw.beginPackServiceHop(f.ctx, f.plan, func() packServiceOutcome {
		require.Len(t, store.admitted, 1)
		require.Equal(t, "chat", store.admitted[0].Kind)
		require.NotEqual(t, f.parent.ID(), store.admitted[0].InvocationID)
		return sendPackServiceRequest(f.ctx, transport, req, packServiceTestCredential, validateMatch)
	})
	require.NoError(t, err)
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
	require.Equal(t, []packServiceSpend{{f.plan.Reservation, 10_000, 10_000}}, f.meter.spend)
	require.Len(t, f.events, 2)
	require.Equal(t, facts.InvocationID, f.events[0].InvocationID)
	require.Equal(t, "request.invalid", f.events[1].EventType)
	require.Zero(t, f.events[1].EstimatedCostUSD)
	require.False(t, f.parent.Admitted())
}

func TestPackServiceForeignParentCannotClaimPaidSend(t *testing.T) {
	store := &fakeInvocationStore{}
	f := newServiceAccountingFixture(t, store)
	ctx := withInvocationIdentity(f.ctx, newTestIdentity())
	_, _, err := f.gw.beginPackServiceHop(ctx, f.plan, func() packServiceOutcome {
		t.Fatal("sent under a different tenant's reservation")
		return packServiceOutcome{}
	})
	require.ErrorIs(t, err, errPackServiceBinding)
	require.Empty(t, store.admitted)
	require.Empty(t, store.facts)
	require.Equal(t, []packServiceSpend{{f.plan.Reservation, 0, 0}}, f.meter.spend)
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
	send := func() packServiceOutcome {
		sends++
		return packServiceOutcome{state: packServiceSucceeded, reply: []byte(`{"revision":"v1","findings":[]}`)}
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
	require.Equal(t, []packServiceSpend{{f.plan.Reservation, 10_000, 10_000}}, f.meter.spend)
	require.Empty(t, f.events)
}

func TestPackServiceTimeoutWithoutUsageRemainsUnknown(t *testing.T) {
	store := &fakeInvocationStore{}
	f := newServiceAccountingFixture(t, store)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	hop, out, err := f.gw.beginPackServiceHop(ctx, f.plan, func() packServiceOutcome {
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
	require.Equal(t, []packServiceSpend{{f.plan.Reservation, 0, 0}}, f.meter.spend)
}
