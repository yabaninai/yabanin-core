package handlers

// CUI-06-07 window bounds at the handler layer: the spend window parser
// rejects a span above 366 days and an end in the future with 400 (wire
// behavior proven on the units-spend route), and the cost analytics handler
// bounds its days parameter to 366 and computes the window end in UTC. The
// unbounded span let a caller pull a year-plus ledger in one query and mix
// closed windows; a future `to` produced a window whose results can never
// stabilize.

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// costLastFrom/costLastTo capture the window the cost handler shipped to
// the store (the currenciesLastFrom pattern).
var (
	costLastFrom, costLastTo time.Time
)

func TestParseSpendWindow_Bounds(t *testing.T) {
	now := time.Now().UTC()

	t.Run("future end rejected", func(t *testing.T) {
		_, _, err := parseSpendWindow("", now.Add(time.Hour).Format(time.RFC3339))
		require.Error(t, err, "an end in the future must be rejected")
		assert.Contains(t, err.Error(), "future")
	})

	t.Run("span above 366 days rejected", func(t *testing.T) {
		to := now.Add(-time.Minute)
		from := to.Add(-367 * 24 * time.Hour)
		_, _, err := parseSpendWindow(from.Format(time.RFC3339), to.Format(time.RFC3339))
		require.Error(t, err, "a span above 366 days must be rejected")
		assert.Contains(t, err.Error(), "366")
	})

	t.Run("span of exactly 366 days accepted", func(t *testing.T) {
		to := now.Add(-time.Minute)
		from := to.Add(-366 * 24 * time.Hour)
		gotFrom, gotTo, err := parseSpendWindow(from.Format(time.RFC3339), to.Format(time.RFC3339))
		require.NoError(t, err)
		assert.WithinDuration(t, from, gotFrom, time.Second)
		assert.WithinDuration(t, to, gotTo, time.Second)
	})

	t.Run("past window accepted", func(t *testing.T) {
		to := now.Add(-24 * time.Hour)
		from := to.Add(-24 * time.Hour)
		gotFrom, gotTo, err := parseSpendWindow(from.Format(time.RFC3339), to.Format(time.RFC3339))
		require.NoError(t, err)
		assert.WithinDuration(t, from, gotFrom, time.Second)
		assert.WithinDuration(t, to, gotTo, time.Second)
	})

	t.Run("default 30d window still valid", func(t *testing.T) {
		gotFrom, gotTo, err := parseSpendWindow("", "")
		require.NoError(t, err)
		assert.WithinDuration(t, gotTo.Add(-30*24*time.Hour), gotFrom, time.Second)
	})
}

// TestCurrenciesUnitsSpend_WindowBounds proves the window bounds on the
// wire: future `to` and a 366-day-plus span are 400, the 366-day span still
// reads.
func TestCurrenciesUnitsSpend_WindowBounds(t *testing.T) {
	_, _, r := currenciesFixture(t)

	past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	future := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	overYear := time.Now().UTC().Add(-400 * 24 * time.Hour).Format(time.RFC3339)
	to := time.Now().UTC().Add(-time.Minute)
	yearFrom := to.Add(-366 * 24 * time.Hour).Format(time.RFC3339)

	t.Run("future end is 400", func(t *testing.T) {
		rec := currenciesRequest(t, r, "root-op", true, http.MethodGet,
			"/api/units/spend?org_id=org-2&to="+future, "")
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
	})

	t.Run("span above 366 days is 400", func(t *testing.T) {
		rec := currenciesRequest(t, r, "root-op", true, http.MethodGet,
			"/api/units/spend?org_id=org-2&from="+overYear+"&to="+past, "")
		require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
	})

	t.Run("span of 366 days reads", func(t *testing.T) {
		rec := currenciesRequest(t, r, "root-op", true, http.MethodGet,
			"/api/units/spend?org_id=org-2&from="+yearFrom+"&to="+past, "")
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	})
}

// TestCostAnalyticsHandler_WindowBounds proves the cost handler window: the
// end is computed in UTC, `days` bounds the window (≤366), and a 400-day
// request is refused with 400 instead of silently querying a year-plus.
func TestCostAnalyticsHandler_WindowBounds(t *testing.T) {
	h := newTestAdminH(newMockStore())
	t.Cleanup(h.Stop)

	get := func(t *testing.T, query string) int {
		t.Helper()
		costLastFrom, costLastTo = time.Time{}, time.Time{}
		rec := serveHandlerWithParams(t, h.CostAnalyticsHandler(),
			"/api/analytics/{org_id}/cost", http.MethodGet,
			"/api/analytics/org-1/cost"+query, nil)
		return rec.Code
	}

	t.Run("window ends in UTC with the 7-day default", func(t *testing.T) {
		require.Equal(t, http.StatusOK, get(t, ""))
		assert.True(t, costLastTo.Location() == time.UTC, "the window end must be UTC, got %s", costLastTo.Location())
		assert.WithinDuration(t, time.Now().UTC(), costLastTo, time.Minute)
		assert.WithinDuration(t, costLastTo.AddDate(0, 0, -7), costLastFrom, time.Minute)
	})

	t.Run("explicit days bound the window", func(t *testing.T) {
		require.Equal(t, http.StatusOK, get(t, "?days=9"))
		assert.WithinDuration(t, costLastTo.AddDate(0, 0, -9), costLastFrom, time.Minute)
	})

	t.Run("366 days still reads", func(t *testing.T) {
		require.Equal(t, http.StatusOK, get(t, "?days=366"))
		assert.WithinDuration(t, costLastTo.AddDate(0, 0, -366), costLastFrom, time.Minute)
	})

	t.Run("days above 366 is 400", func(t *testing.T) {
		require.Equal(t, http.StatusBadRequest, get(t, "?days=367"))
	})

	t.Run("malformed days keep the 7-day default", func(t *testing.T) {
		require.Equal(t, http.StatusOK, get(t, "?days=not-a-number"))
		assert.WithinDuration(t, costLastTo.AddDate(0, 0, -7), costLastFrom, time.Minute)
	})
}
