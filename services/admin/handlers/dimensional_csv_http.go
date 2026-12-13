package handlers

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"

	"github.com/reireirei/yabanin/pkg/adminstore"
)

type dimensionalCSVBatchStore interface {
	StoreDimensionalCSVBatch(context.Context, string, string, []adminstore.DimensionalCSVRow) error
}

type dimensionalCSVImportResponse struct {
	Imported int `json:"imported"`
}

type dimensionalCSVConflictResponse struct {
	Error string `json:"error"`
	Row   int    `json:"row"`
}

type dimensionalCSVInputRowResponse struct {
	Error string `json:"error"`
	Row   int    `json:"row"`
}

// DimensionalCSVImport imports one bounded CSV batch into the authenticated
// organization's selected tenant. The existing decoder owns the CSV schema.
func (h *AdminHandlers) DimensionalCSVImport() http.HandlerFunc {
	return h.importDimensionalCSV
}

func (h *AdminHandlers) importDimensionalCSV(w http.ResponseWriter, r *http.Request) {
	if !h.requireStore(w, r) {
		return
	}
	values, orgID, ok := h.dimensionalCSVScope(w, r)
	if !ok {
		return
	}
	tenantID, err := dimensionalCSVImportTenant(values, orgID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "tenant_id must be supplied once and non-empty"})
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "text/csv" {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "Content-Type must be text/csv"})
		return
	}
	rows, err := decodeDimensionalCSV(r.Body, tenantID)
	if err != nil {
		writeDimensionalCSVSyntaxError(w, err)
		return
	}
	if len(rows) == 0 {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid dimensional CSV batch"})
		return
	}
	store, ok := h.store.(dimensionalCSVBatchStore)
	if !ok {
		h.respondError(w, r, fmt.Errorf("dimensional CSV store not available"), http.StatusNotImplemented)
		return
	}
	batch := dimensionalCSVBatchRows(rows)
	if err := store.StoreDimensionalCSVBatch(r.Context(), orgID, tenantID, batch); err != nil {
		writeDimensionalCSVStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, dimensionalCSVImportResponse{Imported: len(batch)})
}

func (h *AdminHandlers) dimensionalCSVScope(w http.ResponseWriter, r *http.Request) (url.Values, string, bool) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "the query string is malformed: a value does not percent-decode"})
		return nil, "", false
	}
	orgIDs, present := values["org_id"]
	if !present || len(orgIDs) != 1 {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "org_id must be supplied once"})
		return nil, "", false
	}
	orgID, err := adminstore.CanonicalOrgID(orgIDs[0])
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return nil, "", false
	}
	if !h.requireOrgRead(w, r, orgID, adminstore.PermBudgetsManage) {
		return nil, "", false
	}
	return values, orgID, true
}

func writeDimensionalCSVSyntaxError(w http.ResponseWriter, err error) {
	var csvErr *dimensionalCSVError
	if !errors.As(err, &csvErr) || csvErr == nil || !validDimensionalCSVDecoderError(csvErr) {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "dimensional CSV import failed"})
		return
	}
	if csvErr.Code == "conflict" {
		writeJSON(w, http.StatusConflict, dimensionalCSVConflictResponse{Error: "CSV identity collision", Row: csvErr.Row})
		return
	}
	if csvErr.Code == "invalid_row" {
		writeJSON(w, http.StatusBadRequest, dimensionalCSVInputRowResponse{Error: "invalid dimensional CSV batch", Row: csvErr.Row})
		return
	}
	writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid dimensional CSV batch"})
}

func validDimensionalCSVDecoderError(err *dimensionalCSVError) bool {
	switch err.Code {
	case "invalid_csv", "invalid_header", "too_large":
		return err.Row == 0
	case "invalid_row", "conflict":
		return err.Row >= 1 && err.Row <= maxDimensionalCSVRows
	case "too_many_rows":
		return err.Row == maxDimensionalCSVRows+1
	default:
		return false
	}
}

func writeDimensionalCSVStoreError(w http.ResponseWriter, err error) {
	var batchErr *adminstore.DimensionalCSVBatchError
	if !errors.As(err, &batchErr) || batchErr == nil || !validDimensionalCSVStoreError(batchErr) {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "dimensional CSV import failed"})
		return
	}
	if batchErr.Code == "conflict" {
		writeJSON(w, http.StatusConflict, dimensionalCSVConflictResponse{Error: "CSV identity collision", Row: batchErr.Row})
		return
	}
	if batchErr.Code == "invalid_row" {
		writeJSON(w, http.StatusBadRequest, dimensionalCSVInputRowResponse{Error: "invalid dimensional CSV batch", Row: batchErr.Row})
		return
	}
	if batchErr.Code == "empty_input" || batchErr.Code == "too_many_rows" {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid dimensional CSV batch"})
		return
	}
	writeJSON(w, http.StatusInternalServerError, apiError{Error: "dimensional CSV import failed"})
}

func validDimensionalCSVStoreError(err *adminstore.DimensionalCSVBatchError) bool {
	switch err.Code {
	case "invalid_row", "conflict":
		return err.Row >= 1 && err.Row <= maxDimensionalCSVRows
	case "empty_input":
		return err.Row == 1
	case "too_many_rows":
		return err.Row == maxDimensionalCSVRows+1
	case "store_failed":
		return err.Row == 1
	default:
		return false
	}
}

func dimensionalCSVImportTenant(values url.Values, orgID string) (string, error) {
	selected, present := values["tenant_id"]
	if !present {
		return orgID, nil
	}
	if len(selected) != 1 || selected[0] == "" {
		return "", errors.New("tenant_id must be supplied once and non-empty")
	}
	return selected[0], nil
}

func dimensionalCSVBatchRows(rows []dimensionalCSVRow) []adminstore.DimensionalCSVRow {
	batch := make([]adminstore.DimensionalCSVRow, len(rows))
	for i, row := range rows {
		batch[i] = adminstore.DimensionalCSVRow{
			ExternalID: row.ExternalID, RequestID: row.RequestID, TenantID: row.TenantID,
			Meter: row.Meter, Unit: row.Unit, Quantity: row.Quantity,
			SourceKind: row.SourceKind, SourceRef: row.SourceRef, Method: row.Method,
			Formula: row.Formula, FactorVersion: row.FactorVersion,
			EventTime: row.EventTime, EffectiveTime: row.EffectiveTime,
			Boundary: row.Boundary, AllocationBasis: row.AllocationBasis,
			Precision: row.Precision, Lifecycle: row.Lifecycle,
		}
	}
	return batch
}
