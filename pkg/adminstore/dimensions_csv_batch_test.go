package adminstore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

func TestStoreDimensionalCSVBatchRejectsBoundsAndTenantBeforeTransaction(t *testing.T) {
	opened := false
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		opened = true
		return &policyTxDouble{}, nil
	}}, newTestLogger(), nil)
	valid := dimensionalCSVBatchRow("external-1")
	for _, tc := range []struct {
		name string
		rows []DimensionalCSVRow
		code string
		row  int
	}{
		{name: "empty", code: "empty_input", row: 1},
		{name: "oversized", rows: make([]DimensionalCSVRow, maxDimensionalCSVBatchRows+1), code: "too_many_rows", row: maxDimensionalCSVBatchRows + 1},
		{name: "wrong tenant", rows: []DimensionalCSVRow{{ExternalID: valid.ExternalID, RequestID: valid.RequestID,
			TenantID: "foreign", Meter: valid.Meter, Unit: valid.Unit, Quantity: valid.Quantity,
			SourceKind: valid.SourceKind, SourceRef: valid.SourceRef, Method: valid.Method,
			FactorVersion: valid.FactorVersion, EventTime: valid.EventTime, EffectiveTime: valid.EffectiveTime,
			Boundary: valid.Boundary, Precision: valid.Precision, Lifecycle: valid.Lifecycle}}, code: "invalid_row", row: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened = false
			err := store.StoreDimensionalCSVBatch(context.Background(), "550e8400-e29b-41d4-a716-446655440000", "tenant-a", tc.rows)
			var batchErr *DimensionalCSVBatchError
			require.ErrorAs(t, err, &batchErr)
			require.Equal(t, tc.code, batchErr.Code)
			require.Equal(t, tc.row, batchErr.Row)
			require.NotContains(t, batchErr.Error(), "foreign")
			require.False(t, opened)
		})
	}
}

func TestDimensionalCSVBatchDiagnosticDoesNotExposeDatabaseFailure(t *testing.T) {
	dbErr := errors.New("constraint detail containing private row values")
	err := &DimensionalCSVBatchError{Row: 4, Code: "store_failed", err: dbErr}
	require.Equal(t, "dimensional CSV store_failed at data row 4", err.Error())
	require.ErrorIs(t, err, dbErr)
	require.NotContains(t, err.Error(), dbErr.Error())
}

func TestStoreDimensionalCSVBatchIndexesAndPreservesLateDatabaseError(t *testing.T) {
	dbErr := errors.New("database unavailable")
	insertCalls := 0
	tx := &policyTxDouble{
		queryRowFn: func(context.Context, string, ...interface{}) pgx.Row {
			return &mockPGXRow{data: [][]interface{}{{1, "USD", "usage", "source", dimensions.BoundaryMeasurement}}}
		},
		execFn: func(_ context.Context, query string, _ ...interface{}) (pgconn.CommandTag, error) {
			if !strings.Contains(query, "INSERT INTO public.dimensional_components") {
				return pgconn.NewCommandTag("SELECT 1"), nil
			}
			insertCalls++
			if insertCalls == 2 {
				return pgconn.CommandTag{}, dbErr
			}
			return pgconn.NewCommandTag("INSERT 0 1"), nil
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return tx, nil
	}}, newTestLogger(), nil)
	rows := []DimensionalCSVRow{dimensionalCSVBatchRow("first"), dimensionalCSVBatchRow("second")}
	err := store.StoreDimensionalCSVBatch(context.Background(), "550e8400-e29b-41d4-a716-446655440000", "tenant-a", rows)

	var batchErr *DimensionalCSVBatchError
	require.ErrorAs(t, err, &batchErr)
	require.Equal(t, 2, batchErr.Row)
	require.Equal(t, "store_failed", batchErr.Code)
	require.ErrorIs(t, err, dbErr)
	var conflict *DimensionalCSVIdentityConflictError
	require.NotErrorAs(t, err, &conflict)
	require.Equal(t, 2, insertCalls)
	require.True(t, tx.rolledBack)
	require.False(t, tx.committed)
}

func TestDimensionalCSVComponentKeepsInternalIdentitySeparate(t *testing.T) {
	row := dimensionalCSVBatchRow("csv-external-id")
	component := dimensionalCSVComponent(row)
	require.NotEqual(t, row.ExternalID, component.ComponentID)
	require.NotEqual(t, row.ExternalID, component.EventID)
	require.NotEqual(t, component.ComponentID, component.EventID)
	row.Lifecycle = dimensions.LifecycleCorrected
	require.Error(t, validateDimensionalCSVBatchRow(row, row.TenantID), "the CSV shape has no predecessor and cannot invent lineage")
}

func dimensionalCSVBatchRow(externalID string) DimensionalCSVRow {
	quantity, _ := dimensions.ParseDecimal("0.02")
	now := time.Date(2026, 11, 24, 10, 15, 30, 123456789, time.UTC)
	return DimensionalCSVRow{
		ExternalID: externalID, RequestID: "request-" + externalID, TenantID: "tenant-a",
		Meter: "usage.cost", Unit: "USD", Quantity: &quantity,
		SourceKind: "gateway", SourceRef: "resp-body", Method: "provider-report",
		FactorVersion: "tariff-2026-11", EventTime: now, EffectiveTime: now,
		Boundary: dimensions.BoundaryMeasurement, Precision: dimensions.PrecisionExact,
		Lifecycle: dimensions.LifecycleProvisional,
	}
}
