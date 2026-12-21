//go:build integration

package cli

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

func TestPackServiceHopPostgresAccounting(t *testing.T) {
	pool := testdb.Postgres(t)
	org := seedReservationsOrg(t, pool, "enforce", 100)
	prices := packServicePriceFixture(t, pricing.UnitPerCharacter, 0.0025)
	rates := budget.ScopedRateSource{Base: budget.BaseRateSource{Units: prices}}
	admission := budget.NewAdmission(budget.NewReservationStore(pool, nil), rates, nil, uuid.NewString(), budget.ModeEnforce, reservationOrgLoader(pool), budget.DefaultAdmissionConfig())
	gw := &gateway{gatewayCore: gatewayCore{log: slog.Default(), invocations: NewPGInvocationStore(pool)}}
	b, decl, sealed, _ := packServiceBudgetFixture(t, "é X7")
	b.OrgID, b.Price = org, config.PackServicePricePin{Provider: "pack-service", Model: "test-check", SHA256: prices.Provenance().SHA256}
	for _, tc := range []struct {
		name                    string
		out                     packServiceOutcome
		event, costStatus, cost string
		outcome                 string
	}{
		{"validated", packServiceOutcome{state: packServiceSucceeded, reply: []byte(`{"revision":"v1","findings":[]}`), match: packServiceMatchNone}, "request.completed", "priced", "0.01", "checked/no-match"},
		{"timeout", packServiceOutcome{state: packServiceAttemptFailed, err: context.DeadlineExceeded}, "request.failed", "unknown_price", "0", "degraded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := newInvocationIdentity(org, uuid.NewString(), "", "", "", "parent-model")
			ctx := withInvocationIdentity(t.Context(), parent)
			plan, err := planPackServiceHop(packServiceTestContext(t, ctx), admission, prices, b, decl, sealed, budget.Request{OrgID: org})
			require.NoError(t, err)
			hop, _, err := gw.beginPackServiceHop(ctx, plan, func(ctx context.Context, _ *packServiceDispatch) packServiceOutcome {
				var id string
				require.NoError(t, pool.QueryRow(ctx, `SELECT invocation_id::text FROM request_admissions
					WHERE org_id=$1 AND client_request_id=$2 AND kind='chat' AND state='admitted'`, org, parent.clientRequestID).Scan(&id))
				require.NotEqual(t, parent.ID(), id)
				return tc.out
			})
			require.NoError(t, err)
			for range 2 {
				require.NoError(t, hop.finishPackServiceHop(ctx))
			}
			var count int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM request_admissions a
				JOIN request_terminal_facts f USING (invocation_id, org_id, kind, client_request_id)
				WHERE a.org_id=$1 AND a.client_request_id=$2 AND f.event->>'endpoint'='pack_service'
				AND f.event->>'event_type'=$3 AND f.event->>'cost_status'=$4 AND f.event->>'estimated_cost_usd'=$5
				AND (f.event->>'pack_service')::jsonb->>'outcome'=$6 AND (f.event->>'pack_service')::jsonb->>'cost_status'=$4
				AND (f.event->>'reservations')::jsonb->0->>'bound_micro_usd'='10000'`, org, parent.clientRequestID, tc.event, tc.costStatus, tc.cost, tc.outcome).Scan(&count))
			require.Equal(t, 1, count)
		})
	}
}
