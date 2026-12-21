package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

const (
	latencyTestPath = "/api/analytics/latency/distribution"
	latencyTestOrg  = "00000000-0000-4000-8000-000000000008"
	latencyTestFrom = "2026-09-01T00:00:00Z"
	latencyTestTo   = "2026-09-08T00:00:00Z"
	latencyTestSpec = "org_id=" + latencyTestOrg + "&from=" + latencyTestFrom + "&to=" + latencyTestTo
)

// latencyStubStore serves a fixed distribution and counts the reads.
type latencyStubStore struct {
	*mockStore
	result *adminstore.LatencyDistribution
	err    error
	calls  int
}

func (s *latencyStubStore) ReadLatencyDistribution(context.Context, adminstore.LatencyDistributionQuery) (*adminstore.LatencyDistribution, error) {
	s.calls++
	return s.result, s.err
}

func newLatencyStubStore() *latencyStubStore {
	upper, median := int32(25), 12.5
	return &latencyStubStore{mockStore: newMockStore(), result: &adminstore.LatencyDistribution{
		Query: adminstore.LatencyDistributionScope{
			OrgID: latencyTestOrg,
			From:  time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
			To:    time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC),
		},
		Buckets: []adminstore.LatencyBucket{
			{LowerMs: 0, UpperMs: &upper, Count: 3},
			{LowerMs: 60000, Count: 1},
		},
		TotalRequests:    5,
		P50Ms:            &median,
		PercentileMethod: "linear_within_bucket",
		Coverage: adminstore.LatencyDistributionCoverage{
			KnownDurationRequests: 4, UnknownDurationRequests: 1,
			Population: "retained_matching_rows",
		},
	}}
}

// latencyRouter mounts the analytics group over store, the way SetupRouter does.
func latencyRouter(t *testing.T, store StoreInterface) http.Handler {
	t.Helper()
	h := New(store, "", "", []string{})
	t.Cleanup(h.Stop)
	router := chi.NewRouter()
	h.mountAnalytics(router)
	return router
}

func latencyRequest(h http.Handler, query string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, sessionRequest("root", true, latencyTestPath+"?"+query))
	return rec
}

func TestLatencyDistributionRejectsWideWindow(t *testing.T) {
	store := newLatencyStubStore()
	router := latencyRouter(t, store)

	rec := latencyRequest(router, strings.Replace(latencyTestSpec, latencyTestTo, "2026-12-03T00:00:00.000000001Z", 1))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "range_too_large")
	require.Zero(t, store.calls)

	// Exactly 93 days is inside the bound.
	rec = latencyRequest(router, strings.Replace(latencyTestSpec, latencyTestTo, "2026-12-03T00:00:00Z", 1))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, store.calls)
}

func TestLatencyDistributionServesLiteralWireShape(t *testing.T) {
	store := newLatencyStubStore()
	router := latencyRouter(t, store)

	rec := latencyRequest(router, latencyTestSpec+"&filter=model+%3D+gpt-4o")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	require.Equal(t, 1, store.calls)

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, []any{
		map[string]any{"lower_ms": float64(0), "upper_ms": float64(25), "count": float64(3)},
		map[string]any{"lower_ms": float64(60000), "upper_ms": nil, "count": float64(1)},
	}, body["buckets"])
	require.InDelta(t, 5, body["total_requests"], 0)
	require.InDelta(t, 12.5, body["p50_ms"], 0)
	// A percentile with no estimate and late rows without a measurement are
	// explicit JSON nulls, never zeros.
	require.Contains(t, body, "p95_ms")
	require.Nil(t, body["p95_ms"])
	require.Contains(t, body, "p99_ms")
	require.Nil(t, body["p99_ms"])
	require.Equal(t, "linear_within_bucket", body["percentile_method"])
	require.Equal(t, map[string]any{
		"known_duration_requests":   float64(4),
		"unknown_duration_requests": float64(1),
		"sampled":                   false,
		"population":                "retained_matching_rows",
		"late_rows":                 nil,
	}, body["coverage"])
}

