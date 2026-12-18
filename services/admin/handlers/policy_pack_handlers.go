package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/reireirei/yabanin/pkg/policystore"
)

// PolicyPackStore is the subset of policystore.Store used by the handlers.
// *policystore.Store satisfies it; tests pass a mock.
type PolicyPackStore interface {
	Upsert(ctx context.Context, c policystore.PackConfig) (policystore.PackConfig, error)
	GetByOrgRegion(ctx context.Context, orgID, region string) (*policystore.PackConfig, error)
	List(ctx context.Context, orgID string) ([]policystore.PackConfig, error)
	Delete(ctx context.Context, id uuid.UUID) error
}

type scopedPolicyPackStore interface {
	SaveForOrg(context.Context, policystore.PackConfig) (policystore.PackConfig, error)
	DeleteForOrg(context.Context, uuid.UUID, uuid.UUID) (bool, error)
}

var _ scopedPolicyPackStore = (*policystore.Store)(nil)

var (
	errPackWriteUnsupported = errors.New("requested policy pack operation unavailable")
	errPackPrecondition     = errors.New("expected If-None-Match: * with an enabled policy pack")
)

type policyPackCreator interface {
	CreateForOrg(context.Context, policystore.PackConfig) (policystore.PackConfig, error)
}

var _ policyPackCreator = (*policystore.Store)(nil)

func savePolicyPack(r *http.Request, store PolicyPackStore, c policystore.PackConfig) (policystore.PackConfig, error) {
	ctx := r.Context()
	if conditions := r.Header.Values("If-None-Match"); len(conditions) != 0 {
		if len(conditions) != 1 || conditions[0] != "*" || !c.Enabled {
			return policystore.PackConfig{}, errPackPrecondition
		}
		creator, ok := store.(policyPackCreator)
		if !ok {
			return policystore.PackConfig{}, errPackWriteUnsupported
		}
		return creator.CreateForOrg(ctx, c)
	}
	if scoped, ok := store.(scopedPolicyPackStore); ok {
		return scoped.SaveForOrg(ctx, c)
	}
	if !c.Enabled {
		return policystore.PackConfig{}, errPackWriteUnsupported
	}
	return store.Upsert(ctx, c)
}

// OrgResidencyStore reads/writes an org's residency_region.
// *adminstore.Store satisfies it.
type OrgResidencyStore interface {
	GetOrgResidencyRegion(ctx context.Context, orgID string) (string, error)
	UpdateOrgResidencyRegion(ctx context.Context, orgID string, region string) error
}

// SetPolicyPackStore attaches the policy-pack CRUD store.
func (h *AdminHandlers) SetPolicyPackStore(s PolicyPackStore) {
	h.org.policyPacks = s
}

// SetOrgResidencyStore attaches the org residency-region store.
func (h *AdminHandlers) SetOrgResidencyStore(s OrgResidencyStore) {
	h.org.residency = s
}

// ListPolicyPacks handles GET /api/organizations/{id}/policy-packs.
func (h *AdminHandlers) ListPolicyPacks() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.org.policyPacks == nil {
			h.respondError(w, r, fmt.Errorf("policy-pack store not configured"), http.StatusServiceUnavailable)
			return
		}
		orgID := chi.URLParam(r, "id")
		list, err := h.org.policyPacks.List(r.Context(), orgID)
		if err != nil {
			h.respondError(w, r, fmt.Errorf("list policy packs: %w", err), http.StatusInternalServerError)
			return
		}
		if list == nil {
			list = []policystore.PackConfig{}
		}
		writeJSON(w, http.StatusOK, list)
	}
}

// RestoreID selects a disabled source instead of accepting client-supplied configuration.
type upsertPolicyPackBody struct {
	RestoreID json.RawMessage `json:"restore_id,omitempty"`
	PackID    string          `json:"pack_id"`
	Config    json.RawMessage `json:"config"`
	Enabled   *bool           `json:"enabled,omitempty"`
}

// decodeStrictJSON decodes exactly one JSON object from the request body,
// rejecting unknown fields (package-wide convention for admin mutation
// bodies) and any trailing data after the object.
func decodeStrictJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("trailing data after JSON object")
	}
	return nil
}

// validPackConfig reports whether a decoded config field carries a usable
// JSON document: present and not the literal null. Missing keys and explicit
// null both leave RawMessage in one of these two shapes.
func validPackConfig(config json.RawMessage) bool {
	trimmed := bytes.TrimSpace(config)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func parsePolicyOrg(value string) (uuid.UUID, error) {
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, errors.New("invalid organization")
	}
	return id, nil
}

