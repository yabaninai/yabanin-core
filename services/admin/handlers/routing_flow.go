package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/reireirei/yabanin/pkg/adminstore"
)

type routingFlowStore interface {
	GetRoutingFlow(context.Context, adminstore.RoutingFlowQuery) (*adminstore.RoutingFlowPage, error)
}

// RoutingFlow handles the organization-scoped recorded terminal read.
func (h *AdminHandlers) RoutingFlow() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}
		orgID := r.URL.Query().Get("org_id")
		if !h.requireOrgRead(w, r, orgID, adminstore.PermAnalyticsRead) {
			return
		}
		q, err := parseRoutingFlowQuery(r.URL.RawQuery, orgID, time.Now().UTC())
		if err != nil {
			h.respondError(w, r, err, http.StatusBadRequest)
			return
		}
		store, ok := h.store.(routingFlowStore)
		if !ok {
			h.respondError(w, r, fmt.Errorf("store does not support routing flow"), http.StatusNotImplemented)
			return
		}
		page, err := store.GetRoutingFlow(r.Context(), q)
		if err != nil {
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, page)
	}
}

func parseRoutingFlowQuery(raw, orgID string, now time.Time) (adminstore.RoutingFlowQuery, error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return adminstore.RoutingFlowQuery{}, fmt.Errorf("malformed query parameters")
	}
	if err := validateRoutingFlowParams(values); err != nil {
		return adminstore.RoutingFlowQuery{}, err
	}
	from, to, err := routingFlowWindow(values, now)
	if err != nil {
		return adminstore.RoutingFlowQuery{}, err
	}
	q := adminstore.RoutingFlowQuery{
		OrgID: orgID, From: from, To: to, Limit: adminstore.RoutingFlowDefaultLimit,
		Route: values.Get("route"), AgentID: values.Get("agent_id"),
		RequestedModel: values.Get("model_requested"), UsedModel: values.Get("model_used"),
	}
	if values.Has("limit") {
		q.Limit, err = strconv.Atoi(values.Get("limit"))
		if err != nil {
			return q, fmt.Errorf("limit must be an integer")
		}
	}
	if values.Has("offset") {
		q.Offset, err = strconv.ParseInt(values.Get("offset"), 10, 64)
		if err != nil {
			return q, fmt.Errorf("offset must be an integer")
		}
	}
	return q, q.Validate()
}

func validateRoutingFlowParams(values url.Values) error {
	for name, group := range values {
		switch name {
		case "org_id", "from", "to", "route", "agent_id", "model_requested", "model_used", "limit", "offset":
			if len(group) != 1 {
				return fmt.Errorf("routing flow parameters must not be repeated")
			}
			if !utf8.ValidString(group[0]) || strings.ContainsRune(group[0], 0) {
				return fmt.Errorf("routing flow parameters must be UTF-8 without NUL")
			}
		default:
			return fmt.Errorf("unknown routing flow parameter")
		}
	}
	return nil
}

func routingFlowWindow(values url.Values, now time.Time) (time.Time, time.Time, error) {
	from, err := parseWindowBound("from", values.Get("from"))
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	to, err := parseWindowBound("to", values.Get("to"))
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	switch {
	case !to.after(from):
		return time.Time{}, time.Time{}, fmt.Errorf("from must be before to")
	case to.after(windowBound{at: now}):
		return time.Time{}, time.Time{}, fmt.Errorf("to must not be in the future")
	case exceedsSpan(from, to, adminstore.RoutingFlowMaxWindow):
		return time.Time{}, time.Time{}, fmt.Errorf("window span must not exceed 90 days")
	}
	return from.storeBound(), to.storeBound(), nil
}
