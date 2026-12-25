package handlers

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

func TestSavedDimensionalReportInvalidStoredDefinitionIsConflict(t *testing.T) {
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/admin/dimensions/report-presets", nil)
	w := httptest.NewRecorder()
	new(AdminHandlers).writeDimensionalReportPresetError(w, r, adminstore.ErrInvalidStoredDimensionalReport)
	require.Equal(t, http.StatusConflict, w.Code)
	require.JSONEq(t, `{"error":"saved report definition is invalid; save a replacement"}`, w.Body.String())
}

const reportHTTPFixture = `{"request_id":"same-request","from":"2026-12-01T00:00:00.000000001Z","to":"2026-12-02T00:00:00Z"}`

func TestSavedDimensionalReportRejectsQueryOverrides(t *testing.T) {
	const org = "11111111-1111-1111-1111-111111111111"
	for _, tc := range []struct{ method, query string }{
		{http.MethodGet, "&tenant_id=other"},
		{http.MethodGet, "&request_id=other"},
		{http.MethodGet, "&from=2026-12-02T00:00:00Z"},
		{http.MethodGet, "&org_id=" + org},
		{http.MethodGet, "&page=1000001"},
		{http.MethodPut, "&page=2"},
	} {
		t.Run(tc.method+tc.query, func(t *testing.T) {
			values, err := url.ParseQuery("org_id=" + org + tc.query)
			require.NoError(t, err)
			_, _, err = parseDimensionalReportPresetTarget(values, tc.method)
			require.Error(t, err)
		})
	}
}

func TestSavedDimensionalReportStrictWriteBody(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"scope injection", strings.Replace(reportHTTPFixture, "{", `{"tenant_id":"other",`, 1)},
		{"duplicate request", strings.Replace(reportHTTPFixture, "{", `{"request_id":"other",`, 1)},
		{"trailing object", reportHTTPFixture + `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/", strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			new(AdminHandlers).saveDimensionalReportPreset(w, r, nil, "")
			require.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}
