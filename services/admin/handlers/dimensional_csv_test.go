package handlers

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

const dimensionalCSVTestHeader = "external_id,request_id,meter,unit,quantity,source_kind,source_ref,method,formula,factor_version,event_time,effective_time,boundary,allocation_basis,precision,lifecycle\n"

func dimensionalCSVTestRow(id, meter, source, quantity string) string {
	return strings.Join([]string{id, "request-1", meter, "Wh", quantity, source, "source-ref", "method-v1", "", "factor-v1",
		"2026-12-07T10:11:12.123456789+02:30", "2026-12-07T07:41:12.123456789Z", "measurement", "", "exact", "provisional"}, ",") + "\n"
}

func TestDecodeDimensionalCSVMapsExactIngestValues(t *testing.T) {
	input := dimensionalCSVTestHeader + dimensionalCSVTestRow("obs-1", "energy", "telemetry", "0.0200")
	got, err := decodeDimensionalCSV(strings.NewReader(input), "tenant-test")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("decoded %d rows, want 1", len(got))
	}
	row := got[0]
	if row.ExternalID != "obs-1" || row.TenantID != "tenant-test" {
		t.Fatalf("external identity/scope mapping = (%q, %q)", row.ExternalID, row.TenantID)
	}
	if row.Quantity == nil || row.Quantity.String() != "0.02" {
		t.Fatalf("quantity = %v, want exact decimal 0.02", row.Quantity)
	}
	wantTime := time.Date(2026, 12, 7, 7, 41, 12, 123456789, time.UTC)
	if !row.EventTime.Equal(wantTime) || row.EventTime.Nanosecond() != wantTime.Nanosecond() {
		t.Fatalf("event time = %s, want %s", row.EventTime.Format(time.RFC3339Nano), wantTime.Format(time.RFC3339Nano))
	}
	if row.Meter != "energy" || row.Unit != "Wh" || row.SourceKind != "telemetry" || row.SourceRef != "source-ref" {
		t.Fatalf("provenance mapping = %+v", row)
	}
}

func TestDecodeDimensionalCSVDuplicateCompositeKeyAndNamespaceIsolation(t *testing.T) {
	input := dimensionalCSVTestHeader +
		dimensionalCSVTestRow("same", "energy", "telemetry", "1") +
		dimensionalCSVTestRow("same", "energy", "telemetry", "2")
	got, err := decodeDimensionalCSV(strings.NewReader(input), "tenant-test")
	var csvErr *dimensionalCSVError
	if !errors.As(err, &csvErr) || csvErr.Code != "conflict" || csvErr.Row != 2 || got != nil {
		t.Fatalf("duplicate: got=%v err=%#v, want indexed conflict row 2 and no partial result", got, err)
	}
	separate := dimensionalCSVTestHeader +
		dimensionalCSVTestRow("same", "energy", "telemetry", "1") +
		dimensionalCSVTestRow("same", "energy", "provider", "2") +
		dimensionalCSVTestRow("same", "water", "telemetry", "3")
	got, err = decodeDimensionalCSV(strings.NewReader(separate), "tenant-test")
	if err != nil || len(got) != 3 {
		t.Fatalf("same ID in another meter/source should remain distinct: got %d rows, err %v", len(got), err)
	}
	for i, row := range got {
		if row.ExternalID != "same" {
			t.Errorf("row %d external ID = %q, want same", i+1, row.ExternalID)
		}
	}
	if got[0].Meter != "energy" || got[0].SourceKind != "telemetry" || got[1].Meter != "energy" || got[1].SourceKind != "provider" || got[2].Meter != "water" || got[2].SourceKind != "telemetry" {
		t.Fatalf("distinct meter/source identity was not preserved: %+v", got)
	}
}

func TestDecodeDimensionalCSVRejectsInvalidFinalRowAtomically(t *testing.T) {
	input := dimensionalCSVTestHeader +
		dimensionalCSVTestRow("valid-1", "energy", "telemetry", "1") +
		dimensionalCSVTestRow("valid-2", "energy", "telemetry", "2") +
		dimensionalCSVTestRow("bad", "energy", "telemetry", "1e3")
	got, err := decodeDimensionalCSV(strings.NewReader(input), "tenant-test")
	var csvErr *dimensionalCSVError
	if !errors.As(err, &csvErr) || csvErr.Code != "invalid_row" || csvErr.Row != 3 || got != nil {
		t.Fatalf("invalid final row: got=%v err=%#v, want row 3 and no partial result", got, err)
	}
}

func TestDecodeDimensionalCSVErrorDisplayDoesNotEchoInvalidCell(t *testing.T) {
	marker := "INERT_CSV_MARKER_7f51c2"
	quantity := strings.Repeat("9", 100_000) + marker
	input := dimensionalCSVTestHeader + dimensionalCSVTestRow("obs", "energy", "telemetry", quantity)
	got, err := decodeDimensionalCSV(strings.NewReader(input), "tenant-test")
	var csvErr *dimensionalCSVError
	if got != nil || !errors.As(err, &csvErr) || csvErr.Code != "invalid_row" || csvErr.Row != 1 {
		t.Fatalf("invalid decimal: got=%v err=%#v, want indexed invalid row and no result", got, err)
	}
	display := err.Error()
	if !strings.Contains(display, "invalid_row") || !strings.Contains(display, "data row 1") {
		t.Fatalf("error display %q lacks its bounded classification and row", display)
	}
	if strings.Contains(display, marker) || strings.Contains(display, quantity) || len(display) > 100 {
		t.Fatalf("error display exposed or expanded invalid cell: length=%d", len(display))
	}
}

