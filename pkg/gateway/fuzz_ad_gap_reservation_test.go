package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/reireirei/yabanin/pkg/budget"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/metrics"
	"github.com/reireirei/yabanin/pkg/money"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/stretchr/testify/require"
)

func fuzzAdGapReservationDenials(f *fuzzSeedRegistrar) {
	f.Helper()
	cases := []struct {
		name         string
		denial       *budget.Denial
		status       int
		kind, detail string
	}{
		{"wallet_exhausted", &budget.Denial{Scope: budget.ScopeWallet, Err: budget.ErrInsufficientCapacity}, 402, "insufficient_credits", "insufficient credits for this request"},
		{"team_exhausted", &budget.Denial{Scope: budget.ScopeTeamMonth, Err: budget.ErrInsufficientCapacity}, 429, "budget_exceeded", "team budget limit reached"},
		{"agent_exhausted", &budget.Denial{Scope: budget.ScopeAgentDay, Err: budget.ErrInsufficientCapacity}, 429, "agent_budget_exceeded", "agent daily budget limit reached"},
		{"session_exhausted", &budget.Denial{Scope: budget.ScopeSession, Err: budget.ErrInsufficientCapacity}, 429, "session_budget_exceeded", "session budget limit reached"},
		{"unspecified_scope_exhausted", &budget.Denial{Err: budget.ErrInsufficientCapacity}, 429, "budget_exceeded", "budget limit reached"},
		{"team_unconfigured", &budget.Denial{Scope: budget.ScopeTeamMonth, Err: budget.ErrNoCapacitySource}, 403, "budget_not_configured", "team has no budget configured — spending is disabled until a budget is set"},
		{"agent_unconfigured", &budget.Denial{Scope: budget.ScopeAgentDay, Err: budget.ErrNoCapacitySource}, 403, "agent_budget_not_configured", "agent has no budget configured — spending is disabled until a budget is set"},
		{"session_unconfigured", &budget.Denial{Scope: budget.ScopeSession, Err: budget.ErrNoCapacitySource}, 403, "session_budget_not_configured", "session key has no cost limit configured"},
		{"wallet_unconfigured", &budget.Denial{Scope: budget.ScopeWallet, Err: budget.ErrNoCapacitySource}, 402, "insufficient_credits", "no credit wallet for this organization"},
		{"no_denial_detail", nil, 503, "service_unavailable_error", "reservation admission failed"},
	}
	postures := make([]func(*testing.T, string), 0, len(cases))
	for _, tc := range cases {
		postures = append(postures, func(t *testing.T, _ string) {
			t.Helper()
			t.Run(tc.name, func(t *testing.T) {
				t.Helper()
				rec := httptest.NewRecorder()
				writeReservationDenial(rec, tc.denial)
				adGapDenialEnvelope(t, rec, tc.status, tc.kind, tc.detail)
			})
		})
	}
	adGapDispatch(f, postures...)
}

func adGapDenialEnvelope(t *testing.T, rec *httptest.ResponseRecorder, status int, kind, detail string) {
	t.Helper()
	require.Equal(t, status, rec.Code)
	want, err := json.Marshal(map[string]map[string]string{"error": {"type": kind, "message": detail}})
	require.NoError(t, err)
	require.JSONEq(t, string(want), rec.Body.String())
}

func fuzzAdGapReservation(f *fuzzSeedRegistrar) {
	f.Helper()
	adGapDispatch(f, adGapReservationInvalidBound, adGapChainNoPrimary, adGapChainBillableOnly,
		adGapReservationHistoryAllowLoss, adGapShadowEstimate, adGapShadowGrant,
		adGapReservationFinalize, adGapSessionRequiresMatchingCap, adGapOrgSettingsUnwired,
		adGapOrgSettingsFailure, adGapOrgSettingsLoad)
}

func adGapReservationInvalidBound(t *testing.T, text string) {
	t.Helper()
	gw := &gateway{admission: adGapReservationAdmission(nil, budget.ModeEnforce, g2EnforceLoader)}
	req := adGapReservationRequest(text)
	req.UnitQty = nil
	rec, gate, ok := adGapReservationPlan(t, gw, req)
	require.False(t, ok)
	require.Nil(t, gate)
	adGapDenialEnvelope(t, rec, http.StatusBadRequest, "invalid_request_error",
		`request cannot be cost-bounded: budget: invalid estimate request: unit kind "per_image" without a quantity`)
}

func adGapChainNoPrimary(t *testing.T, text string) {
	t.Helper()
	gw := &gateway{res: stubModelResolver{text: {ModelName: text}}}
	chain := gw.reservationChain(t.Context(), resolver.ModelInfo{FailoverModels: []string{text}})
	require.Nil(t, chain, "failovers cannot replace an absent primary in the priced chain")
}

