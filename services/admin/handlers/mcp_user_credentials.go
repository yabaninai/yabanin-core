package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/auth"
	"github.com/reireirei/yabanin/pkg/clientip"
	"github.com/reireirei/yabanin/pkg/mcpagg"
)

// MCPUserCredentialStore is the agent-scoped, metadata-only credential capability.
type MCPUserCredentialStore interface {
	ListOwnMCPUserCredentials(ctx context.Context, orgID, agentID string) ([]adminstore.MCPUserCredentialMetadata, error)
	DeleteOwnMCPUserCredential(ctx context.Context, orgID, serverName, agentID string) (string, error)
}

// SetMCPUserCredentialStore wires self-service; cached key identity could outlive revocation.
func (h *AdminHandlers) SetMCPUserCredentialStore(store MCPUserCredentialStore, keys auth.DBPool, bumper MCPCredsVersionBumper) {
	h.mcp.userCredStore = store
	h.mcp.userCredResolver = nil
	if keys != nil {
		h.mcp.userCredResolver = auth.NewResolver(keys, nil, 0, nil)
	}
	h.mcp.userCredVersionBumper = bumper
}

type mcpCredentialPrincipal struct{ orgID, agentID string }

func (h *AdminHandlers) mcpCredentialAgentAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, http.StatusUnauthorized, apiError{Error: "agent bearer key required"})
			return
		}
		if !auth.IsAgentKey(token) {
			denyMCPCredentialAccess(w)
			return
		}
		if p, ok := h.resolveMCPCredentialPrincipal(w, r, token); ok {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), mcpCredentialPrincipal{}, p)))
		}
	})
}

func (h *AdminHandlers) resolveMCPCredentialPrincipal(w http.ResponseWriter, r *http.Request, token string) (mcpCredentialPrincipal, bool) {
	if h.mcp.userCredResolver == nil || h.mcp.userCredStore == nil || h.mcp.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, apiError{Error: "mcp credential store not configured (no database)"})
		return mcpCredentialPrincipal{}, false
	}
	res, err := h.mcp.userCredResolver.Resolve(r.Context(), token)
	if err != nil || res == nil || res.AgentID == "" || res.OrgID != r.PathValue("id") {
		denyMCPCredentialAccess(w)
		return mcpCredentialPrincipal{}, false
	}
	return mcpCredentialPrincipal{orgID: res.OrgID, agentID: res.AgentID}, true
}

func denyMCPCredentialAccess(w http.ResponseWriter) {
	writeJSON(w, http.StatusForbidden, apiError{Error: "forbidden"})
}

func (h *AdminHandlers) listMCPUserCredentials(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(mcpCredentialPrincipal{}).(mcpCredentialPrincipal)
	grants, err := h.mcp.store.ListGrantsForAgent(r.Context(), p.orgID, p.agentID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal error"})
		return
	}
	if len(grants) == 0 {
		denyMCPCredentialAccess(w)
		return
	}
	rows, err := h.mcp.userCredStore.ListOwnMCPUserCredentials(r.Context(), p.orgID, p.agentID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal error"})
		return
	}
	if rows == nil {
		rows = []adminstore.MCPUserCredentialMetadata{}
	}
	writeJSON(w, http.StatusOK, rows)
}

func (h *AdminHandlers) deleteMCPUserCredential(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(mcpCredentialPrincipal{}).(mcpCredentialPrincipal)
	if r.PathValue("agent_id") != p.agentID {
		denyMCPCredentialAccess(w)
		return
	}
	server := r.PathValue("server")
	if _, err := h.mcp.store.GetEnabledGrant(r.Context(), p.orgID, p.agentID, server); err != nil {
		if errors.Is(err, mcpagg.ErrNotFound) {
			denyMCPCredentialAccess(w)
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal error"})
		return
	}
	id, err := h.mcp.userCredStore.DeleteOwnMCPUserCredential(r.Context(), p.orgID, server, p.agentID)
	if err != nil {
		if errors.Is(err, adminstore.ErrNotFound) {
			h.writeMCPCredStoreErr(w, "delete", p.orgID, server, err)
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "internal error"})
		return
	}
	h.bumpMCPVersion(r, p.orgID, h.mcp.userCredVersionBumper)
	h.auditMCPUserCredentialDelete(r, p, server, id)
	w.WriteHeader(http.StatusNoContent)
}

func (h *AdminHandlers) auditMCPUserCredentialDelete(r *http.Request, p mcpCredentialPrincipal, server, id string) {
	details, _ := json.Marshal(map[string]string{"org_id": p.orgID, "agent_id": p.agentID, "server": server, "credential_id": id})
	h.persistAudit(r.Context(), AuditLogEntry{
		ID: generateID(), Action: "delete", Resource: "mcp_user_credential", Details: string(details),
		AdminID: p.agentID, Reason: auditReason(r),
		IPAddress: clientip.Extract(r.RemoteAddr, r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Real-IP"), h.trustedProxies),
	})
}
