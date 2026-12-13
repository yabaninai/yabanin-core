package handlers

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

const (
	maxDimensionalCSVBytes = 1 << 20
	maxDimensionalCSVRows  = 1000
)

var dimensionalCSVHeader = []string{
	"external_id", "request_id", "meter", "unit", "quantity", "source_kind", "source_ref",
	"method", "formula", "factor_version", "event_time", "effective_time",
	"boundary", "allocation_basis", "precision", "lifecycle",
}

type dimensionalCSVError struct {
	Code string
	Row  int
	Err  error
}

type dimensionalCSVRow struct {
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

func (e *dimensionalCSVError) Error() string {
	code := e.Code
	switch code {
	case "invalid_csv", "invalid_header", "too_large", "too_many_rows", "invalid_row", "conflict":
	default:
		code = "invalid_csv"
	}
	row := e.Row
	if row < 0 {
		row = 0
	}
	if row > maxDimensionalCSVRows+1 {
		row = maxDimensionalCSVRows + 1
	}
	return fmt.Sprintf("dimensional CSV %s at data row %d", code, row)
}

func (e *dimensionalCSVError) Unwrap() error { return e.Err }

func decodeDimensionalCSV(src io.Reader, tenantID string) ([]dimensionalCSVRow, error) {
	reader, err := dimensionalCSVReader(src)
	if err != nil {
		return nil, err
	}
	rows := make([]dimensionalCSVRow, 0)
	seen := make(map[string]int)
	for row := 1; ; row++ {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return rows, nil
		}
		if row > maxDimensionalCSVRows {
			return nil, &dimensionalCSVError{Code: "too_many_rows", Row: row, Err: fmt.Errorf("maximum is %d data rows", maxDimensionalCSVRows)}
		}
		if err != nil {
			return nil, &dimensionalCSVError{Code: "invalid_row", Row: row, Err: err}
		}
		if len(record) != len(dimensionalCSVHeader) {
			return nil, &dimensionalCSVError{Code: "invalid_row", Row: row, Err: fmt.Errorf("expected %d fields, got %d", len(dimensionalCSVHeader), len(record))}
		}
		decoded, err := dimensionalCSVRowFromRecord(record, tenantID)
		if err != nil {
			return nil, &dimensionalCSVError{Code: "invalid_row", Row: row, Err: err}
		}
		key := strings.Join([]string{decoded.Meter, decoded.SourceKind, decoded.SourceRef, decoded.ExternalID}, "\x00")
		if first, exists := seen[key]; exists {
			return nil, &dimensionalCSVError{Code: "conflict", Row: row, Err: fmt.Errorf("external ID duplicates data row %d for this meter and source", first)}
		}
		seen[key] = row
		rows = append(rows, decoded)
	}
}

func dimensionalCSVReader(src io.Reader) (*csv.Reader, error) {
	limited := io.LimitReader(src, maxDimensionalCSVBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, &dimensionalCSVError{Code: "invalid_csv", Err: fmt.Errorf("read input: %w", err)}
	}
	if len(raw) > maxDimensionalCSVBytes {
		return nil, &dimensionalCSVError{Code: "too_large", Err: fmt.Errorf("input exceeds %d bytes", maxDimensionalCSVBytes)}
	}
	reader := csv.NewReader(strings.NewReader(string(raw)))
	reader.FieldsPerRecord = -1
	header, err := reader.Read()
	if err != nil {
		return nil, &dimensionalCSVError{Code: "invalid_header", Err: fmt.Errorf("read header: %w", err)}
	}
	if !sameCSVRecord(header, dimensionalCSVHeader) {
		return nil, &dimensionalCSVError{Code: "invalid_header", Err: fmt.Errorf("header must exactly match %s", strings.Join(dimensionalCSVHeader, ","))}
	}
	return reader, nil
}

func sameCSVRecord(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func dimensionalCSVRowFromRecord(record []string, tenantID string) (dimensionalCSVRow, error) {
	externalID := record[0]
	quantity := (*dimensions.Decimal)(nil)
	if record[4] != "" {
		parsed, err := dimensions.ParseDecimal(record[4])
		if err != nil {
			return dimensionalCSVRow{}, fmt.Errorf("quantity: %w", err)
		}
		quantity = &parsed
	}
	eventTime, err := dimensionalCSVTime("event_time", record[10])
	if err != nil {
		return dimensionalCSVRow{}, err
	}
	effectiveTime, err := dimensionalCSVTime("effective_time", record[11])
	if err != nil {
		return dimensionalCSVRow{}, err
	}
	row := dimensionalCSVRow{
		ExternalID: externalID, RequestID: record[1], TenantID: tenantID, Meter: record[2], Unit: record[3], Quantity: quantity,
		SourceKind: record[5], SourceRef: record[6], Method: record[7], Formula: record[8], FactorVersion: record[9],
		EventTime: eventTime, EffectiveTime: effectiveTime, Boundary: dimensions.Boundary(record[12]),
		AllocationBasis: record[13], Precision: dimensions.Precision(record[14]), Lifecycle: dimensions.Lifecycle(record[15]),
	}
	if err := row.validate(); err != nil {
		return dimensionalCSVRow{}, err
	}
	return row, nil
}

func (row dimensionalCSVRow) validate() error {
	// This adapter exists only for validation; its legacy IDs never leave this method.
	component := dimensions.Component{
		ComponentID: row.ExternalID, EventID: "csv-validation-only",
		RequestID: row.RequestID, TenantID: row.TenantID, Meter: row.Meter, Unit: row.Unit, Quantity: row.Quantity,
		SourceKind: row.SourceKind, SourceRef: row.SourceRef, Method: row.Method, Formula: row.Formula,
		FactorVersion: row.FactorVersion, EventTime: row.EventTime, EffectiveTime: row.EffectiveTime,
		Boundary: row.Boundary, AllocationBasis: row.AllocationBasis, Precision: row.Precision, Lifecycle: row.Lifecycle,
	}
	if err := component.Validate(); err != nil {
		return err
	}
	return component.ValidateJSONInstants()
}

func dimensionalCSVTime(field, value string) (time.Time, error) {
	if err := dimensions.ValidateWireInstant(field, value); err != nil {
		return time.Time{}, err
	}
	instant, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s is not a valid RFC3339 timestamp", field)
	}
	return instant, nil
}