func adGapChainBillableOnly(t *testing.T, text string) {
	t.Helper()
	res := fam01SelectiveResolver{known: map[string]resolver.ModelInfo{
		text: {ModelName: text, Provider: "anthropic"},
	}}
	gw := &gateway{res: res}
	chain := gw.reservationChain(t.Context(), resolver.ModelInfo{ModelName: "primary", Provider: "openai",
		FailoverModels: []string{"", "primary", "empty", text}})
	require.Equal(t, []budget.ChainHop{{Provider: "openai", Model: "primary"}, {Provider: "anthropic", Model: text}}, chain)
}

func adGapReservationHistoryAllowLoss(t *testing.T, _ string) {
	t.Helper()
	outage := stubHistoryProbe{state: budget.HistoryStateWriteUnavailable}
	gw := &gateway{admission: historyOnlyController(t, outage, budget.HistoryModeAllowLoss)}
	rec, gate, ok := adGapReservationPlan(t, gw, budget.Request{})
	require.True(t, ok)
	require.Nil(t, gate, "explicit allow-loss mode does not turn on the money leg")
	require.Empty(t, rec.Body.String())
}

func adGapShadowEstimate(t *testing.T, text string) {
	t.Helper()
	counter := metrics.ReservationsWouldDenyTotal.WithLabelValues("unpriced")
	before := testutil.ToFloat64(counter)
	gw := &gateway{admission: adGapReservationAdmission(nil, budget.ModeShadow, adGapShadowLoader)}
	rec, gate, ok := adGapReservationPlan(t, gw, budget.Request{OrgID: text})
	require.True(t, ok)
	require.NotNil(t, gate)
	require.Empty(t, rec.Body.String())
	require.Empty(t, gate.plan.WouldDeny, "the planning refusal must be drained exactly once")
	require.True(t, gate.reserve(t.Context()))
	require.Nil(t, gate.rsv)
	require.InDelta(t, before+1, testutil.ToFloat64(counter), 0)
}

func adGapShadowGrant(t *testing.T, text string) {
	t.Helper()
	counter := metrics.ReservationsWouldDenyTotal.WithLabelValues("wallet")
	before := testutil.ToFloat64(counter)
	db := &adGapWalletDB{balanceCents: 1}
	store := budget.NewReservationStoreWithConfig(db, g2DiscardLogger(), budget.ReservationConfig{})
	gw := &gateway{admission: adGapReservationAdmission(store, budget.ModeShadow, adGapShadowLoader)}
	rec, gate, ok := adGapReservationPlan(t, gw, adGapReservationRequest(text))
	require.True(t, ok)
	require.NotNil(t, gate)
	require.Empty(t, gate.plan.WouldDeny)
	// Capacity can change after the probe; the transaction sees the new balance.
	db.balanceCents = 0
	require.True(t, gate.reserve(t.Context()))
	require.Nil(t, gate.rsv)
	require.Empty(t, rec.Body.String())
	require.Empty(t, gate.plan.WouldDeny)
	require.InDelta(t, before+1, testutil.ToFloat64(counter), 0)
	require.Zero(t, db.durableReserved)
	require.Zero(t, db.commits)
	require.Equal(t, 1, db.rollbacks)
}

func adGapReservationFinalize(t *testing.T, text string) {
	t.Helper()
	db := &adGapWalletDB{balanceCents: 100}
	store := budget.NewReservationStoreWithConfig(db, g2DiscardLogger(), budget.ReservationConfig{})
	adm := adGapReservationAdmission(store, budget.ModeEnforce, g2EnforceLoader)
	gw := &gateway{admission: adm}
	rec, gate, ok := adGapReservationPlan(t, gw, adGapReservationRequest(text))
	require.True(t, ok)
	require.NotNil(t, gate)
	require.True(t, gate.reserve(t.Context()))
	require.NotNil(t, gate.rsv)
	require.Empty(t, rec.Body.String())
	require.Equal(t, int64(2_000), db.durableReserved)
	require.Equal(t, 1, db.commits)
	require.Zero(t, adm.LocalEscrow(), "the full allowance is in flight")

	ev := &eventpub.Event{}
	gate.finalize(ev, 0.000250, 0.000100, budget.TerminationClientCancel)
	require.Equal(t, "client_cancel", ev.Termination)
	require.JSONEq(t, `[{"scope_kind":"wallet","scope_key":"`+text+`","period":"","allowance_id":42,"bound_micro_usd":2000}]`, ev.Reservations)
	require.Equal(t, money.MicroUSD(1_750), adm.LocalEscrow(), "release the bound less the wallet's resale charge")
	gate.finalize(&eventpub.Event{}, 0.000250, 0.000100, budget.TerminationClientCancel)
	require.Equal(t, money.MicroUSD(1_750), adm.LocalEscrow(), "a second finish cannot charge twice")
}

