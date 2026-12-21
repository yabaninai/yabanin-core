package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminauth"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

// The handler gates, validates and passes the window through; bucket
// arithmetic and coverage live in pkg/adminstore.

const (
	errorsRetriesPath    = "/api/analytics/errors-retries"
	errorsRetriesMine    = "35125981-77b5-41ab-8aa6-8bb1a55ceed1"
	errorsRetriesOther   = "35125981-77b5-41ab-8aa6-8bb1a55ceed2"
	errorsRetriesTestKey = "errors-retries-session-test-key"
	errorsRetriesWindow  = "&from=2026-09-01T00:00:00Z&to=2026-09-01T02:00:00Z"
)

type errorsRetriesTestStore struct {
	*mockStore
	series *adminstore.ErrorsRetriesSeries
	err    error
	calls  int
	got    adminstore.ErrorsRetriesQuery
}

func (s *errorsRetriesTestStore) QueryErrorsRetries(_ context.Context, q adminstore.ErrorsRetriesQuery) (*adminstore.ErrorsRetriesSeries, error) {
	s.calls++
	s.got = q
	return s.series, s.err
}

func newErrorsRetriesTestStore() *errorsRetriesTestStore {
	return &errorsRetriesTestStore{mockStore: newMockStore()}
}

func TestErrorsRetriesMountedValidationAndScope(t *testing.T) {
	st := newErrorsRetriesTestStore()
	st.orgMembers["admin-1/"+errorsRetriesMine] = &adminstore.OrgMembership{
		UserID: "admin-1", OrgID: errorsRetriesMine, Role: adminstore.RoleReader,
	}
	h := New(st, errorsRetriesTestKey, "", nil)
	t.Cleanup(h.Stop)
	router := h.SetupRouter()
	for _, tc := range []struct {
		name, query string
		cookie      *http.Cookie
		status      int
	}{
		{"session required", "?org_id=" + errorsRetriesMine + errorsRetriesWindow, nil, http.StatusUnauthorized},
		{"foreign query overrides own header", "?org_id=" + errorsRetriesOther + errorsRetriesWindow, makeSessionCookie(false, errorsRetriesTestKey), http.StatusForbidden},
		{"root still needs explicit org", "?from=2026-09-01T00:00:00Z&to=2026-09-01T02:00:00Z", makeSessionCookie(true, errorsRetriesTestKey), http.StatusBadRequest},
		{"malformed org", "?org_id=not-a-uuid" + errorsRetriesWindow, makeSessionCookie(true, errorsRetriesTestKey), http.StatusBadRequest},
		{"unsupported interval", "?org_id=" + errorsRetriesMine + errorsRetriesWindow + "&interval=1m", makeSessionCookie(false, errorsRetriesTestKey), http.StatusBadRequest},
		{"reversed window", "?org_id=" + errorsRetriesMine + "&from=2026-09-01T02:00:00Z&to=2026-09-01T00:00:00Z", makeSessionCookie(false, errorsRetriesTestKey), http.StatusBadRequest},
		{"window over 90 days", "?org_id=" + errorsRetriesMine + "&from=2026-01-01T00:00:00Z&to=2026-09-01T00:00:00Z", makeSessionCookie(false, errorsRetriesTestKey), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, errorsRetriesPath+tc.query, nil)
			req.Header.Set(OrgHeader, errorsRetriesMine)
			if tc.cookie != nil {
				req.AddCookie(tc.cookie)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
		})
	}
	require.Zero(t, st.calls, "a refused request never reaches the store")
}

func TestErrorsRetriesMemberWithoutPermissionIsRefused(t *testing.T) {
	st := newErrorsRetriesTestStore()
	st.orgMembers["admin-1/"+errorsRetriesMine] = &adminstore.OrgMembership{
		UserID: "admin-1", OrgID: errorsRetriesMine, Role: adminstore.RolePartner,
	}
	h := New(st, errorsRetriesTestKey, "", nil)
	t.Cleanup(h.Stop)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, errorsRetriesPath+"?org_id="+errorsRetriesMine+errorsRetriesWindow, nil)
	req.Header.Set(OrgHeader, errorsRetriesMine)
	req.AddCookie(makeSessionCookie(false, errorsRetriesTestKey))
	rec := httptest.NewRecorder()

	h.SetupRouter().ServeHTTP(rec, req)

	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Zero(t, st.calls)
}

func sampleErrorsRetriesSeries() *adminstore.ErrorsRetriesSeries {
	return &adminstore.ErrorsRetriesSeries{
		OrgID: errorsRetriesMine, From: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
		To: time.Date(2026, 9, 1, 2, 0, 0, 0, time.UTC), IntervalSeconds: 3600,
		Buckets: []adminstore.ErrorsRetriesBucket{
			{
				From: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 9, 1, 1, 0, 0, 0, time.UTC),
				Requests: 5, Errors: adminstore.TerminalStatusErrors{HTTP429: 1, HTTP4xx: 2, HTTP5xx: 1},
				Coverage: adminstore.ErrorsRetriesCoverage{
					RowsWithoutRecordedRetries: 5, LateRows: 1, RowsWithoutArrivalTime: 3, UnattributedRows: 1,
				},
			},
			{From: time.Date(2026, 9, 1, 1, 0, 0, 0, time.UTC), To: time.Date(2026, 9, 1, 2, 0, 0, 0, time.UTC)},
		},
	}
}

