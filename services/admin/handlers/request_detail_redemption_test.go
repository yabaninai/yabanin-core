package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

func TestDetailGrantDeniedVerdictDoesNotConsume(t *testing.T) {
	store := &detailSeamStore{mockStore: newMockStore()}
	h := New(store, "", "", nil)
	t.Cleanup(h.Stop)
	token := issueExportGrant(t, h, `{"ttl_seconds":60,"org_id":"org-1","request_id":"req-1"}`)
	original := newContentAuthorizationEvaluator
	t.Cleanup(func() { newContentAuthorizationEvaluator = original })
	newContentAuthorizationEvaluator = func() contentAuthorizationEvaluator {
		return unavailableAuthzEvaluator{deny: pipeline.AuthorizationVerdict{Reason: "denied"}}
	}
	rec := runRootDetail(h, "/api/organizations/org-1/requests/req-1?payload_grant="+token)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Empty(t, store.callsSoFar())
	require.True(t, grantAlive(store.mockStore, token))
	require.NotNil(t, detailAuditRecord(store.mockStore, true, "content_denied"))
}

type failingDetailWriter struct{ *httptest.ResponseRecorder }

func (w failingDetailWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestDetailGrantWriteFailureIsFinalAndAudited(t *testing.T) {
	store := newMockStore()
	h := New(store, "", "", nil)
	t.Cleanup(h.Stop)
	token := issueExportGrant(t, h, `{"ttl_seconds":60,"org_id":"org-1","request_id":"req-1"}`)
	target := "/api/organizations/org-1/requests/req-1?payload_grant=" + token
	w := failingDetailWriter{httptest.NewRecorder()}
	wrapWithParams(h.apiOrgRequestDetail(), "/api/organizations/{id}/requests/{request_id}")(w, rootPayloadRequest(http.MethodGet, target, ""))
	require.False(t, grantAlive(store, token))
	require.NotNil(t, detailAuditRecord(store, false, "write_failed"))
	require.Nil(t, detailAuditRecord(store, false, "completed"))
	require.Equal(t, http.StatusForbidden, runRootDetail(h, target).Code)
}

type shortDetailWriter struct{ *httptest.ResponseRecorder }

func (w shortDetailWriter) Write(p []byte) (int, error) {
	return w.ResponseRecorder.Write(p[:len(p)/2])
}

func TestDetailGrantShortWriteAudit(t *testing.T) {
	store := newMockStore()
	h := New(store, "", "", nil)
	t.Cleanup(h.Stop)
	token := issueExportGrant(t, h, `{"ttl_seconds":60,"org_id":"org-1","request_id":"req-1"}`)
	target := "/api/organizations/org-1/requests/req-1?payload_grant=" + token
	w := shortDetailWriter{httptest.NewRecorder()}
	wrapWithParams(h.apiOrgRequestDetail(), "/api/organizations/{id}/requests/{request_id}")(w, rootPayloadRequest(http.MethodGet, target, ""))
	require.Equal(t, http.StatusOK, w.Code)
	require.NotEmpty(t, w.Body.String())
	require.False(t, grantAlive(store, token))
	record := detailAuditRecord(store, false, "write_failed")
	require.NotNil(t, record)
	var detail requestDetailAuditDetail
	require.NoError(t, json.Unmarshal([]byte(record.Details), &detail))
	require.Equal(t, requestDetailAuditDetail{OrgID: "org-1", RequestID: "req-1", Scope: adminstore.RequestPayloadScopeRead, Payload: true, Originals: false, Outcome: "write_failed", Rows: 0}, detail)
	require.Nil(t, detailAuditRecord(store, false, "completed"))
	require.Equal(t, http.StatusForbidden, runRootDetail(h, target).Code)
}

type errorDetailSnapshotStore struct {
	*retentionCompatStore
	err error
}

func (s *errorDetailSnapshotStore) GetRequestDetailOriginalsRow(context.Context, string, int64) (*adminstore.RequestDetail, error) {
	return nil, s.err
}

func TestDetailGrantSnapshotRetentionErrorDiffersFromRowNotFound(t *testing.T) {
	tests := []struct {
		name, outcome string
		err           error
		status        int
	}{
		{"retention lookup", "retention_unavailable", fmt.Errorf("snapshot: %w", fmt.Errorf("%w: %w", adminstore.ErrDetailRetentionUnavailable, adminstore.ErrNotFound)), http.StatusServiceUnavailable},
		{"row lookup", "row_not_found", fmt.Errorf("row: %w", adminstore.ErrNotFound), http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			on := true
			store := &errorDetailSnapshotStore{retentionCompatStore: &retentionCompatStore{mockStore: newMockStore(), retain: &on}, err: tt.err}
			h := New(store, "", "", nil)
			t.Cleanup(h.Stop)
			token := issueExportGrant(t, h, `{"ttl_seconds":60,"org_id":"org-1","request_id":"req-1","scope":"payload.read_originals"}`)
			rec := runRootDetail(h, "/api/organizations/org-1/requests/req-1?scope=payload.read_originals&payload_grant="+token)
			require.Equal(t, tt.status, rec.Code, rec.Body.String())
			require.True(t, grantAlive(store.mockStore, token))
			require.NotNil(t, detailAuditRecord(store.mockStore, true, tt.outcome))
			require.NotContains(t, rec.Body.String(), "upstream_request")
		})
	}
}

type disabledDetailSnapshotStore struct{ *retentionCompatStore }

func (s *disabledDetailSnapshotStore) GetRequestDetailOriginalsRow(context.Context, string, int64) (*adminstore.RequestDetail, error) {
	return nil, adminstore.ErrOriginalRetentionDisabled
}

func TestDetailGrantRetentionRecheckedAtSnapshot(t *testing.T) {
	on := true
	store := &disabledDetailSnapshotStore{&retentionCompatStore{mockStore: newMockStore(), retain: &on}}
	h := New(store, "", "", nil)
	t.Cleanup(h.Stop)
	token := issueExportGrant(t, h, `{"ttl_seconds":60,"org_id":"org-1","request_id":"req-1","scope":"payload.read_originals"}`)
	rec := runRootDetail(h, "/api/organizations/org-1/requests/req-1?scope=payload.read_originals&payload_grant="+token)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.True(t, grantAlive(store.mockStore, token))
	require.NotNil(t, detailAuditRecord(store.mockStore, true, "original_retention_disabled"))
}
