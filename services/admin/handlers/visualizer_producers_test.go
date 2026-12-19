package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminauth"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

type routingProvenanceStore struct{ *routingActualTestStore }

func (*routingProvenanceStore) GetRoutingMap(_ context.Context, orgID string) (*adminstore.RoutingMap, error) {
	return &adminstore.RoutingMap{OrgID: orgID, Models: []adminstore.RoutingMapModel{
		{ModelName: "requested", FallbackModel: strPtr("configured-only"), Enabled: true},
		{ModelName: "configured-only", Enabled: true},
	}}, nil
}

func TestRoutingActual_DoesNotReportConfiguredFallback(t *testing.T) {
	store := &routingProvenanceStore{&routingActualTestStore{
		mockStore: newMockStore(),
		actual: &adminstore.RoutingActual{
			Edges: []adminstore.RoutingActualEdge{
				{From: "requested", To: "served-a", Requests: 1, Share: 0.5},
				{From: "requested", To: "served-b", Requests: 1, Share: 0.5},
			},
			Coverage: adminstore.RoutingActualCoverage{
				TotalRequests: 3, AttributedRequests: 2, UnattributedRequests: 1, Share: 2.0 / 3.0,
			},
		},
	}}
	h := &AdminHandlers{store: store}

	code, configured := callView(t, h, "admin-root", true, "/api/routing/map?org_id=org-1")
	require.Equal(t, http.StatusOK, code)
	models, err := json.Marshal(configured["models"])
	require.NoError(t, err)
	require.Contains(t, string(models), `"fallback_model":"configured-only"`)

	code, recorded := callActualView(t, h, "admin-root", true, "/api/routing/actual?org_id=org-1&period=1h")
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, "org-1", store.gotOrg)
	require.Equal(t, time.Hour, store.gotFromTo[1].Sub(store.gotFromTo[0]))
	require.Len(t, recorded, 6)
	require.Equal(t, "org-1", recorded["org_id"])
	require.Equal(t, "1h", recorded["period"])
	require.Equal(t, store.gotFromTo[0].Format(time.RFC3339), recorded["from"])
	require.Equal(t, store.gotFromTo[1].Format(time.RFC3339), recorded["to"])
	require.Equal(t, []any{
		map[string]any{"from": "requested", "to": "served-a", "requests": 1.0, "share": 0.5},
		map[string]any{"from": "requested", "to": "served-b", "requests": 1.0, "share": 0.5},
	}, recorded["edges"])
	require.Equal(t, map[string]any{
		"total_requests": 3.0, "attributed_requests": 2.0, "unattributed_requests": 1.0, "share": 2.0 / 3.0,
	}, recorded["coverage"])
}

type inspectorFixtureRow struct {
	owner  string
	detail adminstore.RequestDetail
}

type inspectorProvenanceStore struct {
	*mockStore
	rows map[int64]inspectorFixtureRow
}

func (s *inspectorProvenanceStore) GetRequestDetail(ctx context.Context, orgID, requestID string) (*adminstore.RequestDetail, error) {
	// A legacy lookup can succeed while a selected sibling must not.
	return s.GetRequestDetailRowInCorrelation(ctx, orgID, requestID, 9007199254740993)
}

func (s *inspectorProvenanceStore) GetRequestDetailRowInCorrelation(ctx context.Context, orgID, requestID string, key int64) (*adminstore.RequestDetail, error) {
	row, ok := s.rows[key]
	access, _ := adminstore.RequestPayloadAccessFromContext(ctx)
	if !ok || row.detail.OrgID != orgID || row.detail.RequestID != requestID || row.owner != access.UserID {
		return nil, adminstore.ErrNotFound
	}
	return &row.detail, nil
}

func inspectorDetail(t *testing.T, h *AdminHandlers, user, key string) *httptest.ResponseRecorder {
	t.Helper()
	ctx := context.WithValue(t.Context(), adminauth.ContextKeyUserID{}, user)
	ctx = context.WithValue(ctx, adminauth.ContextKeyIsRoot{}, true)
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/organizations/org-1/requests/shared-inspector?row_key="+key, nil)
	rec := httptest.NewRecorder()
	wrapWithParams(h.apiOrgRequestDetail(), "/api/organizations/{id}/requests/{request_id}")(rec, req)
	return rec
}

