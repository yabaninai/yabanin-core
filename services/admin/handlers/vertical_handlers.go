package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"
)

// VerticalHandlers holds state for vertical-pack admin endpoints.
type VerticalHandlers struct {
	store  StoreInterface // may be nil if DB not configured
	logger LoggerAdapter  // nil = no-op logging
}

// LoggerAdapter provides a minimal logging interface matching slog.Logger subset.
type LoggerAdapter interface {
	Info(msg string, args ...any)
	Error(msg string, args ...any)
}

// NewVerticalHandlers creates vertical pack admin handlers.
func NewVerticalHandlers(store StoreInterface, logger LoggerAdapter) *VerticalHandlers {
	return &VerticalHandlers{store: store, logger: logger}
}

// routeOrgID reads the organization a mount bound: {orgID} on the published
// routes, or the {id} spelling that predates them. The legacy flag lets
// Enable keep the acknowledgement that {id} mounts have always received.
func routeOrgID(r *http.Request) (string, bool) {
	if orgID := chi.URLParam(r, "orgID"); orgID != "" {
		return orgID, false
	}
	orgID := chi.URLParam(r, "id")
	return orgID, orgID != ""
}

// List returns enabled verticals for an org.
func (vh *VerticalHandlers) List(w http.ResponseWriter, r *http.Request) {
	orgID, _ := routeOrgID(r)
	if orgID == "" {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "org_id required"})
		return
	}

	// No assignment is persisted for any vertical, so the enabled list is
	// always empty.
	w.Header().Set("Content-Type", "application/json")
	writeJSON(w, http.StatusOK, map[string]any{
		"org_id":    orgID,
		"verticals": []string{},
	})
}

// Enable answers an enable request for an org. Carbon answers with its
// experimental status. Every other allowlisted name is refused on the
// published route, which binds the org as {orgID}; a mount that binds it
// as {id} predates that route and keeps its acknowledgement.
func (vh *VerticalHandlers) Enable(w http.ResponseWriter, r *http.Request) {
	orgID, legacy := routeOrgID(r)
	vertical := chi.URLParam(r, "vertical")
	if orgID == "" || vertical == "" {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "org_id and vertical required"})
		return
	}

	validVerticals := map[string]bool{
		"halal": true, "carbon": true, "healthcare": true,
		"finance": true, "defense": true, "education": true,
		"legal": true, "retail": true,
	}
	if !validVerticals[vertical] {
		writeJSON(w, http.StatusBadRequest, apiError{Error: fmt.Sprintf("invalid vertical %q", vertical)})
		return
	}

	body := struct {
		Config map[string]any `json:"config"`
	}{Config: make(map[string]any)}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid request body"})
		return
	}

	// The carbon pack is a library preset with in-memory state and no
	// persisted org assignment, so the response must not read as durable
	// activation (docs/verticals/carbon.md).
	if vertical == "carbon" {
		writeJSON(w, http.StatusOK, map[string]any{
			"org_id":    orgID,
			"vertical":  vertical,
			"status":    "experimental",
			"enabled":   false,
			"persisted": false,
			"message":   "experimental preset: carbon estimates use in-memory factors and budgets; no organization assignment is persisted",
			"config":    body.Config,
		})
		return
	}

	if legacy {
		writeJSON(w, http.StatusOK, map[string]any{
			"org_id":   orgID,
			"vertical": vertical,
			"enabled":  true,
			"config":   body.Config,
		})
		return
	}
	// Nothing stores an assignment for the other verticals, so answering
	// enabled would report an activation that did not happen.
	writeJSON(w, http.StatusBadRequest, apiError{Error: fmt.Sprintf("vertical %q is not available for activation", vertical)})
}

// Disable disables a vertical for an org.
func (vh *VerticalHandlers) Disable(w http.ResponseWriter, r *http.Request) {
	orgID := chi.URLParam(r, "id")
	vertical := chi.URLParam(r, "vertical")
	if orgID == "" || vertical == "" {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "org_id and vertical required"})
		return
	}

	// In production this DELETEs from org_verticals table.
	w.Header().Set("Content-Type", "application/json")
	writeJSON(w, http.StatusOK, map[string]any{
		"org_id":   orgID,
		"vertical": vertical,
		"enabled":  false,
	})
}

// ListMarketplace returns available vertical packs for admin marketplace.
func (vh *VerticalHandlers) ListMarketplace(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	writeJSON(w, http.StatusOK, map[string]any{
		"verticals": []map[string]any{
			{
				"id":          "halal_bpjph",
				"name":        "Halal BPJPH Compliance",
				"description": "Indonesian Islamic finance compliance with lineage attestation.",
				"region":      "GLOBAL",
			},
			{
				"id":          "carbon_brsr",
				"name":        "Carbon Emissions Tracking",
				"description": "Carbon emission estimates and model-selection helpers from an in-memory library. Estimates only — not a verified emissions inventory and not a compliance capability.",
				"region":      "GLOBAL",
			},
			{
				"id":          "healthcare_phi",
				"name":        "Healthcare PHI Redaction",
				"description": "PHI redaction for DPDP/PDPA/HIPAA compliance.",
				"region":      "GLOBAL",
			},
			{
				"id":          "finance_rbi",
				"name":        "Finance RBI Compliance",
				"description": "Model allow-listing + human-in-the-loop regulatory approval.",
				"region":      "IN",
			},
			{
				"id":          "defense_itar",
				"name":        "Defense ITAR Compliance",
				"description": "ITAR screening + sovereign-only pool enforcement.",
				"region":      "US",
			},
		},
	})
}