func packWriteStatus(err error) int {
	switch {
	case errors.Is(err, errPackPrecondition):
		return http.StatusBadRequest
	case errors.Is(err, policystore.ErrPackExists), errors.Is(err, policystore.ErrPackRestoreUnavailable):
		return http.StatusPreconditionFailed
	case errors.Is(err, errPackWriteUnsupported):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

type policyPackRestorer interface {
	RestoreForOrg(context.Context, uuid.UUID, string, uuid.UUID) (policystore.PackConfig, error)
}

var _ policyPackRestorer = (*policystore.Store)(nil)

func (h *AdminHandlers) restorePolicyPack(w http.ResponseWriter, r *http.Request, org uuid.UUID, region string, body upsertPolicyPackBody) {
	conditions := r.Header.Values("If-None-Match")
	var id uuid.UUID
	if len(conditions) != 1 || conditions[0] != "*" || body.PackID != "" || body.Enabled != nil ||
		body.Config != nil || json.Unmarshal(body.RestoreID, &id) != nil || id == uuid.Nil {
		h.respondError(w, r, errors.New("expected only a restore_id UUID and If-None-Match: *"), http.StatusBadRequest)
		return
	}
	store, ok := h.org.policyPacks.(policyPackRestorer)
	if !ok {
		h.respondError(w, r, errPackWriteUnsupported, http.StatusServiceUnavailable)
		return
	}
	out, err := store.RestoreForOrg(r.Context(), org, region, id)
	if err != nil {
		h.respondError(w, r, err, packWriteStatus(err))
		return
	}
	h.auditLogActionWithCtx(r.Context(), r, "restore", "policy_pack",
		fmt.Sprintf("org=%s region=%s source=%s id=%s", org, region, id, out.ID))
	writeJSON(w, http.StatusOK, out)
}

// UpsertPolicyPack handles PUT /api/organizations/{id}/policy-packs/{region}.
func (h *AdminHandlers) UpsertPolicyPack() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.org.policyPacks == nil {
			h.respondError(w, r, fmt.Errorf("policy-pack store not configured"), http.StatusServiceUnavailable)
			return
		}
		orgID := chi.URLParam(r, "id")
		region := chi.URLParam(r, "region")

		if len(r.Header.Values("If-Match")) != 0 {
			h.respondError(w, r, errors.New("If-Match is unsupported for regional writes"), http.StatusBadRequest)
			return
		}
		if !policystore.IsValidRegion(region) {
			h.respondError(w, r, fmt.Errorf("invalid region %q (valid: SG, IN, ID, JP)", region), http.StatusBadRequest)
			return
		}

		var body upsertPolicyPackBody
		if err := decodeStrictJSON(r, &body); err != nil {
			h.respondError(w, r, fmt.Errorf("invalid request body: %w", err), http.StatusBadRequest)
			return
		}
		orgUUID, err := parsePolicyOrg(orgID)
		if err != nil {
			h.respondError(w, r, fmt.Errorf("invalid org id"), http.StatusBadRequest)
			return
		}

		if body.RestoreID != nil {
			h.restorePolicyPack(w, r, orgUUID, region, body)
			return
		}
		h.storePolicyPack(w, r, orgUUID, region, body)
	}
}

func (h *AdminHandlers) storePolicyPack(w http.ResponseWriter, r *http.Request, orgUUID uuid.UUID, region string, body upsertPolicyPackBody) {
	if !validPackConfig(body.Config) {
		h.respondError(w, r, fmt.Errorf("config is required and must be non-null JSON"), http.StatusBadRequest)
		return
	}
	if body.PackID == "" {
		body.PackID = defaultPackID(region)
	}

	enabled := body.Enabled == nil || *body.Enabled

	out, err := savePolicyPack(r, h.org.policyPacks, policystore.PackConfig{
		OrgID:   &orgUUID,
		Region:  region,
		PackID:  body.PackID,
		Config:  body.Config,
		Enabled: enabled,
	})
	if err != nil {
		h.respondError(w, r, fmt.Errorf("save policy pack: %w", err), packWriteStatus(err))
		return
	}

	h.auditLogActionWithCtx(r.Context(), r, "upsert", "policy_pack",
		fmt.Sprintf("org=%s region=%s pack=%s", orgUUID, region, body.PackID))

	writeJSON(w, http.StatusOK, out)
}

type policyPackConditionalDeleter interface {
	DeleteForOrgAt(context.Context, uuid.UUID, uuid.UUID, time.Time) (bool, error)
}

var _ policyPackConditionalDeleter = (*policystore.Store)(nil)

func packDeleteTime(values []string) (time.Time, error) {
	invalid := errors.New("expected one If-Match with quoted UTC updated_at")
	if len(values) != 1 || len(values[0]) < 2 {
		return time.Time{}, invalid
	}
	tag := values[0]
	at, err := time.Parse(time.RFC3339Nano, tag[1:len(tag)-1])
	if err != nil || at.IsZero() || at.Nanosecond()%1000 != 0 || tag != `"`+at.UTC().Format(time.RFC3339Nano)+`"` {
		return time.Time{}, invalid
	}
	return at, nil
}

