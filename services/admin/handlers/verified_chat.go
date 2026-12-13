package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/verifiedchat"
)

type verifiedChatStore interface {
	ChatRevision(context.Context, string, string) (int, error)
	ActivateVerifiedChat(context.Context, adminstore.OrgCustomModel) (int, error)
	DisableVerifiedChat(context.Context, string, string, int) error
	ListOrgCustomModels(context.Context, string) ([]adminstore.OrgCustomModel, error)
}

type chatAdmin struct {
	cfg   config.Gateway
	store verifiedChatStore
}

// SetVerifiedChat exposes root-only registration only for a deployment
// whose gateways are configured to enforce the verified chat contract.
func (h *AdminHandlers) SetVerifiedChat(cfg config.Gateway, store verifiedChatStore) {
	if cfg.VerifiedChatOnly && store != nil {
		h.chatAdmin = &chatAdmin{cfg: cfg, store: store}
	}
}

func (h *AdminHandlers) mountVerifiedChat(r chi.Router) {
	const path = "/api/orgs/{id}/verified-chat-models"
	r.Get(path, h.listVerifiedChat)
	r.Post(path, h.verifyChat)
	r.Delete(path+"/{name}", h.disableVerifiedChat)
}

func requestedChatScope(r *http.Request, org string) bool {
	supplied := r.Header.Get(OrgHeader)
	return supplied == "" || supplied == org
}

func chatOrg(r *http.Request) string {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil || id == uuid.Nil || !requestedChatScope(r, id.String()) {
		return ""
	}
	return id.String()
}

func (h *AdminHandlers) listVerifiedChat(w http.ResponseWriter, r *http.Request) {
	org := chatOrg(r)
	if org == "" {
		http.Error(w, "invalid organization", http.StatusBadRequest)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if h.chatAdmin == nil {
		writeJSON(w, http.StatusOK, map[string]bool{"available": false})
		return
	}
	rows, err := h.chatAdmin.store.ListOrgCustomModels(r.Context(), org)
	if err != nil {
		http.Error(w, "registry unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"available": true, "data": rows})
}

type verifyChatRequest struct {
	Model    string `json:"model_name"`
	Provider string `json:"provider"`
	URL      string `json:"upstream_url"`
	Key      string `json:"upstream_api_key"`
	Revision *int   `json:"revision"`
}

func readChatRegistration(w http.ResponseWriter, r *http.Request) (adminstore.OrgCustomModel, error) {
	var req verifyChatRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || !errors.Is(dec.Decode(new(any)), io.EOF) || req.Revision == nil || *req.Revision < 0 {
		return adminstore.OrgCustomModel{}, errors.New("invalid registration body")
	}
	org := chatOrg(r)
	if org == "" || !verifiedchat.ValidName(req.Model) || len(req.Key) < 8 || strings.ContainsAny(req.Key, " \n\r\t") {
		return adminstore.OrgCustomModel{}, errors.New("invalid chat registration")
	}
	return adminstore.OrgCustomModel{OrgID: org, ModelName: req.Model, Provider: req.Provider, UpstreamURL: req.URL,
		UpstreamAPIKey: req.Key, KeyVersion: *req.Revision}, nil
}

func (h *AdminHandlers) verifyChat(w http.ResponseWriter, r *http.Request) {
	if h.chatAdmin == nil {
		http.NotFound(w, r)
		return
	}
	row, err := readChatRegistration(w, r)
	if err != nil {
		http.Error(w, "invalid registration", http.StatusBadRequest)
		return
	}
	a := h.chatAdmin
	rev, err := a.store.ChatRevision(r.Context(), row.OrgID, row.ModelName)
	if err != nil {
		http.Error(w, "registry unavailable", http.StatusServiceUnavailable)
		return
	}
	if rev != row.KeyVersion {
		http.Error(w, "reload model revision", http.StatusConflict)
		return
	}
	if err = verifiedchat.Probe(r.Context(), a.cfg, row); err != nil {
		h.auditLogAction(r, "verify", "org_chat_model", "result=failed org="+row.OrgID+" model="+row.ModelName)
		http.Error(w, "destination or model not verified", http.StatusUnprocessableEntity)
		return
	}
	rev, err = a.store.ActivateVerifiedChat(r.Context(), row)
	h.chatWriteResult(w, r, row.OrgID, row.ModelName, rev, true, err)
}

func (h *AdminHandlers) disableVerifiedChat(w http.ResponseWriter, r *http.Request) {
	if h.chatAdmin == nil {
		http.NotFound(w, r)
		return
	}
	org, name := chatOrg(r), chi.URLParam(r, "name")
	revision, err := strconv.Atoi(r.URL.Query().Get("revision"))
	if err != nil || org == "" || !verifiedchat.ValidName(name) || revision <= 0 {
		http.Error(w, "invalid organization, model or revision", http.StatusBadRequest)
		return
	}
	err = h.chatAdmin.store.DisableVerifiedChat(r.Context(), org, name, revision)
	h.chatWriteResult(w, r, org, name, revision+1, false, err)
}

func (h *AdminHandlers) chatWriteResult(w http.ResponseWriter, r *http.Request, org, name string, revision int, enabled bool, err error) {
	if errors.Is(err, adminstore.ErrChatRevision) {
		http.Error(w, "reload model revision", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "registry unavailable", http.StatusServiceUnavailable)
		return
	}
	h.auditLogAction(r, "update", "org_chat_model", fmt.Sprintf("org=%s model=%s revision=%d enabled=%t", org, name, revision, enabled))
	writeJSON(w, http.StatusOK, map[string]any{"org_id": org, "model_name": name, "revision": revision, "enabled": enabled})
}