func TestLatencyDistributionQueryErrorsCarryTheirCode(t *testing.T) {
	router := latencyRouter(t, newLatencyStubStore())

	for _, tc := range []struct {
		name, query, code string
	}{
		{"missing org", "from=" + latencyTestFrom + "&to=" + latencyTestTo, "invalid_org"},
		{"non-uuid org", strings.Replace(latencyTestSpec, latencyTestOrg, "org-1", 1), "invalid_org"},
		{"reversed range", "org_id=" + latencyTestOrg + "&from=" + latencyTestTo + "&to=" + latencyTestFrom, "invalid_range"},
		{"unknown parameter", latencyTestSpec + "&metrics=requests", "invalid_parameter"},
		{"tool predicate", latencyTestSpec + "&filter=tool%20%3D%20web_search", "invalid_filter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := latencyRequest(router, tc.query)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var body map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.Equal(t, tc.code, body["code"], rec.Body.String())
			require.Contains(t, body["error"], tc.code)
		})
	}

	rec := latencyRequest(router, strings.Replace(latencyTestSpec, latencyTestOrg, "%zz", 1))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "invalid query string")
}

func TestLatencyDistributionStoreFailures(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		store := newLatencyStubStore()
		store.err = adminstore.ErrAnalyticsTimeout
		rec := latencyRequest(latencyRouter(t, store), latencyTestSpec)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.JSONEq(t, `{"error":"analytics_timeout","code":"analytics_timeout","message":"narrow the query"}`, rec.Body.String())
	})

	t.Run("storage error stays generic", func(t *testing.T) {
		store := newLatencyStubStore()
		store.err = errors.New("pq: relation request_logs is broken")
		rec := latencyRequest(latencyRouter(t, store), latencyTestSpec)
		require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
		require.NotContains(t, rec.Body.String(), "request_logs")
	})

	t.Run("store without the capability", func(t *testing.T) {
		rec := latencyRequest(latencyRouter(t, newMockStore()), latencyTestSpec)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "latency distribution unavailable")
	})
}

func TestLatencyDistributionSharesTheAnalyticsReadGrant(t *testing.T) {
	const other = "00000000-0000-4000-8000-000000000009"
	store := newLatencyStubStore()
	store.orgMembers["admin-1/"+latencyTestOrg] = &adminstore.OrgMembership{UserID: "admin-1", OrgID: latencyTestOrg, Role: adminstore.RoleReader}
	store.orgMembers["admin-1/"+other] = &adminstore.OrgMembership{UserID: "admin-1", OrgID: other, Role: adminstore.RolePartner}
	key := sessionKey()
	h := New(store, key, "", nil)
	t.Cleanup(h.Stop)
	router := h.SetupRouter()

	serve := func(cookie *http.Cookie, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, path, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	member := makeSessionCookie(false, key)

	// A reader of the org reads its own distribution.
	rec := serve(member, latencyTestPath+"?"+latencyTestSpec)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, 1, store.calls)

	// A partner holds no analytics.read: 403 before the store is consulted.
	rec = serve(member, latencyTestPath+"?"+strings.Replace(latencyTestSpec, latencyTestOrg, other, 1))
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// Another org and an anonymous caller are denied exactly like the
	// sibling analytics read.
	foreign := latencyTestPath + "?org_id=11111111-1111-4111-8111-111111111111&from=" + latencyTestFrom + "&to=" + latencyTestTo
	sibling := "/api/analytics/query?org_id=11111111-1111-4111-8111-111111111111&from=" + latencyTestFrom + "&to=" + latencyTestTo + "&metrics=requests"
	require.Equal(t, http.StatusForbidden, serve(member, sibling).Code)
	require.Equal(t, http.StatusForbidden, serve(member, foreign).Code)
	require.Equal(t, http.StatusUnauthorized, serve(nil, sibling).Code)
	require.Equal(t, http.StatusUnauthorized, serve(nil, foreign).Code)
	require.Equal(t, 1, store.calls, "denied requests never reach the store")
}
