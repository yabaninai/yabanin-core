package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/jackc/pgx/v5/pgconn"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/stretchr/testify/require"
)

func fuzzRiGapInvocation(f *fuzzSeedRegistrar) {
	riGapDispatch(f, riGapStartLatched, riGapTerminalWins, riGapLocalVoid, riGapVoidRetry,
		riGapProjectionBinding, riGapNoStore, riGapNoPool, riGapMissingIdentity,
		riGapUnwiredTerminal, riGapRetryDeadline, riGapRetryClass, riGapStartRefusal)
}

func riGapStartLatched(t *testing.T, text string) {
	t.Helper()
	h, s := newTestIdentity(), &fakeInvocationStore{admitErr: errors.New(text)}
	require.ErrorIs(t, h.beginPaidDispatch(t.Context(), s, invocationKindChat), ErrInvocationStoreUnavailable)
	s.admitErr = nil
	require.ErrorContains(t, h.beginPaidDispatch(t.Context(), s, invocationKindStream), "start refusal latched")
	require.False(t, h.Admitted())
	require.Empty(t, s.admitted)
}

func riGapTerminalWins(t *testing.T, text string) {
	t.Helper()
	h, s, ctx := newTestIdentity(), &fakeInvocationStore{}, t.Context()
	fields := map[string]string{"event_type": "request.completed", "request_id": text}
	require.ErrorContains(t, h.recordTerminalFacts(ctx, s, fields), "require an admitted invocation")
	require.NoError(t, h.beginPaidDispatch(ctx, s, invocationKindChat))
	require.NoError(t, h.beginPaidDispatch(ctx, s, invocationKindStream))
	require.Len(t, s.admitted, 1)
	require.Equal(t, invocationKindChat, h.Kind())
	require.ErrorContains(t, h.recordTerminalFacts(ctx, s, map[string]string{}), "projection is empty")
	require.NoError(t, h.recordTerminalFacts(ctx, s, fields))
	require.ErrorIs(t, h.recordTerminalFacts(ctx, s, map[string]string{"event_type": "request.failed"}), ErrTerminalFactsDivergent)
	require.ErrorIs(t, h.beginPaidDispatch(ctx, s, invocationKindChat), ErrInvocationTerminal)
	require.ErrorIs(t, h.void(ctx, s), ErrInvocationTerminal)
	require.Empty(t, s.voided)
	require.Len(t, s.facts, 1)
	require.Equal(t, text, s.facts[0].Fields["request_id"])
}

func riGapLocalVoid(t *testing.T, text string) {
	t.Helper()
	h, s, ctx := newTestIdentity(), &fakeInvocationStore{}, t.Context()
	require.ErrorContains(t, h.beginPaidDispatch(ctx, s, text), "invalid invocation kind")
	require.NoError(t, h.void(ctx, s))
	require.ErrorIs(t, h.beginPaidDispatch(ctx, s, invocationKindChat), ErrInvocationVoided)
	require.ErrorIs(t, h.recordTerminalFacts(ctx, s, map[string]string{"request_id": text}), ErrInvocationVoided)
	require.Empty(t, s.admitted)
	require.Empty(t, s.voided)
	require.Empty(t, s.facts)
}

func riGapVoidRetry(t *testing.T, text string) {
	t.Helper()
	h, s := newTestIdentity(), &fakeInvocationStore{voidErr: errors.New(text)}
	ctx := withInvocationIdentity(t.Context(), h)
	require.NoError(t, h.beginPaidDispatch(ctx, s, invocationKindChat))
	var buf bytes.Buffer
	gw := &gateway{invocations: s}
	gw.voidUndispatchedInvocation(ctx, slog.New(slog.NewTextHandler(&buf, nil)))
	require.Contains(t, buf.String(), "could not close admission after local refusal")
	require.Contains(t, buf.String(), h.ID())
	require.Contains(t, buf.String(), text)
	require.Empty(t, s.voided)
	require.ErrorIs(t, h.beginPaidDispatch(ctx, s, invocationKindChat), ErrInvocationVoided)
	s.voidErr = nil
	require.NoError(t, h.void(ctx, s))
	require.Equal(t, []string{h.ID()}, s.voided)
}

