package handlers

// The request detail answer and the exported line carry the documented wire
// shape: every required key, the recorded timestamp as a JSON string, each
// stored sample whole JSON, each list an array. A row outside it is refused,
// never served as a plausible-looking fact.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

// requiredDetailKeys are in every detail answer.
var requiredDetailKeys = []string{
	"attempt_count", "cost_in_usd", "counterfactual_cost_usd", "created_at", "duration_ms",
	"first_token_ms", "home_region", "method", "model_requested", "model_used", "org_id",
	"request_id", "retry_count", "status_code", "tokens_in", "tokens_out",
	"tool_call_invocations", "tool_calls",
}

func assertDetailWireShape(t *testing.T, document []byte) {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(document, &fields), string(document))
	for _, key := range requiredDetailKeys {
		require.Contains(t, fields, key, "%s is missing from %s", key, document)
	}
	var createdAt string
	require.NoError(t, json.Unmarshal(fields["created_at"], &createdAt), string(document))
	require.Equal(t, "2026-11-12T10:00:00Z", createdAt, "created_at is the recorded timestamp text, never null or another scalar")
	for _, key := range []string{"tool_calls", "tool_call_invocations"} {
		require.NotEqual(t, "null", string(fields[key]), "%s is a list, never null", key)
	}
	for _, key := range []string{"response", "upstream_request", "upstream_response", "response_view"} {
		if raw, present := fields[key]; present {
			require.True(t, json.Valid(raw), "%s is not whole JSON: %s", key, raw)
		}
	}
}

func TestDetailAnswerCarriesTheDocumentedWireShape(t *testing.T) {
	store := &detailSeamStore{mockStore: newMockStore()}
	h := New(store, "", "", nil)
	t.Cleanup(h.Stop)
	const detail = "/api/organizations/org-1/requests/req-1"
	const export = "/api/organizations/org-1/requests/export?request_id=req-1"
	answers := map[string]*httptest.ResponseRecorder{
		"grant-audited detail": runRootDetail(h, detail+"?payload_grant="+issueExportGrant(t, h, disclosureIssueBody)),
		"metadata-only detail": runRootDetail(h, detail),
		"grant-audited export": runRootExport(h, export+"&payload_grant="+issueExportGrant(t, h, disclosureIssueBody)),
	}
	for name, rec := range answers {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			// An exported line is the same document, ended by a newline.
			assertDetailWireShape(t, []byte(strings.SplitN(rec.Body.String(), "\n", 2)[0]))
		})
	}
}

// unencodableRowStore streams one row whose stored response is cut off.
type unencodableRowStore struct{ *mockStore }

func (s *unencodableRowStore) StreamRequestExport(_ context.Context, f adminstore.RequestListFilters, _ adminstore.RequestPayloadAccess, _ int, emit func(*adminstore.RequestDetail) error) (int, error) {
	if err := emit(&adminstore.RequestDetail{RequestID: f.RequestID, OrgID: f.OrgID, Response: json.RawMessage(`{"truncated`)}); err != nil {
		return 1, err
	}
	return 1, nil
}

// A committed export that meets a row outside its wire shape ends under the
// error that is true of it — the store, not the byte cap — and no payload
// byte of that row leaves.
func TestExportEndsUnderStoreErrorForARowOutsideItsWireShape(t *testing.T) {
	store := &unencodableRowStore{mockStore: newMockStore()}
	h := New(store, "", "", nil)
	t.Cleanup(h.Stop)

	rec := runRootExport(h, "/api/organizations/org-1/requests/export?request_id=req-1")

	require.Equal(t, http.StatusOK, rec.Code, "the 200 was committed before the row was read")
	require.Equal(t, "store_error", rec.Header().Get("X-Export-Error"))
	require.Empty(t, rec.Body.String(), "nothing of the row was written")
}
