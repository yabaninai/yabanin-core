package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/reireirei/yabanin/pkg/adminstore"
)

// errorsRetriesStore is the narrow capability the errors-and-retries handler
// needs. The concrete *adminstore.Store implements it; the capability
// interface keeps the broad StoreInterface untouched.
type errorsRetriesStore interface {
	QueryErrorsRetries(context.Context, adminstore.ErrorsRetriesQuery) (*adminstore.ErrorsRetriesSeries, error)
}

// apiErrorsRetries handles GET /api/analytics/errors-retries. Like the
// analytics query, it needs the organization as an explicit org_id query
// parameter even for root: that query is the data target the route's
// permission gate checked, and the ambient org header never selects it.
func (h *AdminHandlers) apiErrorsRetries() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}
		v := r.URL.Query()
		q, err := adminstore.ParseErrorsRetriesQuery(v.Get("org_id"), v.Get("from"), v.Get("to"), v.Get("interval"))
		if err != nil {
			h.respondError(w, r, err, http.StatusBadRequest)
			return
		}
		store, ok := h.store.(errorsRetriesStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, apiError{Error: "errors and retries analytics unavailable"})
			return
		}
		result, err := store.QueryErrorsRetries(r.Context(), q)
		if err != nil {
			if errors.Is(err, adminstore.ErrAnalyticsTimeout) {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{
					"error": "analytics_timeout", "code": "analytics_timeout", "message": "narrow the query",
				})
				return
			}
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}
