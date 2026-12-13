package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// maxCostAnalyticsDays bounds the cost report window: a year plus the leap
// day; anything wider is a bulk export, not a dashboard read.
const maxCostAnalyticsDays = 366

// defaultCostAnalyticsDays is the cost report window when `days` is absent
// or is not a positive integer.
const defaultCostAnalyticsDays = 7

var errCostDaysTooLarge = fmt.Errorf("days must not exceed %d", maxCostAnalyticsDays)

// costReportWindow resolves the `days` query value to a trailing window
// ending now. The end is UTC so every surface that reads the per-org cost
// report picks the same calendar-day start (local time shifts it across a
// DST transition). A value that is not a decimal integer keeps the default;
// a decimal integer above 366 is refused.
func costReportWindow(daysRaw string) (time.Time, time.Time, error) {
	days, err := strconv.Atoi(daysRaw)
	switch {
	case !isDecimalInteger(daysRaw):
		days = defaultCostAnalyticsDays
	case errors.Is(err, strconv.ErrRange) && days > 0:
		// Atoi clamps an out-of-range value to its sign: a positive decimal
		// too large for int is still an oversized request, not the default.
		return time.Time{}, time.Time{}, errCostDaysTooLarge
	case err != nil, days <= 0:
		days = defaultCostAnalyticsDays
	case days > maxCostAnalyticsDays:
		return time.Time{}, time.Time{}, errCostDaysTooLarge
	}
	to := time.Now().UTC()
	return to.AddDate(0, 0, -days), to, nil
}

// isDecimalInteger reports whether raw is an optionally signed decimal
// integer: only such a value can name an oversized window, and Atoi reports
// an overflowing digit run as a range error before it reaches a trailing
// nondigit.
func isDecimalInteger(raw string) bool {
	digits := strings.TrimPrefix(strings.TrimPrefix(raw, "+"), "-")
	if digits == "" {
		return false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// CostAnalyticsHandler returns per-org cost breakdown.
func (h *AdminHandlers) CostAnalyticsHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}

		orgID := chi.URLParam(r, "org_id")
		if orgID == "" {
			h.respondError(w, r, fmt.Errorf("org_id path parameter is required"), http.StatusBadRequest)
			return
		}

		from, to, err := costReportWindow(r.URL.Query().Get("days"))
		if err != nil {
			h.respondError(w, r, err, http.StatusBadRequest)
			return
		}

		report, err := h.store.GetCostAnalytics(r.Context(), orgID, from, to, r.URL.Query().Get("provider"))
		if err != nil {
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}

		writeJSON(w, http.StatusOK, report)
	}
}

// GlobalCostStatsHandler returns cost stats across all orgs.
func (h *AdminHandlers) GlobalCostStatsHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}

		days := 30
		if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && d > 0 {
			days = d
		}

		to := time.Now()
		from := to.AddDate(0, 0, -days)

		report, err := h.store.GetGlobalCostStats(r.Context(), from, to)
		if err != nil {
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}

		writeJSON(w, http.StatusOK, report)
	}
}

// ShadowComparisonHandler returns the primary-vs-shadow cost comparison for
// mirror traffic (v9, S6). Query params: days (default 30), org_id (optional).
// A window with no shadow traffic returns a valid report with
// verdict="insufficient_data" and overlap=0 — not an error.
func (h *AdminHandlers) ShadowComparisonHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}
		days := 30
		if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && d > 0 {
			days = d
		}
		report, err := h.store.GetShadowComparison(r.Context(), r.URL.Query().Get("org_id"), days)
		if err != nil {
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, report)
	}
}

// QualityScoresHandler returns the ADL-04 quality closed-loop report:
// per-model / per-task-class quality scores aggregated from evalgate
// (LLM-as-judge) verdicts, plus a routing recommendation (data + window).
// Query params: days (default 30), org_id (optional). A window with no judged
// traffic returns a valid report with verdict="insufficient_data" — not an
// error.
func (h *AdminHandlers) QualityScoresHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}
		days := 30
		if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && d > 0 {
			days = d
		}
		to := time.Now()
		from := to.AddDate(0, 0, -days)
		report, err := h.store.GetQualityScores(r.Context(), r.URL.Query().Get("org_id"), from, to)
		if err != nil {
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, report)
	}
}

// SavingsReportHandler returns combined cache + routing savings analytics.
// Supports optional org_id query param for per-org filtering.
func (h *AdminHandlers) SavingsReportHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}

		days := 7
		if d, err := strconv.Atoi(r.URL.Query().Get("days")); err == nil && d > 0 {
			days = d
		}

		orgID := r.URL.Query().Get("org_id")

		report, err := h.store.GetSavingsReport(r.Context(), orgID, days, r.URL.Query().Get("provider"))
		if err != nil {
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}

		writeJSON(w, http.StatusOK, report)
	}
}
