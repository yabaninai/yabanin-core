package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/dimensions"
)

type dimensionalReportPresetStore interface {
	SaveDimensionalReport(context.Context, string, string, adminstore.DimensionalReportPreset) error
	RunDimensionalReport(context.Context, string, string, int) ([]dimensions.Component, int64, adminstore.DimensionalComponentQuery, error)
}

var dimensionalReportPresetSchema = jsonSchemaOf(adminstore.DimensionalReportPreset{})

func parseDimensionalReportPresetTarget(values url.Values, method string) (string, int, error) {
	allowed := map[string]bool{"org_id": true, "page": method == http.MethodGet}
	for name, entries := range values {
		if len(entries) != 1 || !allowed[name] {
			return "", 0, fmt.Errorf("unexpected or repeated report query parameter")
		}
	}
	org, err := adminstore.CanonicalOrgID(values.Get("org_id"))
	if err != nil {
		return "", 0, err
	}
	if !values.Has("page") {
		return org, 1, nil
	}
	page, err := strconv.Atoi(values.Get("page"))
	if err != nil || page < 1 || page > maxDimensionalPage {
		return "", 0, fmt.Errorf("page must be an integer from 1 to %d", maxDimensionalPage)
	}
	return org, page, nil
}

func (h *AdminHandlers) dimensionalReportPreset(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "malformed report query"})
		return
	}
	org, page, err := parseDimensionalReportPresetTarget(values, r.Method)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	store, ok := h.store.(dimensionalReportPresetStore)
	if !ok {
		h.respondError(w, r, fmt.Errorf("dimensional report store unavailable"), http.StatusNotImplemented)
		return
	}
	if r.Method == http.MethodPut {
		h.saveDimensionalReportPreset(w, r, store, org)
		return
	}
	h.runDimensionalReportPreset(w, r, store, org, page)
}

func (h *AdminHandlers) saveDimensionalReportPreset(w http.ResponseWriter, r *http.Request, store dimensionalReportPresetStore, org string) {
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	var body adminstore.DimensionalReportPreset
	if !decodeDimensionalBody(w, r, &body, dimensionalReportPresetSchema) {
		return
	}
	if err := store.SaveDimensionalReport(r.Context(), org, adminIDFromContext(r), body); err != nil {
		h.writeDimensionalReportPresetError(w, r, err)
		return
	}
	h.auditLogAction(r, "dimensional_report.save", "organization:"+org, "")
	w.WriteHeader(http.StatusNoContent)
}

type dimensionalReportPresetPage struct {
	DefinitionVersion int                    `json:"definition_version"`
	OrgID             string                 `json:"org_id"`
	TenantID          string                 `json:"tenant_id"`
	RequestID         string                 `json:"request_id"`
	From              time.Time              `json:"from"`
	To                time.Time              `json:"to"`
	Total             int64                  `json:"total"`
	Components        []dimensions.Component `json:"components"`
}

func (h *AdminHandlers) runDimensionalReportPreset(w http.ResponseWriter, r *http.Request, store dimensionalReportPresetStore, org string, page int) {
	rows, total, query, err := store.RunDimensionalReport(r.Context(), org, adminIDFromContext(r), page)
	if err != nil {
		h.writeDimensionalReportPresetError(w, r, err)
		return
	}
	response := dimensionalReportPresetPage{
		DefinitionVersion: adminstore.DimensionalReportVersion,
		OrgID:             org, TenantID: query.TenantID, RequestID: query.RequestID,
		From: query.From, To: query.To, Total: total, Components: rows,
	}
	payload, err := json.Marshal(response)
	if err != nil {
		h.respondError(w, r, err, http.StatusInternalServerError)
		return
	}
	writeJSONPayload(w, http.StatusOK, payload)
}

func (h *AdminHandlers) writeDimensionalReportPresetError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case adminstore.IsNotFound(err):
		writeJSON(w, http.StatusNotFound, apiError{Error: "not found"})
	case errors.Is(err, adminstore.ErrInvalidDimensionalReport):
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
	case errors.Is(err, adminstore.ErrInvalidStoredDimensionalReport):
		writeJSON(w, http.StatusConflict, apiError{Error: err.Error()})
	default:
		h.respondError(w, r, err, http.StatusInternalServerError)
	}
}
