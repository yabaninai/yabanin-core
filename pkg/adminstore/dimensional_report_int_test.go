package adminstore

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

func reportComponent(t *testing.T, q DimensionalReportQuery, event, request, value string, boundary dimensions.Boundary) dimensions.Component {
	t.Helper()
	quantity, err := dimensions.ParseDecimal(value)
	require.NoError(t, err)
	return dimensions.Component{
		TenantID: q.TenantID, EventID: event, ComponentID: event, RequestID: request,
		Meter: q.Meter, Unit: q.Unit, Quantity: &quantity, EventTime: q.From, EffectiveTime: q.From,
		SourceKind: "telemetry", SourceRef: "node-pool", Method: "direct-observation", Boundary: boundary,
		Precision: dimensions.PrecisionExact, Lifecycle: dimensions.LifecycleFinal,
	}
}

func TestDimensionalReportPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore disposable database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx := t.Context()
	orgA, orgB := dimensionalTestOrgs(t, context.WithoutCancel(ctx), pool)
	q := reportFixtureQuery(DimensionalByRequest)
	q.Pool = "node-pool"
	measurement := reportComponent(t, q, "evt-pool", "node", "10.25", dimensions.BoundaryMeasurement)
	shareA := reportComponent(t, q, "evt-a", "req-a", "3.10", dimensions.BoundaryAllocation)
	shareB := reportComponent(t, q, "evt-b", "req-b", "4.15", dimensions.BoundaryAllocation)
	atEnd := reportComponent(t, q, "evt-end", "node", "99", dimensions.BoundaryMeasurement)
	atEnd.EventTime = q.To
	before := reportComponent(t, q, "evt-before", "node", "99", dimensions.BoundaryMeasurement)
	before.EventTime = q.From.Add(-time.Nanosecond)
	// Replay contributes nothing; an old amount is superseded by the bound correction.
	old := reportComponent(t, q, "evt-old", "node", "99", dimensions.BoundaryMeasurement)
	measurement.Lifecycle, measurement.CorrectsComponentID = dimensions.LifecycleCorrected, old.ComponentID
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgA, []dimensions.Component{old, measurement, shareA, shareB, atEnd, before}))
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgA, []dimensions.Component{measurement, shareA}))
	require.EqualValues(t, 6, dimensionalCount(t, ctx, pool, orgA, q.TenantID))
	foreign := reportComponent(t, q, "evt-pool", "node", "77", dimensions.BoundaryMeasurement)
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgB, []dimensions.Component{foreign}))
	otherTenant := foreign
	otherTenant.TenantID = "other-tenant"
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgA, []dimensions.Component{otherTenant}))

	got, err := store.QueryDimensionalReport(ctx, orgA, q)
	require.NoError(t, err)
	require.Len(t, got.Groups, 1)
	require.Equal(t, "node", *got.Groups[0].Key)
	require.Equal(t, "10.25", got.Groups[0].Quantity.String())
	assertReportAllocation(t, got.Allocation)

	q.GroupKey, q.Pool = "req-missing", "foreign-only"
	foreign.SourceRef, foreign.EventID = q.Pool, "evt-foreign"
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgB, []dimensions.Component{foreign}))
	got, err = store.QueryDimensionalReport(ctx, orgA, q)
	require.NoError(t, err)
	require.Len(t, got.Groups, 1)
	require.Equal(t, "req-missing", *got.Groups[0].Key)
	require.Nil(t, got.Groups[0].Quantity)
	require.Equal(t, dimensions.PrecisionUnknown, got.Groups[0].Coverage)
	require.Nil(t, got.Allocation.Total.Quantity)
	require.Empty(t, got.Allocation.Shares)

	q.Pool = "node-pool"
	wrongUnit := reportComponent(t, q, "evt-kwh", "req-kwh", "2", dimensions.BoundaryAllocation)
	wrongUnit.Unit = "kWh"
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgA, []dimensions.Component{wrongUnit}))
	_, err = store.QueryDimensionalReport(ctx, orgA, q)
	require.ErrorIs(t, err, ErrDimensionalReportConflict)
}

func TestDimensionalReportAttributionPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore disposable database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx := t.Context()
	org, foreign := dimensionalTestOrgs(t, context.WithoutCancel(ctx), pool)
	q := reportFixtureQuery(DimensionalByModel)
	q.TenantID = org
	q.PageSize = 1
	a := reportComponent(t, q, "evt-model", "req-recorded", "2.5", dimensions.BoundaryMeasurement)
	b := reportComponent(t, q, "evt-missing", "req-foreign", "1", dimensions.BoundaryMeasurement)
	require.NoError(t, store.StoreDimensionalComponents(ctx, org, []dimensions.Component{a, b}))
	seedReportRequest(t, pool, store, org, a.RequestID, "served-model", "recorded-provider")
	seedReportRequest(t, pool, store, foreign, b.RequestID, "foreign-model", "foreign-provider")

	for _, tc := range []struct {
		slice DimensionalSlice
		key   string
	}{{DimensionalByModel, "served-model"}, {DimensionalByProvider, "recorded-provider"}} {
		t.Run(string(tc.slice), func(t *testing.T) {
			q.Slice, q.Page = tc.slice, 1
			got, err := store.QueryDimensionalReport(ctx, org, q)
			require.NoError(t, err)
			require.Equal(t, 2, got.TotalGroups)
			require.Len(t, got.Groups, 1)
			require.Nil(t, got.Groups[0].Key)
			require.Equal(t, "1", got.Groups[0].Quantity.String())
			q.Page = 2
			got, err = store.QueryDimensionalReport(ctx, org, q)
			require.NoError(t, err)
			require.Len(t, got.Groups, 1)
			require.Equal(t, tc.key, *got.Groups[0].Key)
			require.Equal(t, "2.5", got.Groups[0].Quantity.String())
		})
	}
}

func seedReportRequest(t *testing.T, pool *pgxpool.Pool, store *Store, org, request, model, provider string) {
	t.Helper()
	ctx := t.Context()
	var inv string
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO request_admissions (invocation_id, org_id, kind)
VALUES (gen_random_uuid(), $1, 'chat') RETURNING invocation_id::text`, org).Scan(&inv))
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(ctx), `DELETE FROM request_admissions WHERE invocation_id = $1::uuid`, inv)
		require.NoError(t, err)
	})
	var row int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO request_logs
(org_id, invocation_id, request_id, model_requested, model_used, home_region, status_code, duration_ms)
VALUES ($1::uuid, $2::uuid, $3, 'requested-model', $4, 'eu', 200, 10) RETURNING id`, org, inv, request, model).Scan(&row))
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(ctx), `DELETE FROM request_logs WHERE id = $1`, row)
		require.NoError(t, err)
	})
	require.NoError(t, store.AppendRequestAttempts(ctx, org, inv, row, AttemptCapture{
		Dispatched: 1, LifecycleComplete: true, Records: []AttemptRecord{{
			Ordinal: 1, Hop: 1, Pass: 1, CandidateID: "candidate", Provider: provider,
			ModelRequested: model, Outcome: "executed", Termination: "completed", EndMS: new(int64(20)),
		}},
	}))
}