func TestRequestInspector_ExactRowAndBlindMisses(t *testing.T) {
	store := &inspectorProvenanceStore{mockStore: newMockStore(), rows: map[int64]inspectorFixtureRow{
		9: {owner: "other-owner", detail: adminstore.RequestDetail{
			OrgID: "org-1", RequestID: "shared-inspector", ModelUsed: "hidden-model", TokensIn: 19,
			CreatedAt: json.RawMessage(`"2026-12-19T10:00:00Z"`), Response: json.RawMessage(`{"evidence":"hidden"}`),
		}},
		9007199254740993: {owner: "owner", detail: adminstore.RequestDetail{
			OrgID: "org-1", RequestID: "shared-inspector", ModelUsed: "picked-model", TokensIn: 7,
			CreatedAt: json.RawMessage(`"2026-12-19T10:00:00Z"`), Response: json.RawMessage(`{"v":1,"kind":"model_response","status":"complete","content":"picked"}`),
			ResponseView:        &adminstore.RequestResponseView{Status: "complete", Content: "picked"},
			ToolCalls:           []adminstore.RequestToolCall{{ToolName: "picked-tool"}},
			ToolCallInvocations: []adminstore.RequestToolCallInvocation{{Seq: 1, CallID: strPtr("picked-call"), ToolName: "picked-tool", Arguments: strPtr(`{"limit":7}`)}},
		}},
		10: {owner: "owner", detail: adminstore.RequestDetail{
			OrgID: "org-2", RequestID: "shared-inspector", ModelUsed: "foreign-model", TokensIn: 31,
			CreatedAt: json.RawMessage(`"2026-12-19T10:00:00Z"`), Response: json.RawMessage(`{"evidence":"foreign"}`),
		}},
	}}
	h := New(store, "", "", nil)
	t.Cleanup(h.Stop)

	picked := inspectorDetail(t, h, "owner", "9007199254740993")
	require.Equal(t, http.StatusOK, picked.Code, picked.Body.String())
	var detail adminstore.RequestDetail
	require.NoError(t, json.Unmarshal(picked.Body.Bytes(), &detail))
	require.Equal(t, "org-1", detail.OrgID)
	require.Equal(t, "shared-inspector", detail.RequestID)
	require.Equal(t, "picked-model", detail.ModelUsed)
	require.Equal(t, int64(7), detail.TokensIn)
	require.JSONEq(t, `{"v":1,"kind":"model_response","status":"complete","content":"picked"}`, string(detail.Response))
	require.Equal(t, &adminstore.RequestResponseView{Status: "complete", Content: "picked"}, detail.ResponseView)
	require.Equal(t, []adminstore.RequestToolCall{{ToolName: "picked-tool"}}, detail.ToolCalls)
	require.Equal(t, []adminstore.RequestToolCallInvocation{{Seq: 1, CallID: strPtr("picked-call"), ToolName: "picked-tool", Arguments: strPtr(`{"limit":7}`)}}, detail.ToolCallInvocations)

	for _, key := range []string{"9", "10", "11"} {
		miss := inspectorDetail(t, h, "owner", key)
		require.Equal(t, http.StatusNotFound, miss.Code, "key %s", key)
		require.JSONEq(t, `{"error":"not found"}`, miss.Body.String(), "key %s", key)
		require.Equal(t, "no-store", miss.Header().Get("Cache-Control"), "key %s", key)
	}
	sibling := inspectorDetail(t, h, "other-owner", "9")
	require.Equal(t, http.StatusOK, sibling.Code, sibling.Body.String())
	var siblingDetail adminstore.RequestDetail
	require.NoError(t, json.Unmarshal(sibling.Body.Bytes(), &siblingDetail))
	require.Equal(t, "hidden-model", siblingDetail.ModelUsed)
	require.Equal(t, int64(19), siblingDetail.TokensIn)
	require.JSONEq(t, `{"evidence":"hidden"}`, string(siblingDetail.Response))
}
