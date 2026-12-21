package cli

// The accounting seeds pin the record a paid service hop leaves: the receipt
// outcome, the priced or unknown cost, and the escrow it releases.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func fuzzSeedPackServiceAccounting(f *fuzzSeedRegistrar) {
	sbGapDispatch(f,
		packServiceSeedValidatedMatchSettles,
		packServiceSeedCheckedNoMatchReceipt,
		packServiceSeedFailedReceipts,
		packServiceSeedUnprovenCheckWithholdsTerminal,
		packServiceSeedStartRefusals,
		packServiceSeedStartAfterDeadline,
		packServiceSeedLostTerminalAckNeverResends,
	)
}

func packServiceSeedValidatedMatchSettles(t *testing.T, _ string) {
	t.Helper()
	store := &fakeInvocationStore{}
	match := `{"revision":"v1","findings":[{"field":"text","start":3,"end":5,"type":"marker"}]}`
	sink := newPackServiceFixture(t, packServiceTestReply(match))
	b := sink.binding()
	b.ReplyByteCap = len(match)
	f := newServiceAccountingFixtureForBinding(t, store, &b)
	transport := sink.transport(t, true)
	hop, out, err := f.gw.beginPackServiceHop(f.ctx, f.plan, func(ctx context.Context, permit *packServiceDispatch) packServiceOutcome {
		require.Len(t, store.admitted, 1, "the durable start precedes the send")
		return sendPackServiceRequest(ctx, transport, packServiceTestPrepare(t, b), permit, packServiceTestCredential,
			func(_ context.Context, reply []byte) (packServiceMatch, error) {
				if !bytes.Equal(reply, []byte(match)) {
					return 0, errPackServiceValidation
				}
				return packServiceMatchFound, nil
			})
	})
	require.NoError(t, err)
	require.Equal(t, packServiceMatchFound, out.match)
	require.Equal(t, match, string(out.reply))
	require.EqualValues(t, 1, sink.count.Load())
	require.NoError(t, hop.finishPackServiceHop(f.ctx))
	require.NoError(t, hop.finishPackServiceHop(f.ctx), "only the first finish accounts")
	require.Len(t, store.facts, 1)
	facts := store.facts[0]
	require.Equal(t, store.admitted[0].InvocationID, facts.InvocationID)
	require.Equal(t, "completed", facts.Fields["termination"])
	require.Equal(t, "priced", facts.Fields["cost_status"])
	require.Equal(t, "0.01", facts.Fields["estimated_cost_usd"])
	require.Equal(t, packServiceReceiptJSON("checked/match", "priced"), facts.Fields["pack_service"])
	require.Equal(t, []packServiceSpend{{f.plan.dispatch.reservation, 10_000, 10_000}}, f.meter.spend)
	require.Len(t, f.events, 1)
	published, err := json.Marshal(f.events[0].PackService)
	require.NoError(t, err)
	require.Equal(t, facts.Fields["pack_service"], string(published), "the published event carries the receipt the facts row stored")
}

func packServiceSeedCheckedNoMatchReceipt(t *testing.T, _ string) {
	t.Helper()
	store := &fakeInvocationStore{}
	sink := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	b := sink.binding()
	f := newServiceAccountingFixtureForBinding(t, store, &b)
	hop, out, err := f.gw.beginPackServiceHop(f.ctx, f.plan, func(ctx context.Context, permit *packServiceDispatch) packServiceOutcome {
		return sendPackServiceRequest(ctx, sink.transport(t, true), packServiceTestPrepare(t, b), permit, packServiceTestCredential, packServiceTestValidate)
	})
	require.NoError(t, err)
	require.Equal(t, packServiceMatchNone, out.match)
	require.EqualValues(t, 1, sink.count.Load())
	require.NoError(t, hop.finishPackServiceHop(f.ctx))
	require.Len(t, store.facts, 1)
	require.Equal(t, "completed", store.facts[0].Fields["termination"])
	require.Equal(t, packServiceReceiptJSON("checked/no-match", "priced"), store.facts[0].Fields["pack_service"])
	require.Equal(t, []packServiceSpend{{f.plan.dispatch.reservation, 10_000, 10_000}}, f.meter.spend)
}

func packServiceSeedFailedReceipts(t *testing.T, _ string) {
	t.Helper()
	for _, tc := range []struct {
		name    string
		out     packServiceOutcome
		status  string
		outcome string
	}{
		{name: "refused send", out: packServiceOutcome{state: packServiceRefused, err: errPackServiceStatus}, status: "502", outcome: "blocked"},
		{name: "failed attempt", out: packServiceOutcome{state: packServiceAttemptFailed, err: errPackServiceStatus, match: packServiceMatchFound}, status: "502", outcome: "degraded"},
		{name: "timed out", out: packServiceOutcome{state: packServiceAttemptFailed, err: context.DeadlineExceeded}, status: "504", outcome: "degraded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeInvocationStore{}
			f := newServiceAccountingFixture(t, store)
			hop, _, err := f.gw.beginPackServiceHop(f.ctx, f.plan, func(context.Context, *packServiceDispatch) packServiceOutcome { return tc.out })
			require.NoError(t, err)
			require.NoError(t, hop.finishPackServiceHop(f.ctx))
			require.Len(t, store.facts, 1)
			fields := store.facts[0].Fields
			require.Equal(t, tc.status, fields["status_code"])
			require.Equal(t, "unknown_price", fields["cost_status"])
			require.Equal(t, packServiceReceiptJSON(tc.outcome, "unknown_price"), fields["pack_service"])
			require.Equal(t, []packServiceSpend{{f.plan.dispatch.reservation, 0, 0}}, f.meter.spend)
		})
	}
}

