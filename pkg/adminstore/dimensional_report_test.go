package adminstore

import (
	"encoding/json"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

func TestDimensionalReportPostgresFixtureComponentsValidate(t *testing.T) {
	q := reportFixtureQuery(DimensionalByRequest)
	f := reportAccountingComponents(t, q)
	for _, c := range slices.Concat(f.initial, f.replay, f.foreign, f.coverage, f.mixed, reportAttributionComponents(t, q), reportPlanComponentShapes(t, q)) {
		require.NoError(t, c.Validate(), "fixture %s/%s", c.TenantID, c.EventID)
		require.NoError(t, refuseMethodProvenance(c))
	}
	require.Equal(t, []string{q.Meter}, f.initial[1].CoverageMeters)
	require.Equal(t, f.initial[0].ComponentID, f.initial[1].CorrectsComponentID)
}

func reportFixtureQuery(slice DimensionalSlice) DimensionalReportQuery {
	return DimensionalReportQuery{
		TenantID: "report-tenant", Meter: "energy.grid", Unit: "Wh", Slice: slice,
		From: time.Date(2026, 12, 21, 15, 30, 0, 1, time.UTC),
		To:   time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), Page: 1, PageSize: 50,
	}
}

func reportObservation(request, value string, boundary dimensions.Boundary) dimensionalReportObservation {
	return dimensionalReportObservation{request: request, group: request, unit: "Wh",
		source: "node-pool", boundary: boundary, precision: dimensions.PrecisionExact, quantity: &value}
}

