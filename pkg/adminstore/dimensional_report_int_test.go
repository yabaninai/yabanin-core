package adminstore

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/reireirei/yabanin/pkg/testdb"
)

func reportComponent(t *testing.T, q DimensionalReportQuery, event, request, value string, boundary dimensions.Boundary) dimensions.Component {
	t.Helper()
	quantity, err := dimensions.ParseDecimal(value)
	require.NoError(t, err)
	return dimensions.Component{
		TenantID: q.TenantID, EventID: event, ComponentID: event, RequestID: request,
		Meter: q.Meter, Unit: q.Unit, Quantity: &quantity, EventTime: q.From, EffectiveTime: q.From,
		SourceKind: "telemetry", SourceRef: "node-pool", Method: "direct-observation", FactorVersion: "fixture-v1", Boundary: boundary,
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
	f := reportAccountingComponents(t, q)
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgA, f.initial))
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgA, f.replay))
	require.EqualValues(t, 6, dimensionalCount(t, ctx, pool, orgA, q.TenantID))
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgB, f.foreign))
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgA, f.coverage))
	assertReportCoveragePages(t, store, orgA, q)

	q.GroupKey, q.Pool = "req-missing", "foreign-only"
	got, err := store.QueryDimensionalReport(ctx, orgA, q)
	require.NoError(t, err)
	require.Len(t, got.Groups, 1)
	require.Equal(t, "req-missing", *got.Groups[0].Key)
	require.Nil(t, got.Groups[0].Quantity)
	require.Equal(t, dimensions.PrecisionUnknown, got.Groups[0].Coverage)
	require.Nil(t, got.Allocation.Total.Quantity)
	require.Nil(t, got.Allocation.Unallocated.Quantity)
	require.Equal(t, dimensions.PrecisionUnknown, got.Allocation.Unallocated.Coverage)
	require.Empty(t, got.Allocation.Shares)

	q.Pool = "node-pool"
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgA, f.mixed))
	_, err = store.QueryDimensionalReport(ctx, orgA, q)
	require.ErrorIs(t, err, ErrDimensionalReportConflict)

	// Day buckets, hand-computed: 10.5 Wh at 15:30:00.000000001 and 5.25 Wh at
	// 18:30 on the 21st sum to 15.75 Wh in the 2026-12-21 bucket, 7.5 Wh at
	// 06:00 on the 22nd lands in 2026-12-22, and the empty-cell fill keeps the
	// last day before the exclusive To as an explicit empty group.
	dayQ := reportFixtureQuery(DimensionalByDay)
	dayQ.Meter, dayQ.TenantID = "energy.day", orgA
	first := reportComponent(t, dayQ, "evt-day-a", "node", "10.5", dimensions.BoundaryMeasurement)
	second := reportComponent(t, dayQ, "evt-day-b", "node", "5.25", dimensions.BoundaryMeasurement)
	second.EventTime = dayQ.From.Add(3 * time.Hour)
	third := reportComponent(t, dayQ, "evt-day-c", "node", "7.5", dimensions.BoundaryMeasurement)
	third.EventTime = time.Date(2026, 12, 22, 6, 0, 0, 0, time.UTC)
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgA, []dimensions.Component{first, second, third}))
	dayGot, err := store.QueryDimensionalReport(ctx, orgA, dayQ)
	require.NoError(t, err)
	require.Equal(t, 3, dayGot.TotalGroups)
	require.Len(t, dayGot.Groups, 3)
	require.Equal(t, "2026-12-21", *dayGot.Groups[0].Key)
	require.Equal(t, "15.75", dayGot.Groups[0].Quantity.String())
	require.Equal(t, "2026-12-22", *dayGot.Groups[1].Key)
	require.Equal(t, "7.5", dayGot.Groups[1].Quantity.String())
	require.Equal(t, "2026-12-23", *dayGot.Groups[2].Key)
	require.Nil(t, dayGot.Groups[2].Quantity)
	require.Equal(t, dimensions.PrecisionUnknown, dayGot.Groups[2].Coverage)
}

type reportAccountingFixture struct {
	initial, replay, foreign, coverage, mixed []dimensions.Component
}

