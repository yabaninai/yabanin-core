package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/reireirei/yabanin/pkg/adminauth"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

type spendAlertPatchStore struct {
	StoreInterface
	updateErr error
	calls     int
	threshold *float64
	webhook   *string
	record    adminstore.AuditLogEntryRecord
}

func (s *spendAlertPatchStore) UpdateOrgSpendAlertSettingsAudited(_ context.Context, _ string, threshold *float64, webhook *string, record adminstore.AuditLogEntryRecord) error {
	s.calls++
	s.threshold = threshold
	s.webhook = webhook
	s.record = record
	return s.updateErr
}

func TestSpendAlertAuditRecordUsesHeaderAndActor(t *testing.T) {
	store := &spendAlertPatchStore{}
	h := &AdminHandlers{store: store}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/", strings.NewReader(`{"threshold_usd":5,"webhook_url":null}`))
	req.Header.Set("X-Audit-Reason", "  maintenance  ")
	ctx := context.WithValue(req.Context(), adminauth.ContextKeyUserID{}, "operator-id")
	ctx = context.WithValue(ctx, adminauth.ContextKeyEmail{}, "operator@example.test")
	route := chi.NewRouteContext()
	route.URLParams.Add("id", "org-1")
	req = req.WithContext(context.WithValue(ctx, chi.RouteCtxKey, route))
	rw := httptest.NewRecorder()
	h.UpdateOrgSpendAlertSettings()(rw, req)
	require.Equal(t, http.StatusOK, rw.Code)
	require.Equal(t, 1, store.calls)
	require.Equal(t, "operator-id", store.record.AdminID)
	require.Equal(t, "operator@example.test", store.record.AdminName)
	require.Equal(t, "maintenance", store.record.Reason)
	require.Empty(t, h.auditLogBuffer)
}

func TestPreviousSessionTelemetryOmitsMutationReason(t *testing.T) {
	h := &AdminHandlers{logger: slog.New(slog.DiscardHandler)}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/", nil)
	req.Header.Set("X-Audit-Reason", "ordinary maintenance")
	h.auditPreviousSessionSecret(req, &adminauth.AdminSession{UserID: "operator-id", Email: "operator@example.test", IsRoot: true})
	require.Len(t, h.auditLogBuffer, 1)
	event := h.auditLogBuffer[0]
	require.Equal(t, "admin_session_previous_secret", event.Action)
	require.Equal(t, "session", event.Resource)
	require.Equal(t, "session validated with previous signing secret", event.Details)
	require.Equal(t, "operator-id", event.AdminID)
	require.Equal(t, "operator@example.test", event.AdminName)
	require.NotEmpty(t, event.ID)
	require.False(t, event.Timestamp.IsZero())
	require.Empty(t, event.Reason)
	require.Equal(t, "ordinary maintenance", req.Header.Get("X-Audit-Reason"))
}