func packServiceSeedUnprovenCheckWithholdsTerminal(t *testing.T, _ string) {
	t.Helper()
	store := &fakeInvocationStore{}
	sink := newPackServiceFixture(t, packServiceTestReply(`{"revision":"v1","findings":[]}`))
	b := sink.binding()
	b.ReplyByteCap = len(`{"revision":"v1","findings":[]}`)
	f := newServiceAccountingFixtureForBinding(t, store, &b)
	hop, out, err := f.gw.beginPackServiceHop(f.ctx, f.plan, func(ctx context.Context, permit *packServiceDispatch) packServiceOutcome {
		return sendPackServiceRequest(ctx, sink.transport(t, true), packServiceTestPrepare(t, b), permit, packServiceTestCredential,
			func(context.Context, []byte) (packServiceMatch, error) { return 0, nil })
	})
	require.NoError(t, err)
	require.Equal(t, packServiceSucceeded, out.state)
	require.Zero(t, out.match)
	require.Error(t, hop.finishPackServiceHop(f.ctx))
	require.Empty(t, store.facts, "an unproven check outcome never commits facts")
	require.Empty(t, f.events)
	require.Len(t, f.meter.spend, 1, "the escrow is still released")
}

func packServiceSeedStartRefusals(t *testing.T, _ string) {
	t.Helper()
	sends := 0
	send := func(context.Context, *packServiceDispatch) packServiceOutcome {
		sends++
		return packServiceOutcome{state: packServiceSucceeded}
	}
	// A durable start that fails releases the escrow, never sends and spends the permit.
	store := &fakeInvocationStore{admitErr: io.EOF}
	f := newServiceAccountingFixture(t, store)
	_, _, err := f.gw.beginPackServiceHop(f.ctx, f.plan, send)
	require.ErrorIs(t, err, ErrInvocationStoreUnavailable)
	_, _, err = f.gw.beginPackServiceHop(f.ctx, f.plan, send)
	require.ErrorIs(t, err, errPackServiceReservation)
	require.Zero(t, sends)
	require.Empty(t, store.admitted)
	require.Equal(t, []packServiceSpend{{f.plan.dispatch.reservation, 0, 0}}, f.meter.spend)
	// A caller from another tenant, or without an invocation identity, cannot claim the paid send.
	foreign := newServiceAccountingFixture(t, &fakeInvocationStore{})
	_, _, err = foreign.gw.beginPackServiceHop(withInvocationIdentity(foreign.ctx, newTestIdentity()), foreign.plan, send)
	require.ErrorIs(t, err, errPackServiceBinding)
	require.Equal(t, []packServiceSpend{{foreign.plan.dispatch.reservation, 0, 0}}, foreign.meter.spend)
	anonymous := newServiceAccountingFixture(t, &fakeInvocationStore{})
	_, _, err = anonymous.gw.beginPackServiceHop(t.Context(), anonymous.plan, send)
	require.ErrorIs(t, err, errPackServiceBinding)
	require.Equal(t, []packServiceSpend{{anonymous.plan.dispatch.reservation, 0, 0}}, anonymous.meter.spend)
	require.Zero(t, sends)
}

func packServiceSeedStartAfterDeadline(t *testing.T, _ string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		f := newServiceAccountingFixture(t, &fakeInvocationStore{})
		// The bubble clock expires the planning deadline without a wall-clock wait.
		time.Sleep(6 * time.Second)
		sends := 0
		_, _, err := f.gw.beginPackServiceHop(f.ctx, f.plan, func(context.Context, *packServiceDispatch) packServiceOutcome {
			sends++
			return packServiceOutcome{}
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Zero(t, sends)
		require.Equal(t, []packServiceSpend{{f.plan.dispatch.reservation, 0, 0}}, f.meter.spend)
	})
}

func packServiceSeedLostTerminalAckNeverResends(t *testing.T, _ string) {
	t.Helper()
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
	require.ErrorIs(t, err, errPackServiceReservation)
	require.Equal(t, 1, sends)
	require.Equal(t, terminalFactsAttempts, store.factsCalls)
	require.Len(t, store.facts, 1)
	require.Equal(t, packServiceReceiptJSON("checked/no-match", "priced"), store.facts[0].Fields["pack_service"])
	require.Equal(t, []packServiceSpend{{f.plan.dispatch.reservation, 10_000, 10_000}}, f.meter.spend)
	require.Empty(t, f.events)
}
