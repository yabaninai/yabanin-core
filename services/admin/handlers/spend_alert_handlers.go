package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/clientip"
)

type spendAlertAuditedStore interface {
	UpdateOrgSpendAlertSettingsAudited(context.Context, string, *float64, *string, adminstore.AuditLogEntryRecord) error
}

// GetOrgSpendAlertSettings handles GET /api/organizations/{id}/spend-alert.
// Returns per-org spend alert threshold, webhook, last alert time, and today's spend.
func (h *AdminHandlers) GetOrgSpendAlertSettings() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}
		orgID := chi.URLParam(r, "id")
		rs, err := h.store.GetOrgSpendAlertSettings(r.Context(), orgID)
		if err != nil {
			if errors.Is(err, adminstore.ErrNotFound) {
				h.respondError(w, r, errors.New("organization not found"), http.StatusNotFound)
				return
			}
			h.respondError(w, r, fmt.Errorf("spend alert settings: %w", err), http.StatusInternalServerError)
			return
		}
		payload, err := json.Marshal(rs)
		if err != nil {
			h.respondError(w, r, fmt.Errorf("encode spend alert settings: %w", err), http.StatusInternalServerError)
			return
		}
		writeJSONPayload(w, http.StatusOK, payload)
	}
}

// UpdateOrgSpendAlertSettings handles PATCH /api/organizations/{id}/spend-alert.
// Body: {"threshold_usd": 50.0, "webhook_url": "https://hooks.slack.com/..."}
// Set threshold_usd to null to disable alerts.
func (h *AdminHandlers) UpdateOrgSpendAlertSettings() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}
		orgID := chi.URLParam(r, "id")

		threshold, webhookURL, err := parseSpendAlertPatch(r.Body)
		if err != nil {
			h.respondError(w, r, err, http.StatusBadRequest)
			return
		}

		store, ok := h.store.(spendAlertAuditedStore)
		if !ok {
			h.respondError(w, r, errors.New("spend alert journal unavailable"), http.StatusNotImplemented)
			return
		}
		record := adminstore.AuditLogEntryRecord{
			ID: generateID(), Action: "update", Resource: "org_spend_alert_settings",
			Details: "org=" + orgID, AdminID: adminIDFromContext(r), AdminName: adminNameFromContext(r),
			IPAddress: clientip.Extract(r.RemoteAddr, r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Real-IP"), h.trustedProxies),
			CreatedAt: time.Now().UTC(), Reason: strings.TrimSpace(r.Header.Get(auditReasonHeader)),
		}
		if err := store.UpdateOrgSpendAlertSettingsAudited(r.Context(), orgID, threshold, webhookURL, record); err != nil {
			if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, adminstore.ErrNotFound) {
				h.respondError(w, r, fmt.Errorf("organization not found"), http.StatusNotFound)
				return
			}
			h.respondError(w, r, errors.New("update spend alert settings failed"), http.StatusInternalServerError)
			return
		}

		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}
}

const maxSpendAlertThresholdUSD = "9999999999.99"

const maxSpendAlertThresholdNumberBytes = 128

func parseSpendAlertPatch(body io.Reader) (*float64, *string, error) {
	var req struct {
		ThresholdUSD json.RawMessage `json:"threshold_usd"`
		WebhookURL   json.RawMessage `json:"webhook_url"`
	}
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		return nil, nil, fmt.Errorf("invalid request body")
	}
	threshold, ok := parseSpendAlertThreshold(req.ThresholdUSD)
	if !ok {
		return nil, nil, spendAlertThresholdError(req.ThresholdUSD)
	}
	if len(req.WebhookURL) == 0 {
		return nil, nil, fmt.Errorf("webhook_url is required (null clears the webhook)")
	}
	if string(req.WebhookURL) == "null" {
		return threshold, nil, nil
	}
	var webhook string
	if err := json.Unmarshal(req.WebhookURL, &webhook); err != nil {
		return nil, nil, fmt.Errorf("webhook_url must be a string or null")
	}
	return threshold, &webhook, nil
}

func parseSpendAlertThreshold(raw json.RawMessage) (*float64, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	if string(raw) == "null" {
		return nil, true
	}
	// Keep decimal/exponent parsing bounded before constructing big integers.
	if len(raw) > maxSpendAlertThresholdNumberBytes || !spendAlertExponentInRange(string(raw)) {
		return nil, false
	}
	value, ok := new(big.Rat).SetString(string(raw))
	if !ok || value.Sign() <= 0 {
		return nil, false
	}
	maximum := big.NewRat(999999999999, 100)
	if value.Cmp(maximum) > 0 {
		return nil, false
	}
	centValue := new(big.Rat).Mul(value, big.NewRat(100, 1))
	cents, remainder := new(big.Int), new(big.Int)
	cents.QuoRem(centValue.Num(), centValue.Denom(), remainder)
	// PostgreSQL numeric rounds positive half-cent values away from zero.
	if remainder.Lsh(remainder, 1).Cmp(centValue.Denom()) >= 0 {
		cents.Add(cents, big.NewInt(1))
	}
	if cents.Sign() == 0 {
		return nil, false
	}
	parsed := float64(cents.Int64()) / 100
	return &parsed, true
}

func spendAlertExponentInRange(number string) bool {
	index := strings.IndexAny(number, "eE")
	if index < 0 {
		return true
	}
	exponent := strings.TrimLeft(number[index+1:], "+-")
	exponent = strings.TrimLeft(exponent, "0")
	if len(exponent) > 3 {
		return false
	}
	value, err := strconv.ParseInt(number[index+1:], 10, 16)
	return err == nil && value >= -128 && value <= 128
}

func spendAlertThresholdError(raw json.RawMessage) error {
	if len(raw) == 0 {
		return fmt.Errorf("threshold_usd is required (null disables the alert)")
	}
	return fmt.Errorf("threshold_usd must be at least 0.005 and no greater than %s, or null to disable", maxSpendAlertThresholdUSD)
}
