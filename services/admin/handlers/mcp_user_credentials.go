package handlers

import (
	"context"
	"errors"
	"net/http"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/clientip"
)

// MCPUserCredentialStore exposes masked reads and revocation with a durable audit.
type MCPUserCredentialStore interface {
	ListMCPUserCredentials(ctx context.Context, orgID string, serverName *string) ([]adminstore.MCPUserCredential, error)
	DeleteMCPUserCredentialWithAudit(ctx context.Context, orgID, serverName, agentID string, audit adminstore.AuditLogEntryRecord) error
}

// SetMCPUserCredentialStore wires the operator registry and optional gateway cache invalidation.
func (h *AdminHandlers) SetMCPUserCredentialStore(store MCPUserCredentialStore, bumper MCPCredsVersionBumper) {
	h.mcp.userCredStore = store
	h.mcp.userCredVersionBumper = bumper
}

func (h *AdminHandlers) requireMCPUserCredentialStore(w http.ResponseWriter) bool {
	w.Header().Set("Cache-Control", "no-store")
	if h.mcp.userCredStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiError{Error: "mcp credential store not configured (no database)"})
		return false
	}
	return true
}

func (h *AdminHandlers) listMCPUserCredentials(w http.ResponseWriter, r *http.Request) {
	if !h.requireMCPUserCredentialStore(w) {
		return
	}
	rows, err := h.mcp.userCredStore.ListMCPUserCredentials(r.Context(), r.PathValue("id"), nil)
	if err != nil {
		h.writeMCPUserCredentialError(w, "list", err)
		return
	}
	if rows == nil {
		rows = []adminstore.MCPUserCredential{}
	}
	writeJSON(w, http.StatusOK, rows)
}

func (h *AdminHandlers) deleteMCPUserCredential(w http.ResponseWriter, r *http.Request) {
	if !h.requireMCPUserCredentialStore(w) {
		return
	}
	server, agent := r.PathValue("server"), r.PathValue("agent_id")
	var body struct {
		Confirmation string `json:"confirmation"`
	}
	if err := decodeJSONBody(r, &body); err != nil || body.Confirmation != server+"/"+agent {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "confirmation must match server/agent_id"})
		return
	}
	// Gateway version keys use the canonical UUID spelling, not PostgreSQL UUID equality.
	org, err := adminstore.CanonicalOrgID(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "org_id must be a UUID"})
		return
	}
	audit := adminstore.AuditLogEntryRecord{
		ID: generateID(), AdminID: adminIDFromContext(r), AdminName: adminNameFromContext(r), Reason: auditReason(r),
		IPAddress: clientip.Extract(r.RemoteAddr, r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Real-IP"), h.trustedProxies),
	}
	if err := h.mcp.userCredStore.DeleteMCPUserCredentialWithAudit(r.Context(), org, server, agent, audit); err != nil {
		h.writeMCPUserCredentialError(w, "delete", err)
		return
	}
	h.bumpMCPVersion(r, org, h.mcp.userCredVersionBumper)
	w.WriteHeader(http.StatusNoContent)
}

func (h *AdminHandlers) writeMCPUserCredentialError(w http.ResponseWriter, action string, err error) {
	if errors.Is(err, adminstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, apiError{Error: "mcp server or credential not found"})
		return
	}
	h.auditLog().Error("mcp user credential operation failed", "action", action, "error", err)
	writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal error"})
}
