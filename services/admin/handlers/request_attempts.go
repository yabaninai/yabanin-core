package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/reireirei/yabanin/pkg/adminstore"
)

type attemptReader interface {
	RequestAttempts(context.Context, string, string, int64, int, string) (*adminstore.AttemptPage, error)
}

func attemptPageParams(r *http.Request) (int64, int, string, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(r.Header.Values(payloadGrantHeader)) > 0 {
		return 0, 0, "", adminstore.ErrAttemptPage
	}
	for k, v := range q {
		if !slices.Contains([]string{"row_key", "limit", "cursor"}, k) || len(v) != 1 || v[0] == "" {
			return 0, 0, "", adminstore.ErrAttemptPage
		}
	}
	key, err := strconv.ParseInt(q.Get("row_key"), 10, 64)
	if err != nil || key <= 0 {
		return 0, 0, "", adminstore.ErrAttemptPage
	}
	limit, err := attemptPageLimit(q.Get("limit"))
	return key, limit, q.Get("cursor"), err
}

func attemptPageLimit(raw string) (int, error) {
	if raw == "" {
		return adminstore.DefaultAttemptPageSize, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > adminstore.MaxAttemptPageSize {
		return 0, adminstore.ErrAttemptPage
	}
	return n, nil
}

func (h *AdminHandlers) apiOrgRequestAttempts() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		key, limit, cursor, err := attemptPageParams(r)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid attempt page"})
			return
		}
		reader, ok := h.store.(attemptReader)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, apiError{Error: "attempt storage unavailable"})
			return
		}
		org, request := chi.URLParam(r, "id"), requestIDParam(r)
		access, _ := h.requestDetailAccess(r, org, request, requestUserID(r), false, false)
		page, err := reader.RequestAttempts(adminstore.WithRequestPayloadAccess(r.Context(), access), org, request, key, limit, cursor)
		switch {
		case errors.Is(err, adminstore.ErrAttemptPage):
			writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid attempt page"})
		case adminstore.IsNotFound(err):
			h.respondError(w, r, adminstore.ErrNotFound, http.StatusNotFound)
		case err != nil:
			writeJSON(w, http.StatusInternalServerError, apiError{Error: "attempt read failed"})
		default:
			writeJSON(w, http.StatusOK, page)
		}
	}
}