func riGapProjectionBinding(t *testing.T, text string) {
	t.Helper()
	h, s, ctx := newTestIdentity(), &fakeInvocationStore{}, t.Context()
	require.NoError(t, h.beginPaidDispatch(ctx, s, invocationKindChat))
	require.EqualError(t, h.commitInvocationTerminal(ctx, s, nil), "terminal commit requires an event")
	ev := &eventpub.Event{InvocationID: text, EventType: "request.completed", OrgID: text}
	require.ErrorContains(t, h.commitInvocationTerminal(ctx, s, ev), "not the admitted identity")
	ev.InvocationID = h.ID()
	require.ErrorContains(t, h.commitInvocationTerminal(ctx, s, ev), "not the admitted org")
	ev.OrgID = "org-1"
	require.ErrorContains(t, h.commitInvocationTerminal(ctx, s, ev), "terminal projection")
	require.Zero(t, s.factsCalls)
}

func riGapNoStore(t *testing.T, text string) {
	t.Helper()
	h := newTestIdentity()
	require.ErrorIs(t, h.void(t.Context(), nil), ErrInvocationStoreUnavailable)
	require.ErrorIs(t, h.recordTerminalFacts(t.Context(), nil, map[string]string{"request_id": text}), ErrInvocationStoreUnavailable)
	require.False(t, h.Admitted())
}

func riGapNoPool(t *testing.T, text string) {
	t.Helper()
	s, ctx := NewPGInvocationStore(nil), t.Context()
	rec := riGapDBRecord(text)
	require.ErrorIs(t, s.AdmitInvocation(ctx, admissionRecord{
		InvocationID: rec.InvocationID, OrgID: rec.OrgID, Kind: rec.Kind, ClientRequestID: text,
	}), ErrInvocationStoreUnavailable)
	require.ErrorIs(t, s.VoidInvocation(ctx, rec.InvocationID), ErrInvocationStoreUnavailable)
	require.ErrorIs(t, s.RecordTerminalFacts(ctx, rec), ErrInvocationStoreUnavailable)
}

func riGapMissingIdentity(t *testing.T, _ string) {
	t.Helper()
	gw := &gateway{}
	ctx := withInvocationIdentity(t.Context(), nil)
	require.Equal(t, t.Context(), ctx)
	require.Empty(t, invocationIDFromCtx(ctx))
	require.ErrorContains(t, gw.confirmPaidInvocation(ctx, invocationKindChat), "no invocation identity")
	ctx = withInvocationIdentity(ctx, newTestIdentity())
	require.ErrorContains(t, gw.confirmPaidInvocation(ctx, invocationKindChat), "no invocation store")
}

func riGapUnwiredTerminal(t *testing.T, text string) {
	t.Helper()
	h, s := newTestIdentity(), &fakeInvocationStore{}
	require.NoError(t, h.beginPaidDispatch(t.Context(), s, invocationKindChat))
	gw := &gateway{}
	ev := &eventpub.Event{RequestID: text}
	err := gw.stampAndCommitInvocationTerminal(withInvocationIdentity(t.Context(), h), ev, g5DiscardLogger())
	require.ErrorIs(t, err, ErrInvocationStoreUnavailable)
	require.Equal(t, h.ID(), ev.InvocationID)
	require.Positive(t, ev.TS)
	require.Empty(t, s.facts)
}

func riGapRetryDeadline(t *testing.T, _ string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		calls := 0
		err := retryInvocationWrite(t.Context(), func(ctx context.Context) error {
			calls++
			<-ctx.Done()
			return io.EOF
		})
		require.ErrorIs(t, err, io.EOF)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 1, calls)
	})
}

func riGapRetryClass(t *testing.T, text string) {
	t.Helper()
	require.True(t, shouldRetryTerminalCommit(&pgconn.PgError{Code: "57P01", Message: text}))
	require.True(t, shouldRetryTerminalCommit(&pgconn.PgError{Code: "08006", Message: text}))
	require.False(t, shouldRetryTerminalCommit(&pgconn.PgError{Code: "23503", Message: text}))
	require.False(t, shouldRetryTerminalCommit(ErrTerminalFactsDivergent))
}

func riGapStartRefusal(t *testing.T, text string) {
	t.Helper()
	rec := httptest.NewRecorder()
	writeInvocationStartRefusal(rec, errors.New(text))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Equal(t, "refusing paid dispatch: "+text, paidUnaryEnvelope(t, rec).Message)
}