func reportAccountingComponents(t *testing.T, q DimensionalReportQuery) reportAccountingFixture {
	t.Helper()
	old := reportComponent(t, q, "evt-old", "node", "99", dimensions.BoundaryMeasurement)
	measurement, err := dimensions.BindCorrection(old, reportComponent(t, q, "evt-pool", "node", "10.25", dimensions.BoundaryMeasurement))
	require.NoError(t, err)
	shareA := reportComponent(t, q, "evt-a", "req-a", "3.10", dimensions.BoundaryAllocation)
	shareB := reportComponent(t, q, "evt-b", "req-b", "4.15", dimensions.BoundaryAllocation)
	atEnd := reportComponent(t, q, "evt-end", "node", "99", dimensions.BoundaryMeasurement)
	atEnd.EventTime = q.To
	before := reportComponent(t, q, "evt-before", "node", "99", dimensions.BoundaryMeasurement)
	before.EventTime = q.From.Add(-time.Nanosecond)
	foreign := reportComponent(t, q, "evt-pool", "node", "77", dimensions.BoundaryMeasurement)
	foreignOnly := foreign
	foreignOnly.SourceRef, foreignOnly.EventID = "foreign-only", "evt-foreign"
	otherTenant := foreign
	otherTenant.TenantID = "other-tenant"
	estimated := reportComponent(t, q, "evt-estimate", "req-estimate", "0.7", dimensions.BoundaryMeasurement)
	estimated.SourceRef, estimated.Precision = "outside-pool", dimensions.PrecisionEstimated
	boundsOnly := reportComponent(t, q, "evt-bounds", "req-bounds", "1", dimensions.BoundaryMeasurement)
	boundsOnly.SourceRef, boundsOnly.Precision = "outside-pool", dimensions.PrecisionEstimated
	boundsOnly.Bounds, boundsOnly.Quantity = &dimensions.Bounds{Lower: boundsOnly.Quantity, Upper: boundsOnly.Quantity}, nil
	wrongUnit := reportComponent(t, q, "evt-kwh", "req-kwh", "2", dimensions.BoundaryAllocation)
	wrongUnit.Unit = "kWh"
	return reportAccountingFixture{
		initial: []dimensions.Component{old, measurement, shareA, shareB, atEnd, before},
		replay:  []dimensions.Component{measurement, shareA}, foreign: []dimensions.Component{foreign, foreignOnly},
		coverage: []dimensions.Component{otherTenant, estimated, boundsOnly}, mixed: []dimensions.Component{wrongUnit},
	}
}

func assertReportCoveragePages(t *testing.T, store *Store, org string, q DimensionalReportQuery) {
	t.Helper()
	for i, want := range []struct {
		key, quantity string
		coverage      dimensions.Precision
	}{{"node", "10.25", dimensions.PrecisionExact}, {"req-bounds", "", dimensions.PrecisionUnknown}, {"req-estimate", "0.7", dimensions.PrecisionEstimated}} {
		q.PageSize, q.Page = 1, i+1
		got, err := store.QueryDimensionalReport(t.Context(), org, q)
		require.NoError(t, err)
		require.Equal(t, 3, got.TotalGroups)
		require.Len(t, got.Groups, 1)
		require.Equal(t, want.key, *got.Groups[0].Key)
		if want.quantity == "" {
			require.Nil(t, got.Groups[0].Quantity)
		} else {
			require.Equal(t, want.quantity, got.Groups[0].Quantity.String())
		}
		require.Equal(t, want.coverage, got.Groups[0].Coverage)
		assertReportAllocation(t, got.Allocation)
	}
}

func TestDimensionalReportAttributionPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore disposable database")
	}
	pool := openAdminTestPool(t)
	app := testdb.PostgresApp(t, "eu")
	store := New(app, slog.New(slog.DiscardHandler), nil)
	writer := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx := t.Context()
	org, foreign := dimensionalTestOrgs(t, context.WithoutCancel(ctx), pool)
	var regionRLS bool
	require.NoError(t, app.QueryRow(ctx, "SELECT row_security_active('request_logs')").Scan(&regionRLS))
	require.True(t, regionRLS)
	q := reportFixtureQuery(DimensionalByModel)
	q.TenantID = org
	seedReportAttribution(t, pool, writer, org, foreign, q)
	assertReportAttribution(t, store, org, q, map[string]string{"": "14", "served-model": "2", "partial-model": "16", "competing-model": "32"})
	q.Slice = DimensionalByProvider
	assertReportAttribution(t, store, org, q, map[string]string{"": "62", "recorded-provider": "2"})
	q.TenantID = "non-default"
	assertReportAttribution(t, store, org, q, map[string]string{"": "64"})
}

