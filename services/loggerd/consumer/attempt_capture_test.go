package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/stretchr/testify/require"
)

func TestAttemptCaptureOptionalTerminalRecovery(t *testing.T) {
	facts := chargedTerminalFacts()
	for _, raw := range []string{"", `{"dispatched":0,"lifecycle_complete":true,"records":null}`, `{"dispatched":1,"dispatched":0,"lifecycle_complete":true,"records":null}`} {
		if raw != "" {
			facts["attempt_capture_v1"] = raw
		}
		b, err := json.Marshal(facts)
		require.NoError(t, err)
		decoded, err := eventpublisher.DecodeTerminalAccounting(b, testInvocationID, "org-abc")
		require.NoError(t, err)
		capture := takeAttemptCapture(decoded)
		if raw == "" {
			require.Nil(t, capture)
		} else {
			require.NotNil(t, capture)
			require.Equal(t, raw == `{"dispatched":0,"lifecycle_complete":true,"records":null}`, capture.LifecycleComplete)
		}
		require.NotContains(t, decoded, "attempt_capture_v1")
		require.Equal(t, "0.05", decoded["resale_cost_usd"])
	}
}

type attemptDeliveryTx struct{ *mockTx }

func TestAttemptCaptureNonScalarCannotDisableAccountingValidation(t *testing.T) {
	facts := chargedTerminalFacts()
	facts["attempt_capture_v1"] = []string{"unexpected"}
	b, err := json.Marshal(facts)
	require.NoError(t, err)
	decoded, err := eventpublisher.DecodeTerminalAccounting(b, testInvocationID, "org-abc")
	require.NoError(t, err)
	require.False(t, takeAttemptCapture(decoded).LifecycleComplete)
	facts["resale_cost_usd"] = 1
	b, err = json.Marshal(facts)
	require.NoError(t, err)
	_, err = eventpublisher.DecodeTerminalAccounting(b, testInvocationID, "org-abc")
	require.Error(t, err)
}

func (*attemptDeliveryTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected replay lookup on first delivery")
}

type attemptParentKey int64

func (k attemptParentKey) Scan(dest ...any) error { *(dest[0].(*int64)) = int64(k); return nil }

func TestAttemptCaptureLoggerSealsCommittedFactsNotWire(t *testing.T) {
	facts := chargedTerminalFacts()
	facts["attempt_capture_v1"] = `{"dispatched":1,"lifecycle_complete":true,"records":[{"ordinal":1,"hop":1,"pass":1,"candidate_id":"alpha","provider":"openai","model_requested":"alpha","outcome":"executed","no_send":false,"http_status":200,"termination":"completed","error_class":"","start_ms":1,"first_byte_ms":3,"end_ms":9}]}`
	admission := admissionRow(1, &fakeRow{vals: []any{"org-abc", "admitted"}}, facts)
	db := &mockDB{}
	db.BeginTxFn = func(context.Context) (InboxTx, error) {
		return &attemptDeliveryTx{&mockTx{parent: db, pending: map[string]bool{}}}, nil
	}
	db.QueryRowFn = func(ctx context.Context, q string, args ...any) pgx.Row {
		switch {
		case strings.Contains(q, "SELECT id FROM request_logs"):
			require.Equal(t, []any{"org-abc", testInvocationID}, args[:2])
			return attemptParentKey(731)
		case strings.Contains(q, "FROM request_attempt_sets"):
			return errRow{err: pgx.ErrNoRows}
		default:
			return admission(ctx, q, args...)
		}
	}
	var inserts [][]any
	db.ExecFn = func(_ context.Context, q string, args ...any) (pgconn.CommandTag, error) {
		if strings.Contains(q, "INSERT INTO request_attempt") {
			inserts = append(inserts, args)
		}
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	}
	msg := invocationChargedMsg("41-2")
	msg.Values["attempt_capture_v1"] = `{"dispatched":0,"lifecycle_complete":true,"records":null}`
	c := NewWithCreditStore(&mockRedis{}, db, "events:queue", silentLogger(), nil)
	require.NoError(t, c.processMessage(t.Context(), msg))
	require.Len(t, inserts, 2)
	require.Equal(t, []any{int64(731), "org-abc", testInvocationID, "complete"}, inserts[0])
	require.Equal(t, []any{"org-abc", testInvocationID, 1, 1, 1, "alpha", "openai", "alpha", "executed", false}, inserts[1][:10])
	require.Equal(t, 200, *inserts[1][10].(*int))
	require.Equal(t, "completed", inserts[1][11])
}
