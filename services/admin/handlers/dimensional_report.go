package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/reireirei/yabanin/pkg/adminstore"
)

type dimensionalReportStore interface {
	QueryDimensionalReport(context.Context, string, adminstore.DimensionalReportQuery) (adminstore.DimensionalReport, error)
}

func (h *AdminHandlers) dimensionalReport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.requireStore(w, r) {
		return
	}
	values, orgID, ok := h.dimensionalScope(w, r, adminstore.PermAnalyticsRead)
	if !ok {
		return
	}
	query, err := parseDimensionalReportQuery(values, orgID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	store, ok := h.store.(dimensionalReportStore)
	if !ok {
		h.respondError(w, r, fmt.Errorf("dimensional report store not available"), http.StatusNotImplemented)
		return
	}
	report, err := store.QueryDimensionalReport(r.Context(), orgID, query)
	if errors.Is(err, adminstore.ErrDimensionalReportConflict) {
		writeJSON(w, http.StatusUnprocessableEntity, apiError{Error: err.Error()})
		return
	}
	if err != nil {
		h.respondError(w, r, fmt.Errorf("query dimensional report: %w", err), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func parseDimensionalReportQuery(values url.Values, org string) (adminstore.DimensionalReportQuery, error) {
	var q adminstore.DimensionalReportQuery
	if err := validateReportParameters(values); err != nil {
		return q, err
	}
	q.TenantID = values.Get("tenant_id")
	if q.TenantID == "" {
		q.TenantID = org
	}
	q.Meter, q.Unit = values.Get("meter"), values.Get("unit")
	q.Slice, q.GroupKey, q.Pool = adminstore.DimensionalSlice(values.Get("slice")), values.Get("group_key"), values.Get("pool")
	var err error
	if q.From, err = parseDimensionalBound(values, "from"); err != nil {
		return q, err
	}
	if q.To, err = parseDimensionalBound(values, "to"); err != nil {
		return q, err
	}
	if err := parseReportPage(values, &q); err != nil {
		return q, err
	}
	return q, q.Validate()
}

func validateReportParameters(values url.Values) error {
	for name, entries := range values {
		switch name {
		case "org_id", "tenant_id", "meter", "unit", "slice", "group_key", "pool", "from", "to", "page", "page_size":
			if len(entries) != 1 || entries[0] == "" {
				return fmt.Errorf("%s must be given once with a non-empty value", name)
			}
		default:
			return errors.New("unsupported dimensional report query parameter")
		}
	}
	return nil
}

func parseReportPage(values url.Values, q *adminstore.DimensionalReportQuery) error {
	for _, entry := range []struct {
		name string
		out  *int
	}{{"page", &q.Page}, {"page_size", &q.PageSize}} {
		if raw := values.Get(entry.name); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 {
				return fmt.Errorf("%s must be a positive integer", entry.name)
			}
			*entry.out = n
		}
	}
	return nil
}