func disablePolicyPack(r *http.Request, store PolicyPackStore, orgID, id uuid.UUID) (int, error) {
	if len(r.Header.Values("If-None-Match")) != 0 {
		return http.StatusBadRequest, errors.New("If-None-Match is unsupported for disable")
	}
	if tags := r.Header.Values("If-Match"); len(tags) > 0 {
		at, err := packDeleteTime(tags)
		if err != nil {
			return http.StatusBadRequest, err
		}
		conditional, ok := store.(policyPackConditionalDeleter)
		if !ok {
			return http.StatusServiceUnavailable, errPackWriteUnsupported
		}
		deleted, err := conditional.DeleteForOrgAt(r.Context(), orgID, id, at)
		if err != nil {
			return http.StatusInternalServerError, fmt.Errorf("disable policy pack: %w", err)
		}
		if !deleted {
			return http.StatusPreconditionFailed, errors.New("active policy pack changed or unavailable")
		}
		return http.StatusOK, nil
	}
	scoped, ok := store.(scopedPolicyPackStore)
	if !ok {
		return http.StatusServiceUnavailable, errPackWriteUnsupported
	}
	deleted, err := scoped.DeleteForOrg(r.Context(), orgID, id)
	if err != nil {
		return http.StatusInternalServerError, fmt.Errorf("delete policy pack: %w", err)
	}
	if !deleted {
		return http.StatusNotFound, errors.New("active policy pack not found")
	}
	return http.StatusOK, nil
}

// DeletePolicyPack handles DELETE /api/organizations/{id}/policy-packs/{packID}.
func (h *AdminHandlers) DeletePolicyPack() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.org.policyPacks == nil {
			h.respondError(w, r, fmt.Errorf("policy-pack store not configured"), http.StatusServiceUnavailable)
			return
		}
		packID := chi.URLParam(r, "packID")
		id, err := uuid.Parse(packID)
		if err != nil {
			h.respondError(w, r, fmt.Errorf("invalid pack id (must be UUID)"), http.StatusBadRequest)
			return
		}
		orgID, err := parsePolicyOrg(chi.URLParam(r, "id"))
		if err != nil {
			h.respondError(w, r, fmt.Errorf("invalid org id"), http.StatusBadRequest)
			return
		}
		if status, err := disablePolicyPack(r, h.org.policyPacks, orgID, id); err != nil {
			h.respondError(w, r, err, status)
			return
		}
		h.auditLogActionWithCtx(r.Context(), r, "delete", "policy_pack", fmt.Sprintf("org=%s id=%s", orgID, id))
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

// GetOrgResidency handles GET /api/organizations/{id}/residency.
func (h *AdminHandlers) GetOrgResidency() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.org.residency == nil {
			h.respondError(w, r, fmt.Errorf("org residency store not configured"), http.StatusServiceUnavailable)
			return
		}
		orgID := chi.URLParam(r, "id")
		region, err := h.org.residency.GetOrgResidencyRegion(r.Context(), orgID)
		if err != nil {
			h.respondError(w, r, fmt.Errorf("get residency: %w", err), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{
			"org_id":           orgID,
			"residency_region": region,
		})
	}
}

func readResidencySelection(r io.Reader) (string, error) {
	type selection struct {
		Region *string `json:"residency_region"`
	}
	// An omitted field clears the selection for legacy clients. Explicit null is invalid.
	body := &selection{Region: new(string)}
	err := jsonv2.UnmarshalRead(r, &body, jsonv2.RejectUnknownMembers(true))
	if err != nil || body == nil || body.Region == nil {
		return "", errors.New("invalid request body")
	}
	return *body.Region, nil
}

// UpdateOrgResidency handles PUT /api/organizations/{id}/residency.
// Body: {"residency_region": "SG"}  (empty string clears enforcement)
// Unknown fields are rejected (e.g. a typo'd {"region":"SG"} must not be
// silently decoded as an empty-region clear).
func (h *AdminHandlers) UpdateOrgResidency() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.org.residency == nil {
			h.respondError(w, r, fmt.Errorf("org residency store not configured"), http.StatusServiceUnavailable)
			return
		}
		orgID := chi.URLParam(r, "id")
		region, err := readResidencySelection(r.Body)
		if err != nil {
			h.respondError(w, r, err, http.StatusBadRequest)
			return
		}
		if region != "" && !policystore.IsValidRegion(region) {
			h.respondError(w, r, fmt.Errorf("invalid residency_region %q (valid: SG, IN, ID, JP, or empty)", region), http.StatusBadRequest)
			return
		}
		if err := h.org.residency.UpdateOrgResidencyRegion(r.Context(), orgID, region); err != nil {
			h.respondError(w, r, fmt.Errorf("update residency: %w", err), http.StatusInternalServerError)
			return
		}
		h.auditLogActionWithCtx(r.Context(), r, "update", "org_residency",
			fmt.Sprintf("org=%s region=%s", orgID, region))
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

// defaultPackID returns the canonical pack id for a region.
func defaultPackID(region string) string {
	switch region {
	case "SG":
		return "sg_pdpa_mas"
	case "IN":
		return "in_dpdp_rbi"
	case "ID":
		return "id_pdp"
	case "JP":
		return "jp_appi"
	default:
		return ""
	}
}
