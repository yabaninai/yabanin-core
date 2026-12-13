package handlers

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

type cacheWindowRecorder struct {
	*mockStore
	calls    int
	org      string
	from, to time.Time
}

func (s *cacheWindowRecorder) GetCacheAnalytics(_ context.Context, org string, from, to time.Time) (*adminstore.CacheAnalytics, error) {
	s.calls++
	s.org, s.from, s.to = org, from, to
	return &adminstore.CacheAnalytics{}, nil
}

func TestCacheWindowBounds(t *testing.T) {
	cases := []struct {
		name, query string
		status      int
		from, to    string
	}{
		{"subnanosecond end", "?from=2024-03-03T11:00:00Z&to=2024-03-03T12:00:00.0000000008Z", 200, "2024-03-03T11:00:00Z", "2024-03-03T12:00:00.000000001Z"},
		{"subnanosecond start", "?from=2024-03-03T12:00:00.0000000008Z&to=2024-03-03T13:00:00Z", 200, "2024-03-03T12:00:00.000000001Z", "2024-03-03T13:00:00Z"},
		{"trailing zeros", "?from=2024-03-03T12:00:00.0000000000Z&to=2024-03-03T13:00:00.0000005000Z", 200, "2024-03-03T12:00:00Z", "2024-03-03T13:00:00.0000005Z"},
		{"offset", "?from=2024-03-03T13:00:00%2B01:00&to=2024-03-03T14:00:00%2B01:00", 200, "2024-03-03T12:00:00Z", "2024-03-03T13:00:00Z"},
		{"long future span allowed", "?from=2020-01-01T00:00:00Z&to=2099-01-01T00:00:00Z", 200, "2020-01-01T00:00:00Z", "2099-01-01T00:00:00Z"},
		{"invalid from", "?from=invalid", 400, "", ""},
		{"invalid to", "?to=invalid", 400, "", ""},
		{"empty from", "?from=", 400, "", ""},
		{"duplicate to", "?to=2024-03-03T12:00:00Z&to=bad", 400, "", ""},
		{"malformed query", "?from=2024-01-01T00:00:00Z;to=bad", 400, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spy := &cacheWindowRecorder{mockStore: newMockStore()}
			h := New(spy, "", "", nil)
			t.Cleanup(h.Stop)
			rec := serveHandlerWithParams(t, h.CacheAnalyticsHandler(), "/api/analytics/{org_id}/cache", http.MethodGet, "/api/analytics/org-1/cache"+tc.query, nil)
			require.Equal(t, tc.status, rec.Code)
			if tc.status != 200 {
				require.Zero(t, spy.calls)
				return
			}
			require.Equal(t, 1, spy.calls)
			require.Equal(t, "org-1", spy.org)
			from, err := time.Parse(time.RFC3339Nano, tc.from)
			require.NoError(t, err)
			to, err := time.Parse(time.RFC3339Nano, tc.to)
			require.NoError(t, err)
			require.True(t, spy.from.Equal(from), "from=%s", spy.from)
			require.True(t, spy.to.Equal(to), "to=%s", spy.to)
		})
	}
}

func TestCacheWindowDefaultsAndMembership(t *testing.T) {
	spy := &cacheWindowRecorder{mockStore: newMockStore()}
	h := New(spy, "", "", nil)
	t.Cleanup(h.Stop)
	get := func(query string) {
		rec := serveHandlerWithParams(t, h.CacheAnalyticsHandler(), "/api/analytics/{org_id}/cache", http.MethodGet, "/api/analytics/org-1/cache"+query, nil)
		require.Equal(t, http.StatusOK, rec.Code)
	}
	get("")
	require.WithinDuration(t, time.Now(), spy.to, time.Minute)
	require.Equal(t, 24*time.Hour, spy.to.Sub(spy.from))
	row := time.Date(2024, 3, 3, 12, 0, 0, 0, time.UTC)
	get("?from=2024-03-03T11:00:00Z&to=2024-03-03T12:00:00.0000000008Z")
	require.True(t, !row.Before(spy.from) && row.Before(spy.to), "noon belongs in the left window")
	get("?from=2024-03-03T12:00:00.0000000008Z&to=2024-03-03T13:00:00Z")
	require.False(t, !row.Before(spy.from) && row.Before(spy.to), "noon does not belong in the right window")
}