func TestSpendAlertForwardsCompleteReasonToTransaction(t *testing.T) {
	store := &spendAlertPatchStore{}
	h := &AdminHandlers{store: store}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/", strings.NewReader(`{"threshold_usd":5,"webhook_url":null}`))
	reason := strings.Repeat("a", 512) + " ordinary trailing text"
	req.Header.Set("X-Audit-Reason", "  "+reason+"  ")
	route := chi.NewRouteContext()
	route.URLParams.Add("id", "org-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
	rw := httptest.NewRecorder()
	h.UpdateOrgSpendAlertSettings()(rw, req)
	require.Equal(t, http.StatusOK, rw.Code)
	require.Equal(t, reason, store.record.Reason)
}

func TestSpendAlertRefusesStoreWithoutTransactionalAudit(t *testing.T) {
	h := &AdminHandlers{store: &struct{ StoreInterface }{}}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/", strings.NewReader(`{"threshold_usd":5,"webhook_url":null}`))
	route := chi.NewRouteContext()
	route.URLParams.Add("id", "org-1")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
	rw := httptest.NewRecorder()
	h.UpdateOrgSpendAlertSettings()(rw, req)
	require.Equal(t, http.StatusNotImplemented, rw.Code)
	require.Empty(t, h.auditLogBuffer)
}

func (s *spendAlertPatchStore) InsertAuditLog(context.Context, string, string, string, string, string, string, string) error {
	return nil
}

func TestUpdateOrgSpendAlertSettingsPatchFields(t *testing.T) {
	tests := []struct {
		name          string
		body          string
		storeErr      error
		wantStatus    int
		wantCalls     int
		wantThreshold *float64
		wantWebhook   *string
		wantError     string
	}{
		{name: "threshold missing", body: `{"webhook_url":"https://example.test/hook"}`, wantStatus: http.StatusBadRequest, wantError: "threshold_usd", wantCalls: 0},
		{name: "webhook missing", body: `{"threshold_usd":5}`, wantStatus: http.StatusBadRequest, wantError: "webhook_url", wantCalls: 0},
		{name: "threshold null and webhook cleared", body: `{"threshold_usd":null,"webhook_url":null}`, wantStatus: http.StatusOK, wantCalls: 1},
		{name: "set full pair", body: `{"threshold_usd":5,"webhook_url":"https://example.test/hook"}`, wantStatus: http.StatusOK, wantCalls: 1, wantThreshold: floatPointer(5), wantWebhook: stringPointer("https://example.test/hook")},
		{name: "below half cent rounds to zero and is refused", body: `{"threshold_usd":0.004,"webhook_url":null}`, wantStatus: http.StatusBadRequest, wantError: "threshold_usd must be at least 0.005 and no greater than 9999999999.99, or null to disable", wantCalls: 0},
		{name: "just below half cent is refused", body: `{"threshold_usd":0.004999999999999999,"webhook_url":null}`, wantStatus: http.StatusBadRequest, wantError: "threshold_usd", wantCalls: 0},
		{name: "half cent rounds away from zero", body: `{"threshold_usd":0.005,"webhook_url":null}`, wantStatus: http.StatusOK, wantCalls: 1, wantThreshold: floatPointer(0.01)},
		{name: "just below cent half rounds down", body: `{"threshold_usd":0.014999999999999999,"webhook_url":null}`, wantStatus: http.StatusOK, wantCalls: 1, wantThreshold: floatPointer(0.01)},
		{name: "maximum precision boundary", body: `{"threshold_usd":9999999999.99,"webhook_url":null}`, wantStatus: http.StatusOK, wantCalls: 1, wantThreshold: floatPointer(9999999999.99)},
		{name: "valid just below maximum rounds to maximum", body: `{"threshold_usd":9999999999.986,"webhook_url":null}`, wantStatus: http.StatusOK, wantCalls: 1, wantThreshold: floatPointer(9999999999.99)},
		{name: "just above maximum rejected before rounding", body: `{"threshold_usd":9999999999.995,"webhook_url":null}`, wantStatus: http.StatusBadRequest, wantError: "threshold_usd", wantCalls: 0},
		{name: "above database limit", body: `{"threshold_usd":1e12,"webhook_url":"https://example.test/hook"}`, wantStatus: http.StatusBadRequest, wantError: "threshold_usd", wantCalls: 0},
		{name: "unreasonable exponent rejected", body: `{"threshold_usd":1e999999999999999999,"webhook_url":null}`, wantStatus: http.StatusBadRequest, wantError: "threshold_usd", wantCalls: 0},
		{name: "non-positive", body: `{"threshold_usd":0,"webhook_url":null}`, wantStatus: http.StatusBadRequest, wantError: "threshold_usd", wantCalls: 0},
		{name: "wrong webhook type", body: `{"threshold_usd":5,"webhook_url":5}`, wantStatus: http.StatusBadRequest, wantError: "webhook_url", wantCalls: 0},
		{name: "wrapped pgx no rows", body: `{"threshold_usd":5,"webhook_url":null}`, storeErr: errors.Join(errors.New("update failed"), pgx.ErrNoRows), wantStatus: http.StatusNotFound, wantCalls: 1},
		{name: "wrapped store not found", body: `{"threshold_usd":5,"webhook_url":null}`, storeErr: errors.Join(errors.New("update failed"), adminstore.ErrNotFound), wantStatus: http.StatusNotFound, wantCalls: 1},
		{name: "other store failure", body: `{"threshold_usd":5,"webhook_url":null}`, storeErr: errors.New("database unavailable"), wantStatus: http.StatusInternalServerError, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &spendAlertPatchStore{updateErr: tt.storeErr}
			h := &AdminHandlers{store: store}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/api/organizations/org-1/spend-alert", strings.NewReader(tt.body))
			routeCtx := chi.NewRouteContext()
			routeCtx.URLParams.Add("id", "org-1")
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))
			rw := httptest.NewRecorder()

			h.UpdateOrgSpendAlertSettings()(rw, req)

			require.Equal(t, tt.wantStatus, rw.Code)
			require.Equal(t, tt.wantCalls, store.calls)
			if tt.wantError != "" {
				require.Contains(t, rw.Body.String(), tt.wantError)
			}
			if tt.wantStatus == http.StatusOK {
				require.Equal(t, tt.wantThreshold, store.threshold)
				require.Equal(t, tt.wantWebhook, store.webhook)
			}
		})
	}
}

func floatPointer(value float64) *float64 { return &value }

func stringPointer(value string) *string { return &value }