func adGapReservationAdmission(store *budget.ReservationStore, mode budget.Mode, loader budget.OrgLoader) *budget.Admission {
	rate := pricing.UnitEntry{Provider: "openai", Model: "m", Unit: pricing.UnitPerImage, Rate: 0.002}
	rates := budget.ScopedRateSource{Base: budget.BaseRateSource{Units: g5UnitPricer{"openai\x00m": rate}}}
	adm := budget.NewAdmission(store, rates, g2DiscardLogger(), "replica-ad", mode, loader, budget.AdmissionConfig{})
	adm.SetClock(func() time.Time { return time.Unix(1000, 0) })
	return adm
}

func adGapShadowLoader(context.Context, string) (budget.OrgSettings, error) {
	return budget.OrgSettings{Mode: budget.ModeShadow}, nil
}

func adGapReservationRequest(org string) budget.Request {
	qty := 1.0
	return budget.Request{OrgID: org, Chain: []budget.ChainHop{{Provider: "openai", Model: "m"}},
		UnitKind: pricing.UnitPerImage, UnitQty: &qty}
}

func adGapReservationPlan(t *testing.T, gw *gateway, req budget.Request) (*httptest.ResponseRecorder, *reservationGate, bool) {
	t.Helper()
	rec := httptest.NewRecorder()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/images/generations", nil)
	require.NoError(t, err)
	gate, ok := gw.reservationPlan(rec, r, "images.generation", req)
	return rec, gate, ok
}

func adGapSessionRequiresMatchingCap(t *testing.T, text string) {
	t.Helper()
	gw := &gateway{}
	capUSD := 0.5
	ctx := withPrincipal(t.Context(), principal{SessionKeyID: text, SessionMaxCostUSD: &capUSD})
	model := resolver.ModelInfo{ModelName: "m", Provider: "openai"}
	rq := gw.reservationRequest(ctx, "org-a", "", "", text, model, []byte(`{"input":"sample"}`), nil, true)
	require.Equal(t, text, rq.SessionKeyID)
	rq = gw.reservationRequest(ctx, "org-a", "", "", "different-session", model, nil, nil, true)
	require.Empty(t, rq.SessionKeyID, "a cap on another session cannot authorize this scope")
}

func adGapOrgSettingsUnwired(t *testing.T, text string) {
	t.Helper()
	settings, err := reservationOrgLoader(nil)(t.Context(), text)
	require.NoError(t, err)
	require.Equal(t, budget.OrgSettings{Mode: budget.ModeOff}, settings)
}

// adGapWalletDB fakes the wallet's capacity row and records committed reserve deltas.
type adGapWalletDB struct {
	seedChatOffline
	balanceCents, durableReserved int64
	commits, rollbacks            int
}

// Begin starts a wallet grant transaction with its own pending delta.
func (d *adGapWalletDB) Begin(context.Context) (pgx.Tx, error) { return &adGapWalletTx{db: d}, nil }

// QueryRow supplies the advisory pre-check's read-only capacity row.
func (d *adGapWalletDB) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	if strings.Contains(query, "FROM org_credits") {
		return d.adGapWalletRow()
	}
	return scanRow{err: pgx.ErrNoRows}
}

func (d *adGapWalletDB) adGapWalletRow() pgx.Row {
	return scanRow{vals: []any{d.balanceCents, int64(0), nil, d.durableReserved}}
}

type adGapWalletTx struct {
	pgx.Tx
	db        *adGapWalletDB
	delta     int64
	committed bool
}

// Exec recognizes only the wallet grant's lock and reserve update.
func (tx *adGapWalletTx) Exec(_ context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	switch {
	case strings.Contains(query, "pg_advisory_xact_lock"):
		return pgconn.NewCommandTag("SELECT 1"), nil
	case strings.Contains(query, "UPDATE org_credits SET"):
		delta, ok := args[1].(int64)
		if !ok || delta < 0 || delta > tx.db.balanceCents*10_000-tx.db.durableReserved {
			return pgconn.NewCommandTag("UPDATE 0"), nil
		}
		tx.delta = delta
		return pgconn.NewCommandTag("UPDATE 1"), nil
	default:
		return pgconn.CommandTag{}, pgx.ErrNoRows
	}
}

// QueryRow supplies the locked capacity read and the allowance upsert result.
func (tx *adGapWalletTx) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	switch {
	case strings.Contains(query, "FROM org_credits") && strings.Contains(query, "FOR UPDATE"):
		return tx.db.adGapWalletRow()
	case strings.Contains(query, "INSERT INTO budget_allowances"):
		return scanRow{vals: []any{int64(42), tx.db.durableReserved + tx.delta}}
	default:
		return scanRow{err: pgx.ErrNoRows}
	}
}

// Commit publishes the new reserve only after the wallet and allowance writes.
func (tx *adGapWalletTx) Commit(context.Context) error {
	tx.committed = true
	tx.db.durableReserved += tx.delta
	tx.db.commits++
	return nil
}

// Rollback discards a refused grant without writing a durable reserve.
func (tx *adGapWalletTx) Rollback(context.Context) error {
	if tx.committed {
		return pgx.ErrTxClosed
	}
	tx.db.rollbacks++
	return nil
}
