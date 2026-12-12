package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/dimensions"
)

const dimensionalCSVHTTPFixture = "external_id,request_id,meter,unit,quantity,source_kind,source_ref,method,formula,factor_version,event_time,effective_time,boundary,allocation_basis,precision,lifecycle\n" +
	"external-A,request-A,energy,Wh,123.456700,telemetry,source-A,measured,,factor-7,2026-12-07T10:11:12.123456789+02:30,2026-12-07T07:41:12.123456789Z,measurement,shared-resource,exact,provisional\n" +
	"external-B,request-B,water,L,0.000001,provider,source-B,reported,formula-v2,factor-8,2026-12-08T10:11:12.987654321Z,2026-12-08T10:11:12Z,allocation,volume,estimated,final\n"

type dimensionalCSVHTTPStore struct {
	StoreInterface
	orgID, tenantID string
	rows            []adminstore.DimensionalCSVRow
	err             error
	calls           int
}

func (s *dimensionalCSVHTTPStore) StoreDimensionalCSVBatch(_ context.Context, orgID, tenantID string, rows []adminstore.DimensionalCSVRow) error {
	s.calls++
	s.orgID, s.tenantID = orgID, tenantID
	s.rows = rows
	return s.err
}

func TestDimensionalCSVImportMapsAndStoresOnlyAfterAuthorizedValidation(t *testing.T) {
	const orgID = "550e8400-e29b-41d4-a716-446655440000"
	store := &dimensionalCSVHTTPStore{}
	h := New(store, "session", "", nil)
	req := dimensionalCSVHTTPRequest(t.Context(), orgID, dimensionalCSVHTTPFixture)
	req = req.WithContext(WithOrgRole(req.Context(), orgID, adminstore.RoleOrgAdmin))
	w := httptest.NewRecorder()
	h.DimensionalCSVImport()(w, req)
	if w.Code != http.StatusOK || w.Body.String() != "{\"imported\":2}\n" {
		t.Fatalf("response = %d %q, want imported count after store success", w.Code, w.Body.String())
	}
	if store.calls != 1 || store.orgID != orgID || store.tenantID != "tenant-selected" || len(store.rows) != 2 {
		t.Fatalf("store invocation = calls %d org %q tenant %q rows %d", store.calls, store.orgID, store.tenantID, len(store.rows))
	}
	wantFirstQuantity, err := dimensions.ParseDecimal("123.4567")
	if err != nil {
		t.Fatal(err)
	}
	wantSecondQuantity, err := dimensions.ParseDecimal("0.000001")
	if err != nil {
		t.Fatal(err)
	}
	firstEvent := mustDimensionalCSVTestTime(t, "2026-12-07T10:11:12.123456789+02:30")
	firstEffective := time.Date(2026, 12, 7, 7, 41, 12, 123456789, time.UTC)
	secondInstant := time.Date(2026, 12, 8, 10, 11, 12, 987654321, time.UTC)
	want := []adminstore.DimensionalCSVRow{
		{ExternalID: "external-A", RequestID: "request-A", TenantID: "tenant-selected", Meter: "energy", Unit: "Wh", Quantity: &wantFirstQuantity,
			SourceKind: "telemetry", SourceRef: "source-A", Method: "measured", FactorVersion: "factor-7", EventTime: firstEvent,
			EffectiveTime: firstEffective, Boundary: "measurement", AllocationBasis: "shared-resource", Precision: "exact", Lifecycle: "provisional"},
		{ExternalID: "external-B", RequestID: "request-B", TenantID: "tenant-selected", Meter: "water", Unit: "L", Quantity: &wantSecondQuantity,
			SourceKind: "provider", SourceRef: "source-B", Method: "reported", Formula: "formula-v2", FactorVersion: "factor-8", EventTime: secondInstant,
			EffectiveTime: time.Date(2026, 12, 8, 10, 11, 12, 0, time.UTC), Boundary: "allocation", AllocationBasis: "volume", Precision: "estimated", Lifecycle: "final"},
	}
	if !reflect.DeepEqual(store.rows, want) {
		t.Fatalf("mapped rows lost decimal precision, nanosecond times, identity or provenance:\n got: %#v\nwant: %#v", store.rows, want)
	}
}

