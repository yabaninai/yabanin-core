package handlers

// The units-spend window parser and the cost report window fail closed on an
// oversized request; a sub-microsecond end is passed on exactly as parsed.

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// costLastFrom/costLastTo capture the window the cost handler shipped to
// the store.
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

	t.Run("sub-microsecond end is accepted as parsed", func(t *testing.T) {
		gotFrom, gotTo, err := parseSpendWindow(
			time.Date(2020, 1, 1, 0, 0, 0, 500, time.UTC).Format(time.RFC3339Nano),
			time.Date(2020, 1, 2, 0, 0, 0, 500, time.UTC).Format(time.RFC3339Nano))
		require.NoError(t, err)
		assert.Equal(t, 500, gotFrom.Nanosecond(), "a valid RFC3339 window must not be narrowed or refused")
		assert.Equal(t, 500, gotTo.Nanosecond())
	})
}

// TestCurrenciesUnitsSpend_WindowBounds proves the window bounds on the
// wire: future `to` and a 366-day-plus span are 400, the 366-day span still
// reads, and a fractional end reaches the store unchanged.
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

	t.Run("sub-microsecond end reads and reaches the store unchanged", func(t *testing.T) {
		rec := currenciesRequest(t, r, "root-op", true, http.MethodGet,
			"/api/units/spend?org_id=org-2&from=2020-01-01T00:00:00.0000005Z&to=2020-01-02T00:00:00.0000005Z", "")
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		assert.Equal(t, 500, currenciesLastTo.Nanosecond())
	})
}

// TestCostAnalyticsHandler_WindowBounds proves the cost handler window: the
// end is computed in UTC, `days` bounds the window (≤366), anything larger
// is refused with 400 before the store is read, and non-positive or
// non-integer input keeps the default.
func TestCostAnalyticsHandler_WindowBounds(t *testing.T) {
	h := newTestAdminH(newMockStore())
	t.Cleanup(h.Stop)

	get := func(t *testing.T, query string) *httptest.ResponseRecorder {
		t.Helper()
		costLastFrom, costLastTo = time.Time{}, time.Time{}
		return serveHandlerWithParams(t, h.CostAnalyticsHandler(),
			"/api/analytics/{org_id}/cost", http.MethodGet,
			"/api/analytics/org-1/cost"+query, nil)
	}

	t.Run("window ends in UTC with the 7-day default", func(t *testing.T) {
		rec := get(t, "")
		require.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, costLastTo.Location() == time.UTC, "the window end must be UTC, got %s", costLastTo.Location())
		assert.WithinDuration(t, time.Now().UTC(), costLastTo, time.Minute)
		assert.WithinDuration(t, costLastTo.AddDate(0, 0, -7), costLastFrom, time.Minute)
	})

	t.Run("explicit days bound the window", func(t *testing.T) {
		require.Equal(t, http.StatusOK, get(t, "?days=9").Code)
		assert.WithinDuration(t, costLastTo.AddDate(0, 0, -9), costLastFrom, time.Minute)
	})

	t.Run("366 days still reads", func(t *testing.T) {
		require.Equal(t, http.StatusOK, get(t, "?days=366").Code)
		assert.WithinDuration(t, costLastTo.AddDate(0, 0, -366), costLastFrom, time.Minute)
	})

	// Every spelling of a decimal integer above 366 is an oversized request,
	// including one too large for the machine word (Atoi reports a range
	// error rather than a number).
	oversized := []string{
		"367",
		"400",
		"%2B400", // URL-encoded +400
		"9223372036854775807",
		"9223372036854775808",
		"18446744073709551616",
		"99999999999999999999999999999999",
	}
	for _, days := range oversized {
		t.Run("days="+days+" is 400 without a store read", func(t *testing.T) {
			rec := get(t, "?days="+days)
			require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
			assert.Contains(t, rec.Body.String(), "366")
			assert.True(t, costLastTo.IsZero(), "a rejected days value must not reach the store")
		})
	}

	// Not positive decimal integers: the 7-day default applies.
	for _, days := range []string{"not-a-number", "4e2", "367.0", "-9", "0", "-99999999999999999999"} {
		t.Run("days="+days+" keeps the default", func(t *testing.T) {
			require.Equal(t, http.StatusOK, get(t, "?days="+days).Code)
			assert.WithinDuration(t, costLastTo.AddDate(0, 0, -7), costLastFrom, time.Minute)
		})
	}
}
