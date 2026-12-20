package adminstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

const maxDimensionalCSVBatchRows = 1000

// DimensionalCSVRow is one validated CSV record. TenantID must be the
// authenticated tenant selected by the caller, not a CSV-controlled scope.
type DimensionalCSVRow struct {
	ExternalID      string
	RequestID       string
	TenantID        string
	Meter           string
	Unit            string
	Quantity        *dimensions.Decimal
	SourceKind      string
	SourceRef       string
	Method          string
	Formula         string
	FactorVersion   string
	EventTime       time.Time
	EffectiveTime   time.Time
	Boundary        dimensions.Boundary
	AllocationBasis string
	Precision       dimensions.Precision
	Lifecycle       dimensions.Lifecycle
}

// DimensionalCSVBatchError exposes only the one-based data row and stable
// diagnostic code; internal storage failures remain available for operators.
type DimensionalCSVBatchError struct {
	Row  int
	Code string
	err  error
}

func (e *DimensionalCSVBatchError) Error() string {
	return fmt.Sprintf("dimensional CSV %s at data row %d", e.Code, e.Row)
}

func (e *DimensionalCSVBatchError) Unwrap() error { return e.err }

// StoreDimensionalCSVBatch stores one tenant's CSV rows atomically. CSV
// identity is enforced by the dedicated external-ID index, never JSON replay.
func (s *Store) StoreDimensionalCSVBatch(ctx context.Context, orgID, tenantID string, rows []DimensionalCSVRow) error {
	org, err := CanonicalOrgID(orgID)
	if err != nil {
		return err
	}
	if err := validateDimensionalCSVBatch(rows, tenantID); err != nil {
		return err
	}
	err = s.withPolicyTx(ctx, org, func(tx auditTx) error {
		return storeDimensionalCSVBatchRows(ctx, tx, org, rows)
	})
	if err == nil {
		return nil
	}
	var batchErr *DimensionalCSVBatchError
	if errors.As(err, &batchErr) {
		return err
	}
	return &DimensionalCSVBatchError{Row: 1, Code: "store_failed", err: err}
}

func validateDimensionalCSVBatch(rows []DimensionalCSVRow, tenantID string) error {
	if tenantID == "" {
		return errors.New("tenant id is required")
	}
	if len(rows) == 0 {
		return &DimensionalCSVBatchError{Row: 1, Code: "empty_input"}
	}
	if len(rows) > maxDimensionalCSVBatchRows {
		return &DimensionalCSVBatchError{Row: maxDimensionalCSVBatchRows + 1, Code: "too_many_rows"}
	}
	for i, row := range rows {
		if err := validateDimensionalCSVBatchRow(row, tenantID); err != nil {
			return &DimensionalCSVBatchError{Row: i + 1, Code: "invalid_row", err: err}
		}
	}
	return nil
}

func storeDimensionalCSVBatchRows(ctx context.Context, tx auditTx, org string, rows []DimensionalCSVRow) error {
	units := make(map[string]string)
	for i, row := range rows {
		if err := storeDimensionalCSVBatchRow(ctx, tx, org, row, units); err != nil {
			return &DimensionalCSVBatchError{Row: i + 1, Code: dimensionalCSVBatchErrorCode(err), err: err}
		}
	}
	return nil
}

func storeDimensionalCSVBatchRow(ctx context.Context, tx auditTx, org string, row DimensionalCSVRow, units map[string]string) error {
	component := dimensionalCSVComponent(row)
	if err := requireRegisteredMeterUnit(ctx, tx, org, component, units); err != nil {
		return err
	}
	return insertCSVDimensionalComponent(ctx, tx, org, component, row.ExternalID)
}

func dimensionalCSVBatchErrorCode(err error) string {
	var conflict *DimensionalCSVIdentityConflictError
	if errors.As(err, &conflict) {
		return "conflict"
	}
	var unitErr *DimensionalMeterUnitError
	if errors.As(err, &unitErr) {
		return "invalid_row"
	}
	return "store_failed"
}

func validateDimensionalCSVBatchRow(row DimensionalCSVRow, tenantID string) error {
	if row.TenantID != tenantID {
		return errors.New("row tenant does not match authenticated tenant")
	}
	if err := dimensions.ValidateIdentifier("csv_external_id", row.ExternalID); err != nil {
		return err
	}
	if row.Lifecycle == dimensions.LifecycleCorrected {
		return errors.New("CSV rows cannot declare correction lineage without a predecessor")
	}
	component := dimensionalCSVComponent(row)
	if err := component.Validate(); err != nil {
		return err
	}
	if err := refuseMethodProvenance(component); err != nil {
		return err
	}
	return component.ValidateJSONInstants()
}

func dimensionalCSVComponent(row DimensionalCSVRow) dimensions.Component {
	return dimensions.Component{
		ComponentID: uuid.NewString(), EventID: uuid.NewString(),
		RequestID: row.RequestID, TenantID: row.TenantID, Meter: row.Meter, Unit: row.Unit,
		Quantity: row.Quantity, SourceKind: row.SourceKind, SourceRef: row.SourceRef,
		Method: row.Method, Formula: row.Formula, FactorVersion: row.FactorVersion,
		EventTime: row.EventTime, EffectiveTime: row.EffectiveTime, Boundary: row.Boundary,
		AllocationBasis: row.AllocationBasis, Precision: row.Precision, Lifecycle: row.Lifecycle,
	}
}
