package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/reireirei/yabanin/pkg/adminstore"
)

// latencyDistributionStore is the narrow capability the distribution handler needs.
type latencyDistributionStore interface {
	ReadLatencyDistribution(context.Context, adminstore.LatencyDistributionQuery) (*adminstore.LatencyDistribution, error)
}

// apiLatencyDistribution handles GET /api/analytics/latency/distribution.
// The answer can still gain late rows, so it is never cached.
func (h *AdminHandlers) apiLatencyDistribution() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		values, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid query string"})
			return
		}
		q, err := adminstore.ParseLatencyDistributionQuery(values)
		if err != nil {
			if !writeAnalyticsQueryError(w, err) {
				h.respondError(w, r, err, http.StatusBadRequest)
			}
			return
		}
		store, ok := h.store.(latencyDistributionStore)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, apiError{Error: "latency distribution unavailable"})
			return
		}
		result, err := store.ReadLatencyDistribution(r.Context(), q)
		if err != nil {
			if errors.Is(err, adminstore.ErrAnalyticsTimeout) {
				writeAnalyticsTimeout(w)
				return
			}
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, result)
	}
}