func TestDecodeDimensionalCSVReaderErrorDisplayDoesNotEchoReaderError(t *testing.T) {
	marker := "INERT_READER_MARKER_91a4"
	readerErr := errors.New(marker)
	got, err := decodeDimensionalCSV(csvReaderFunc(func([]byte) (int, error) {
		return 0, fmt.Errorf("reader detail %s: %w", marker, readerErr)
	}), "tenant-test")
	var csvErr *dimensionalCSVError
	if got != nil || !errors.As(err, &csvErr) || csvErr.Code != "invalid_csv" {
		t.Fatalf("reader failure: got=%v err=%#v, want invalid_csv and no result", got, err)
	}
	if strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), "reader detail") {
		t.Fatalf("error display exposed reader error: %q", err)
	}
	if !strings.Contains(err.Error(), "invalid_csv") || !strings.Contains(err.Error(), "data row 0") || len(err.Error()) > 100 {
		t.Fatalf("reader error display lacks a bounded classification/index: %q", err)
	}
	if !errors.Is(err, readerErr) {
		t.Fatal("reader error identity should remain available through Unwrap")
	}
}

func TestDecodeDimensionalCSVRequiresExternalID(t *testing.T) {
	input := dimensionalCSVTestHeader + dimensionalCSVTestRow("", "energy", "telemetry", "1")
	got, err := decodeDimensionalCSV(strings.NewReader(input), "tenant-test")
	var csvErr *dimensionalCSVError
	if !errors.As(err, &csvErr) || csvErr.Code != "invalid_row" || csvErr.Row != 1 || got != nil {
		t.Fatalf("missing external ID: got=%v err=%#v, want invalid row 1 and no partial result", got, err)
	}
}

func TestDecodeDimensionalCSVRejectsOversizedAndDeceptiveHeaders(t *testing.T) {
	tooLarge := dimensionalCSVTestHeader + strings.Repeat("x", maxDimensionalCSVBytes)
	if got, err := decodeDimensionalCSV(strings.NewReader(tooLarge), "tenant-test"); got != nil || !csvErrorCode(err, "too_large") {
		t.Fatalf("oversize: got=%v err=%v", got, err)
	}
	for _, header := range []string{
		"External_id,request_id,meter,unit,quantity,source_kind,source_ref,method,formula,factor_version,event_time,effective_time,boundary,allocation_basis,precision,lifecycle\n",
		"external_id,org_id,request_id,meter,unit,quantity,source_kind,source_ref,method,formula,factor_version,event_time,effective_time,boundary,allocation_basis,precision,lifecycle\n",
		"external_id,request_id,meter,unit,quantity,source_kind,source_ref,method,formula,factor_version,event_time,effective_time,boundary,allocation_basis,precision,lifecycle,tenant_id\n",
	} {
		if got, err := decodeDimensionalCSV(strings.NewReader(header+dimensionalCSVTestRow("obs", "energy", "telemetry", "1")), "tenant-test"); got != nil || !csvErrorCode(err, "invalid_header") {
			t.Errorf("header %q: got=%v err=%v, want strict header rejection", header, got, err)
		}
	}
}

func TestDecodeDimensionalCSVCapsRows(t *testing.T) {
	var input strings.Builder
	input.WriteString(dimensionalCSVTestHeader)
	for i := 0; i < maxDimensionalCSVRows; i++ {
		input.WriteString(dimensionalCSVTestRow("obs-"+strconv.Itoa(i), "energy", "telemetry", "1"))
	}
	got, err := decodeDimensionalCSV(strings.NewReader(input.String()), "tenant-test")
	if err != nil || len(got) != maxDimensionalCSVRows {
		t.Fatalf("exact row limit: decoded %d rows, err %v", len(got), err)
	}
	input.WriteString(dimensionalCSVTestRow("obs-last", "energy", "telemetry", "1"))
	got, err = decodeDimensionalCSV(strings.NewReader(input.String()), "tenant-test")
	var csvErr *dimensionalCSVError
	if !errors.As(err, &csvErr) || csvErr.Code != "too_many_rows" || csvErr.Row != maxDimensionalCSVRows+1 || got != nil {
		t.Fatalf("row cap: got=%v err=%#v", got, err)
	}
}

func csvErrorCode(err error, code string) bool {
	var csvErr *dimensionalCSVError
	return errors.As(err, &csvErr) && csvErr.Code == code
}

type csvReaderFunc func([]byte) (int, error)

func (read csvReaderFunc) Read(p []byte) (int, error) { return read(p) }