func serveErrorsRetries(t *testing.T, h *AdminHandlers, isRoot bool, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, errorsRetriesPath+query, nil)
	ctx := context.WithValue(req.Context(), adminauth.ContextKeyUserID{}, "admin-1")
	ctx = context.WithValue(ctx, adminauth.ContextKeyIsRoot{}, isRoot)
	rec := httptest.NewRecorder()
	h.apiErrorsRetries().ServeHTTP(rec, req.WithContext(ctx))
	return rec
}

func TestErrorsRetriesReturnsStoreSeries(t *testing.T) {
	st := newErrorsRetriesTestStore()
	st.series = sampleErrorsRetriesSeries()
	h := &AdminHandlers{store: st}

	rec := serveErrorsRetries(t, h, true, "?org_id="+errorsRetriesMine+errorsRetriesWindow)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	const want = `{"org_id":"35125981-77b5-41ab-8aa6-8bb1a55ceed1","from":"2026-09-01T00:00:00Z","to":"2026-09-01T02:00:00Z",` +
		`"interval_seconds":3600,"buckets":[` +
		`{"from":"2026-09-01T00:00:00Z","to":"2026-09-01T01:00:00Z","requests":5,"errors":{"429":1,"4xx":2,"5xx":1},"retries":null,` +
		`"coverage":{"rows_without_recorded_retries":5,"late_rows":1,"rows_without_arrival_time":3,"unattributed_rows":1}},` +
		`{"from":"2026-09-01T01:00:00Z","to":"2026-09-01T02:00:00Z","requests":0,"errors":{"429":0,"4xx":0,"5xx":0},"retries":null,` +
		`"coverage":{"rows_without_recorded_retries":0,"late_rows":0,"rows_without_arrival_time":0,"unattributed_rows":0}}]}`
	require.JSONEq(t, want, rec.Body.String())

	require.Equal(t, 1, st.calls)
	require.Equal(t, errorsRetriesMine, st.got.OrgID, "the store reads exactly the org the request named")
	require.True(t, st.got.From.Equal(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)), "from = %v", st.got.From)
	require.True(t, st.got.To.Equal(time.Date(2026, 9, 1, 2, 0, 0, 0, time.UTC)), "to = %v", st.got.To)
	require.Equal(t, time.Hour, st.got.Interval)

	rec = serveErrorsRetries(t, h, true, "?org_id="+errorsRetriesMine+errorsRetriesWindow+"&interval=1d")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 24*time.Hour, st.got.Interval, "the requested bucket width reaches the store")
}

func TestErrorsRetriesStoreFailures(t *testing.T) {
	st := newErrorsRetriesTestStore()
	h := &AdminHandlers{store: st}
	query := "?org_id=" + errorsRetriesMine + errorsRetriesWindow

	st.err = adminstore.ErrAnalyticsTimeout
	rec := serveErrorsRetries(t, h, true, query)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"error":"analytics_timeout","code":"analytics_timeout","message":"narrow the query"}`, rec.Body.String())

	st.err = errors.New("pq: relation request_logs does not exist")
	rec = serveErrorsRetries(t, h, true, query)
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"error":"internal server error"}`, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "request_logs", "storage errors stay in the log")

	rec = serveErrorsRetries(t, h, true, "?org_id="+errorsRetriesMine)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, 2, st.calls, "an incomplete window is refused before the store")

	rec = serveErrorsRetries(t, &AdminHandlers{store: newMockStore()}, true, query)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "a store without the capability is unavailable, not a panic")
	require.Equal(t, http.StatusInternalServerError, serveErrorsRetries(t, &AdminHandlers{}, true, query).Code)
}

func TestErrorsRetriesMemberSeriesStaysInOwnOrg(t *testing.T) {
	st := newErrorsRetriesTestStore()
	st.series = sampleErrorsRetriesSeries()
	st.orgMembers["admin-1/"+errorsRetriesMine] = &adminstore.OrgMembership{
		UserID: "admin-1", OrgID: errorsRetriesMine, Role: adminstore.RoleReader,
	}
	h := New(st, errorsRetriesTestKey, "", nil)
	t.Cleanup(h.Stop)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, errorsRetriesPath+"?org_id="+errorsRetriesMine+errorsRetriesWindow, nil)
	req.Header.Set(OrgHeader, errorsRetriesOther)
	req.AddCookie(makeSessionCookie(false, errorsRetriesTestKey))
	rec := httptest.NewRecorder()

	h.SetupRouter().ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body struct {
		OrgID string `json:"org_id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, errorsRetriesMine, body.OrgID, "the header's org never overrides the authorized query target")
	require.Equal(t, errorsRetriesMine, st.got.OrgID)
}