func mustDimensionalCSVTestTime(t *testing.T, raw string) time.Time {
	t.Helper()
	instant, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t.Fatal(err)
	}
	return instant
}

func TestDimensionalCSVImportRejectsBeforeStoreAndBoundsFailures(t *testing.T) {
	const orgID = "550e8400-e29b-41d4-a716-446655440000"
	for _, tc := range []struct {
		name  string
		role  adminstore.OrgRole
		query string
		body  string
		want  int
	}{
		{name: "unauthorized org", role: adminstore.RoleReader, query: "tenant_id=tenant-selected", body: dimensionalCSVHTTPFixture, want: http.StatusNotFound},
		{name: "invalid row", role: adminstore.RoleOrgAdmin, query: "tenant_id=tenant-selected", body: strings.Replace(dimensionalCSVHTTPFixture, "123.456700", "1e3", 1), want: http.StatusBadRequest},
		{name: "empty batch", role: adminstore.RoleOrgAdmin, query: "tenant_id=tenant-selected", body: strings.SplitN(dimensionalCSVHTTPFixture, "\n", 2)[0] + "\n", want: http.StatusBadRequest},
		{name: "wrong content type", role: adminstore.RoleOrgAdmin, query: "tenant_id=tenant-selected", body: dimensionalCSVHTTPFixture, want: http.StatusBadRequest},
		{name: "ambiguous tenant", role: adminstore.RoleOrgAdmin, query: "tenant_id=one&tenant_id=two", body: dimensionalCSVHTTPFixture, want: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &dimensionalCSVHTTPStore{}
			h := New(store, "session", "", nil)
			req := dimensionalCSVHTTPRequestWithQuery(t.Context(), orgID, tc.query, tc.body)
			if tc.name != "wrong content type" {
				req = req.WithContext(WithOrgRole(req.Context(), orgID, tc.role))
			} else {
				req.Header.Set("Content-Type", "application/json")
				req = req.WithContext(WithOrgRole(req.Context(), orgID, tc.role))
			}
			w := httptest.NewRecorder()
			h.DimensionalCSVImport()(w, req)
			if w.Code != tc.want || store.calls != 0 {
				t.Fatalf("response %d %q, store calls %d; want status %d and no store call", w.Code, w.Body.String(), store.calls, tc.want)
			}
		})
	}
}

func TestDimensionalCSVImportRejectsDuplicateOrgIDBeforeReadingBody(t *testing.T) {
	const orgID = "550e8400-e29b-41d4-a716-446655440000"
	for _, query := range []string{
		"org_id=&org_id=" + orgID,
		"org_id=" + orgID + "&org_id=" + orgID,
		"org_id=" + orgID + "&org_id=",
	} {
		t.Run(query, func(t *testing.T) {
			store := &dimensionalCSVHTTPStore{}
			h := New(store, "session", "", nil)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/admin/dimensions/import/csv?"+query+"&tenant_id=tenant-selected", strings.NewReader(dimensionalCSVHTTPFixture))
			req.Header.Set("Content-Type", "text/csv; charset=utf-8")
			body := &countingCSVBody{Reader: strings.NewReader(dimensionalCSVHTTPFixture)}
			req.Body = body
			req = req.WithContext(WithOrgRole(req.Context(), orgID, adminstore.RoleOrgAdmin))
			w := httptest.NewRecorder()
			h.DimensionalCSVImport()(w, req)
			if w.Code != http.StatusBadRequest || store.calls != 0 || body.reads != 0 {
				t.Fatalf("response=%d body=%q store calls=%d body reads=%d; want 400 before body/store", w.Code, w.Body.String(), store.calls, body.reads)
			}
		})
	}
}

type countingCSVBody struct {
	*strings.Reader
	reads int
}

func (body *countingCSVBody) Read(p []byte) (int, error) {
	body.reads++
	return body.Reader.Read(p)
}

func (body *countingCSVBody) Close() error { return nil }

