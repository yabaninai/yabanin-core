//go:build integration

package cli

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/testdb"
)

// A mandatory check admitted by the real reservation controller and recorded by
// the real invocation store: the blocked chat request leaves exactly one settled
// service hop in PostgreSQL and no model admission.
func TestPackServiceChatPostgresAccounting(t *testing.T) {
	pool := testdb.Postgres(t)
	org := seedReservationsOrg(t, pool, "enforce", 100)
	c := newPackServiceChatBase(t, packServiceTestReply(`{"ok":1}`))
	c.gw.invocations = NewPGInvocationStore(pool)
	c.assign(t, org, "scan.check", "marker", "mandatory", "5s")
	c.gw.admission = budget.NewAdmission(budget.NewReservationStore(pool, nil),
		budget.ScopedRateSource{Base: budget.BaseRateSource{Units: c.prices}}, nil, uuid.NewString(),
		budget.ModeEnforce, reservationOrgLoader(pool), budget.DefaultAdmissionConfig())
	t.Cleanup(c.gw.admission.Stop)
	require.NoError(t, c.install(t, c.document(), nil))

	rec := packServiceChatPost(t, c.gw, org, packServiceChatBody)
	requirePackServiceCode(t, rec, http.StatusServiceUnavailable, "pack_service_invalid_reply")
	require.Equal(t, 0, c.model.totalCalls())
	require.EqualValues(t, 1, c.service.count.Load())

	var admitted, hops int
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM request_admissions WHERE org_id=$1`, org).Scan(&admitted))
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT count(*) FROM request_admissions a
		JOIN request_terminal_facts f USING (invocation_id, org_id, kind, client_request_id)
		WHERE a.org_id=$1 AND a.kind='chat' AND a.model_requested='test-check' AND f.event->>'endpoint'='pack_service'`, org).Scan(&hops))
	require.Equal(t, 1, admitted, "the chat request itself is never admitted")
	require.Equal(t, 1, hops)
	var outcome, costStatus string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT (f.event->>'pack_service')::jsonb->>'outcome', f.event->>'cost_status'
		FROM request_terminal_facts f WHERE f.org_id=$1 AND f.event->>'endpoint'='pack_service'`, org).Scan(&outcome, &costStatus))
	require.Equal(t, "degraded", outcome)
	require.Equal(t, "unknown_price", costStatus)
}