func TestDimensionalReportCoverage(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []dimensionalReportObservation
		want string
	}{
		{"empty", nil, `{"quantity":null,"unit":"Wh","coverage":"unknown"}`},
		{"bounds only", []dimensionalReportObservation{{precision: dimensions.PrecisionEstimated}}, `{"quantity":null,"unit":"Wh","coverage":"unknown"}`},
		{"explicit zero", []dimensionalReportObservation{reportObservation("r", "0", dimensions.BoundaryMeasurement)}, `{"quantity":"0","unit":"Wh","coverage":"exact"}`},
		{"partial", []dimensionalReportObservation{{}, reportObservation("r", "2.15", dimensions.BoundaryMeasurement)}, `{"quantity":"2.15","unit":"Wh","coverage":"estimated"}`},
		{"estimated", []dimensionalReportObservation{{precision: dimensions.PrecisionEstimated, quantity: new("1.5")}}, `{"quantity":"1.5","unit":"Wh","coverage":"estimated"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sum dimensionalReportSum
			for _, row := range tc.rows {
				require.NoError(t, sum.add(row))
			}
			amount, err := sum.amount("Wh")
			require.NoError(t, err)
			wire, err := json.Marshal(amount)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(wire))
		})
	}
}

func TestDimensionalReportAllocationAndPagination(t *testing.T) {
	q := reportFixtureQuery(DimensionalByRequest)
	q.Pool, q.PageSize, q.Page = "node-pool", 1, 2
	a := newDimensionalReportAccumulator(q)
	require.NoError(t, a.add(reportObservation("node", "10.25", dimensions.BoundaryMeasurement)))
	require.NoError(t, a.add(reportObservation("req-a", "3.10", dimensions.BoundaryAllocation)))
	require.NoError(t, a.add(reportObservation("req-b", "4.15", dimensions.BoundaryAllocation)))
	var got DimensionalReport
	require.NoError(t, a.finish(&got))
	require.Empty(t, got.Groups)
	require.Equal(t, 1, got.TotalGroups)
	assertReportAllocation(t, got.Allocation)
}

func assertReportAllocation(t *testing.T, pool *DimensionalReportPool) {
	t.Helper()
	wire, err := json.Marshal(pool)
	require.NoError(t, err)
	require.JSONEq(t, `{
  "total":{"quantity":"10.25","unit":"Wh","coverage":"exact"},
  "shares":[{"key":"req-a","quantity":"3.1","unit":"Wh","coverage":"exact"},
            {"key":"req-b","quantity":"4.15","unit":"Wh","coverage":"exact"}],
  "unallocated":{"quantity":"3","unit":"Wh","coverage":"exact"}
}`, string(wire))
}

// The window carrier must refuse instants outside the int64 second range the
// window index can address, and must bind exactly at both boundaries.
func TestDimensionalReportWindowSecondsBounds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		instant time.Time
		wantErr string
		wantSec int64
	}{
		{"at the floor", dimensionalSecondFloor, "", math.MinInt64},
		{"one second below the floor", dimensionalSecondFloor.Add(-time.Second), "below the int64 window-second floor", 0},
		{"at the ceiling", dimensionalSecondCeiling, "", math.MaxInt64 - 62135596800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sec, err := dimensionalWindowSeconds(tc.instant)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantSec, sec)
		})
	}
}

// The bound builder must keep the exact argument order the report SQL reads
// and the exact carrier types the leakproof int8/int4 operators bind against,
// including both ends of the int32 nanosecond fraction.
func TestDimensionalReportArgsOrderAndTypes(t *testing.T) {
	org := "018f6f2a-1c17-7000-8000-000000000042"
	for _, tc := range []struct {
		name      string
		from      time.Time
		to        time.Time
		fromNanos int32
		toNanos   int32
	}{
		{"fraction nanos at zero", time.Unix(1797867000, 0).UTC(), time.Unix(1797867002, 0).UTC(), 0, 0},
		{"fraction nanos at 999999999", time.Unix(1797866999, 999999999).UTC(), time.Unix(1797867001, 999999999).UTC(), 999999999, 999999999},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := reportFixtureQuery(DimensionalByModel)
			q.Pool, q.From, q.To = "node-pool", tc.from, tc.to
			args, err := dimensionalReportArgs(org, q)
			require.NoError(t, err)
			require.Equal(t, []any{
				org, q.TenantID, q.Meter, q.Unit,
				tc.from.Unix(), tc.fromNanos, tc.to.Unix(), tc.toNanos,
				q.Pool, string(q.Slice), maxDimensionalReportRows + 1, maxDimensionalLineage,
			}, args)
		})
	}
}

func TestDimensionalReportAllocationRefusals(t *testing.T) {
	q := reportFixtureQuery(DimensionalByRequest)
	q.Pool = "node-pool"
	a := newDimensionalReportAccumulator(q)
	require.NoError(t, a.add(reportObservation("node", "10.25", dimensions.BoundaryMeasurement)))
	require.ErrorIs(t, a.add(reportObservation("other", "10.25", dimensions.BoundaryMeasurement)), ErrDimensionalReportConflict)
	wrongUnit := reportObservation("req-a", "1", dimensions.BoundaryAllocation)
	wrongUnit.unit = "kWh"
	require.ErrorIs(t, a.add(wrongUnit), ErrDimensionalReportConflict)
	require.NoError(t, a.add(reportObservation("req-a", "10.26", dimensions.BoundaryAllocation)))
	require.ErrorIs(t, a.finish(&DimensionalReport{}), ErrDimensionalReportConflict)
}

func TestDimensionalReportUnknownShare(t *testing.T) {
	q := reportFixtureQuery(DimensionalByMeter)
	q.Pool = "node-pool"
	a := newDimensionalReportAccumulator(q)
	require.NoError(t, a.add(reportObservation("node", "10.25", dimensions.BoundaryMeasurement)))
	share := reportObservation("req-a", "0", dimensions.BoundaryAllocation)
	share.quantity, share.precision = nil, dimensions.PrecisionUnknown
	require.NoError(t, a.add(share))
	var got DimensionalReport
	require.NoError(t, a.finish(&got))
	require.Nil(t, got.Allocation.Unallocated.Quantity)
	require.Equal(t, dimensions.PrecisionUnknown, got.Allocation.Unallocated.Coverage)
}

func TestDimensionalReportDecimalLimitIsAppliedAfterSum(t *testing.T) {
	var sum dimensionalReportSum
	for _, value := range []string{"99999999999999999999999999999999999999", "0.1", "0.9"} {
		require.NoError(t, sum.add(reportObservation("r", value, dimensions.BoundaryMeasurement)))
	}
	_, err := sum.amount("Wh")
	require.ErrorIs(t, err, ErrDimensionalReportConflict)

	sum = dimensionalReportSum{}
	for _, value := range []string{"99999999999999999999999999999999999998", "0.1", "0.9"} {
		require.NoError(t, sum.add(reportObservation("r", value, dimensions.BoundaryMeasurement)))
	}
	got, err := sum.amount("Wh")
	require.NoError(t, err)
	require.Equal(t, "99999999999999999999999999999999999999", got.Quantity.String())
}

func TestDimensionalReportOverflowRefusesEveryPage(t *testing.T) {
	for _, page := range []int{1, 2} {
		q := reportFixtureQuery(DimensionalByRequest)
		q.Page, q.PageSize = page, 1
		a := newDimensionalReportAccumulator(q)
		require.NoError(t, a.add(reportObservation("a-valid", "1", dimensions.BoundaryMeasurement)))
		require.NoError(t, a.add(reportObservation("b-overflow", "99999999999999999999999999999999999999", dimensions.BoundaryMeasurement)))
		require.NoError(t, a.add(reportObservation("b-overflow", "1", dimensions.BoundaryMeasurement)))
		var result DimensionalReport
		err := a.finish(&result)
		require.EqualError(t, err, "dimensional report cannot reconcile selected observations: report amount exceeds the decimal precision limit", "page %d", page)
		require.ErrorIs(t, err, ErrDimensionalReportConflict)
		require.Empty(t, result.Groups)
	}
}

func TestDimensionalReportConservesAt18Places(t *testing.T) {
	q := reportFixtureQuery(DimensionalByMeter)
	q.Pool = "node-pool"
	a := newDimensionalReportAccumulator(q)
	require.NoError(t, a.add(reportObservation("meter", "0.300000000000000001", dimensions.BoundaryMeasurement)))
	require.NoError(t, a.add(reportObservation("req-a", "0.1", dimensions.BoundaryAllocation)))
	require.NoError(t, a.add(reportObservation("req-b", "0.2", dimensions.BoundaryAllocation)))
	var result DimensionalReport
	require.NoError(t, a.finish(&result))
	require.Equal(t, "0.000000000000000001", result.Allocation.Unallocated.Quantity.String())
}

func TestDimensionalReportMissingCells(t *testing.T) {
	q := reportFixtureQuery(DimensionalByDay)
	var report DimensionalReport
	require.NoError(t, newDimensionalReportAccumulator(q).finish(&report))
	require.Len(t, report.Groups, 3)
	for i, key := range []string{"2026-12-21", "2026-12-22", "2026-12-23"} {
		require.Equal(t, key, *report.Groups[i].Key)
		require.Nil(t, report.Groups[i].Quantity)
		require.Equal(t, dimensions.PrecisionUnknown, report.Groups[i].Coverage)
	}
	q.Slice, q.GroupKey = DimensionalByRequest, "absent"
	require.NoError(t, newDimensionalReportAccumulator(q).finish(&report))
	require.Len(t, report.Groups, 1)
	require.Equal(t, "absent", *report.Groups[0].Key)
	require.Nil(t, report.Groups[0].Quantity)
}

func TestDimensionalReportRejectsUnboundedScope(t *testing.T) {
	for _, slice := range []DimensionalSlice{DimensionalByDay, DimensionalByMeter, DimensionalByModel, DimensionalByProvider, DimensionalByRequest} {
		require.NoError(t, reportFixtureQuery(slice).Validate())
	}
	q := reportFixtureQuery(DimensionalByDay)
	q.To = q.From.Add(31*24*time.Hour + time.Nanosecond)
	require.Error(t, q.Validate())
	q = reportFixtureQuery(DimensionalByMeter)
	q.Unit = "Wh,kWh"
	require.Error(t, q.Validate())
	q = reportFixtureQuery("month")
	require.Error(t, q.Validate())
}