func TestDimensionalCSVImportMapsTypedConflictAndHidesStoreCause(t *testing.T) {
	const orgID = "550e8400-e29b-41d4-a716-446655440000"
	for _, tc := range []struct {
		name string
		err  error
		want int
		text string
	}{
		{name: "collision", err: &adminstore.DimensionalCSVBatchError{Row: 2, Code: "conflict"}, want: http.StatusConflict, text: `"row":2`},
		{name: "storage failure", err: errors.New("private database marker"), want: http.StatusInternalServerError, text: "dimensional CSV import failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &dimensionalCSVHTTPStore{err: tc.err}
			h := New(store, "session", "", nil)
			req := dimensionalCSVHTTPRequest(t.Context(), orgID, dimensionalCSVHTTPFixture)
			req = req.WithContext(WithOrgRole(req.Context(), orgID, adminstore.RoleOrgAdmin))
			w := httptest.NewRecorder()
			h.DimensionalCSVImport()(w, req)
			if w.Code != tc.want || !strings.Contains(w.Body.String(), tc.text) || store.calls != 1 {
				t.Fatalf("response %d %q, store calls %d; want status %d containing %q", w.Code, w.Body.String(), store.calls, tc.want, tc.text)
			}
			if strings.Contains(w.Body.String(), "private database marker") {
				t.Fatalf("storage cause leaked: %q", w.Body.String())
			}
		})
	}
}

func TestDimensionalCSVImportReturnsOnlyBoundedInputRowMetadata(t *testing.T) {
	const orgID = "550e8400-e29b-41d4-a716-446655440000"
	for _, tc := range []struct {
		name string
		err  error
		body string
		want int
		row  string
	}{
		{name: "decoder invalid row", body: strings.Replace(dimensionalCSVHTTPFixture, "123.456700", "1e3", 1), want: http.StatusBadRequest, row: `"row":1`},
		{name: "store invalid row", err: &adminstore.DimensionalCSVBatchError{Row: 2, Code: "invalid_row"}, body: dimensionalCSVHTTPFixture, want: http.StatusBadRequest, row: `"row":2`},
		{name: "whole batch input", err: &adminstore.DimensionalCSVBatchError{Row: 1, Code: "empty_input"}, body: dimensionalCSVHTTPFixture, want: http.StatusBadRequest},
		{name: "invalid metadata", err: &adminstore.DimensionalCSVBatchError{Row: 0, Code: "conflict"}, body: dimensionalCSVHTTPFixture, want: http.StatusInternalServerError},
		{name: "unknown code", err: &adminstore.DimensionalCSVBatchError{Row: 2, Code: "private-detail"}, body: dimensionalCSVHTTPFixture, want: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &dimensionalCSVHTTPStore{err: tc.err}
			h := New(store, "session", "", nil)
			req := dimensionalCSVHTTPRequest(t.Context(), orgID, tc.body)
			req = req.WithContext(WithOrgRole(req.Context(), orgID, adminstore.RoleOrgAdmin))
			w := httptest.NewRecorder()
			h.DimensionalCSVImport()(w, req)
			if w.Code != tc.want || (tc.row != "" && !strings.Contains(w.Body.String(), tc.row)) || strings.Contains(w.Body.String(), "private-detail") {
				t.Fatalf("response=%d %q; want status %d and row %q without internal details", w.Code, w.Body.String(), tc.want, tc.row)
			}
			if tc.row == "" && strings.Contains(w.Body.String(), `"row"`) {
				t.Fatalf("whole-batch error fabricated data row: %q", w.Body.String())
			}
		})
	}
}

func dimensionalCSVHTTPRequest(ctx context.Context, orgID, body string) *http.Request {
	return dimensionalCSVHTTPRequestWithQuery(ctx, orgID, "tenant_id=tenant-selected", body)
}

func dimensionalCSVHTTPRequestWithQuery(ctx context.Context, orgID, query, body string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/admin/dimensions/import/csv?org_id="+orgID+"&"+query, strings.NewReader(body))
	req.Header.Set("Content-Type", "text/csv; charset=utf-8")
	return req
}