func assertReportAttribution(t *testing.T, store *Store, org string, q DimensionalReportQuery, want map[string]string) {
	t.Helper()
	got, err := store.QueryDimensionalReport(t.Context(), org, q)
	require.NoError(t, err)
	require.Equal(t, DimensionalVisibleHistoryCorrelation, got.AttributionBasis)
	require.Equal(t, len(want), got.TotalGroups)
	amounts := make(map[string]string)
	for _, g := range got.Groups {
		key := ""
		if g.Key != nil {
			key = *g.Key
		}
		amounts[key] = g.Quantity.String()
	}
	require.Equal(t, want, amounts)
}

func seedReportAttribution(t *testing.T, pool *pgxpool.Pool, writer *Store, org, foreign string, q DimensionalReportQuery) {
	t.Helper()
	require.NoError(t, writer.StoreDimensionalComponents(t.Context(), org, reportAttributionComponents(t, q)))
	for _, f := range []reportHistoryFixture{
		{org, "recorded", "served-model", "eu", "", true, []string{"recorded-provider"}},
		{org, "recorded", "shadow-model", "eu", "shadow", true, []string{"shadow-provider"}},
		{org, "recorded", "remote-reuse", "sg", "", true, []string{"remote-provider"}},
		{foreign, "foreign", "foreign-model", "eu", "", true, []string{"foreign-provider"}},
		{org, "duplicate", "first-model", "eu", "", true, []string{"first-provider"}},
		{org, "duplicate", "second-model", "eu", "", true, []string{"second-provider"}},
		{org, "remote", "remote-model", "sg", "", true, []string{"remote-provider"}},
		{org, "partial", "partial-model", "eu", "", false, []string{"partial-provider"}},
		{org, "competing", "competing-model", "eu", "", true, []string{"first-provider", "second-provider"}},
	} {
		seedReportRequest(t, pool, writer, f)
	}
}

func reportAttributionComponents(t *testing.T, q DimensionalReportQuery) []dimensions.Component {
	t.Helper()
	var components []dimensions.Component
	for _, row := range []struct{ request, value string }{
		{"recorded", "2"}, {"foreign", "2"}, {"duplicate", "4"}, {"remote", "8"}, {"partial", "16"}, {"competing", "32"},
	} {
		components = append(components, reportComponent(t, q, row.request, row.request, row.value, dimensions.BoundaryMeasurement))
	}
	q.TenantID = "non-default"
	return append(components, reportComponent(t, q, "non-default", "recorded", "64", dimensions.BoundaryMeasurement))
}

type reportHistoryFixture struct {
	org, request, model, region, abGroup string
	complete                             bool
	providers                            []string
}

func seedReportRequest(t *testing.T, pool *pgxpool.Pool, store *Store, f reportHistoryFixture) {
	t.Helper()
	ctx := t.Context()
	var inv string
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO request_admissions (invocation_id, org_id, kind)
VALUES (gen_random_uuid(), $1, 'chat') RETURNING invocation_id::text`, f.org).Scan(&inv))
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(ctx), `DELETE FROM request_admissions WHERE invocation_id = $1::uuid`, inv)
		require.NoError(t, err)
	})
	var row int64
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO request_logs
(org_id, invocation_id, request_id, model_requested, model_used, home_region, ab_group, status_code, duration_ms)
VALUES ($1::uuid, $2::uuid, $3, 'requested-model', $4, $5, $6, 503, 10) RETURNING id`, f.org, inv, f.request, f.model, f.region, f.abGroup).Scan(&row))
	t.Cleanup(func() {
		_, err := pool.Exec(context.WithoutCancel(ctx), `DELETE FROM request_logs WHERE id = $1`, row)
		require.NoError(t, err)
	})
	capture := AttemptCapture{Dispatched: len(f.providers), LifecycleComplete: f.complete}
	for i, provider := range f.providers {
		capture.Records = append(capture.Records, AttemptRecord{
			Ordinal: i + 1, Hop: 1, Pass: 1, CandidateID: "candidate", Provider: provider,
			ModelRequested: f.model, Outcome: "executed", Termination: "upstream_error", Status: new(503), EndMS: new(int64(20)),
		})
	}
	require.NoError(t, store.AppendRequestAttempts(ctx, f.org, inv, row, capture))
}
