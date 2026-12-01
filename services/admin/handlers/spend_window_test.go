package handlers

// The units-spend window parser and the cost report window fail closed on an
// oversized request; a sub-microsecond end is passed on exactly as parsed,
// and digits past the nanosecond count for the limits instead of refusing
// the window. The service-key cost route shares the dashboard window.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
)

// costWindowRecorder is a mock store that records the window of its own
// cost read, so a test observes its handler without package-level state.
type costWindowRecorder struct {
	*mockStore
	from, to time.Time
}

func (r *costWindowRecorder) GetCostAnalytics(ctx context.Context, orgID string, from, to time.Time, provider string) (*adminstore.CostReport, error) {
	r.from, r.to = from, to
	return r.mockStore.GetCostAnalytics(ctx, orgID, from, to, provider)
}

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

	// The limit is 366 days; 2020 is a leap year, so 2020-01-01 to 2021-01-01
	// is exactly at it.
	leapFrom := "2020-01-01T00:00:00Z"
	t.Run("exactly 366 days across a leap year accepted", func(t *testing.T) {
		_, _, err := parseSpendWindow(leapFrom, "2021-01-01T00:00:00Z")
		require.NoError(t, err)
	})

	t.Run("one nanosecond over 366 days rejected", func(t *testing.T) {
		_, _, err := parseSpendWindow(leapFrom, "2021-01-01T00:00:00.000000001Z")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "366")
	})

	t.Run("a tenth of a nanosecond over 366 days rejected, not rounded down", func(t *testing.T) {
		_, _, err := parseSpendWindow(leapFrom, "2021-01-01T00:00:00.0000000001Z")
		require.Error(t, err, "a digit time.Parse cannot keep must not silently shrink the span")
		assert.Contains(t, err.Error(), "366")
	})

	t.Run("a tenth of a nanosecond on the start keeps the span within 366 days", func(t *testing.T) {
		gotFrom, _, err := parseSpendWindow("2020-01-01T00:00:00.0000000001Z", "2021-01-01T00:00:00Z")
		require.NoError(t, err, "a window shorter than the limit by any fraction is valid")
		requireNanosecondAbove(t, "from", gotFrom, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	})

	t.Run("trailing zero padding keeps the instant", func(t *testing.T) {
		_, gotTo, err := parseSpendWindow(leapFrom, "2021-01-01T00:00:00.0000000000Z")
		require.NoError(t, err)
		assert.True(t, gotTo.Equal(time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)), "got %s", gotTo)
	})
}

// requireNanosecondAbove asserts that a bound which carried digits past the
// nanosecond is exactly one nanosecond above the nanosecond instant: the
// nearest representable instant on the exact instant's side. The store takes
// that bound up to the next microsecond, which is also the exact instant's
// cell, so a row on the nanosecond instant falls on the far side and a row
// one microsecond up on the near side. A looser cell check would admit a
// bound in the following cell.
func requireNanosecondAbove(t *testing.T, name string, got, ns time.Time) {
	t.Helper()
	assert.True(t, got.Equal(ns.Add(time.Nanosecond)), "%s %s must be exactly one nanosecond above %s", name, got, ns)
}

// TestParseSpendWindow_SubNanosecondDigits: RFC3339 admits more than nine
// fractional digits while time.Time stops at the nanosecond. A short, past
// window carrying them is valid; the digits still decide the ordering and
// the 366-day limit, and the store receives the grid cell of the exact
// instant.
func TestParseSpendWindow_SubNanosecondDigits(t *testing.T) {
	t.Run("a past one-hour window is accepted with both bounds kept", func(t *testing.T) {
		gotFrom, gotTo, err := parseSpendWindow(
			"2024-02-01T12:00:00.0000010001Z", "2024-02-01T13:00:00.0000010001Z")
		require.NoError(t, err, "a valid RFC3339 window must not be refused for its precision")
		requireNanosecondAbove(t, "from", gotFrom, time.Date(2024, 2, 1, 12, 0, 0, 1000, time.UTC))
		requireNanosecondAbove(t, "to", gotTo, time.Date(2024, 2, 1, 13, 0, 0, 1000, time.UTC))
	})

	t.Run("digits past the nanosecond on an off-grid bound are kept", func(t *testing.T) {
		gotFrom, gotTo, err := parseSpendWindow(
			"2024-02-01T12:00:00.0000015001Z", "2024-02-01T13:00:00.0000015001Z")
		require.NoError(t, err)
		requireNanosecondAbove(t, "from", gotFrom, time.Date(2024, 2, 1, 12, 0, 0, 1500, time.UTC))
		requireNanosecondAbove(t, "to", gotTo, time.Date(2024, 2, 1, 13, 0, 0, 1500, time.UTC))
	})

	// The limit is compared on the exact instants: the same digits on both
	// bounds leave the span at exactly 366 days, a larger tail on the end
	// pushes it over, a larger tail on the start keeps it under.
	span := []struct {
		name, from, to string
		refused        bool
	}{
		{"same digits on both bounds are exactly 366 days",
			"2020-01-01T00:00:00.0000000001Z", "2021-01-01T00:00:00.0000000001Z", false},
		{"a larger tail on the end exceeds 366 days",
			"2020-01-01T00:00:00.0000000001Z", "2021-01-01T00:00:00.0000000009Z", true},
		{"a larger tail on the start stays within 366 days",
			"2020-01-01T00:00:00.0000000009Z", "2021-01-01T00:00:00.0000000001Z", false},
		{"a tail on the end alone exceeds 366 days",
			"2020-01-01T00:00:00Z", "2021-01-01T00:00:00.0000000001Z", true},
		{"a padded tenth digit is still a tail",
			"2020-01-01T00:00:00Z", "2021-01-01T00:00:00.00000000010Z", true},
	}
	for _, c := range span {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := parseSpendWindow(c.from, c.to)
			if !c.refused {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "366")
		})
	}

	t.Run("a tail makes an otherwise equal from later than to", func(t *testing.T) {
		_, _, err := parseSpendWindow("2024-02-01T12:00:00.0000000001Z", "2024-02-01T12:00:00Z")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "from must not be after to")
	})
}

// spendGet issues a root units-spend request with the raw query suffix and
// reports whether the store was read.
func spendGet(t *testing.T, r chi.Router, query string) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	currenciesLastFrom, currenciesLastTo = time.Time{}, time.Time{}
	rec := currenciesRequest(t, r, "root-op", true, http.MethodGet, "/api/units/spend?org_id=org-2"+query, "")
	return rec, !currenciesLastTo.IsZero()
}

// TestCurrenciesUnitsSpend_WindowBounds proves the window bounds on the
// wire: future `to` and a 366-day-plus span are 400 without a store read,
// the 366-day span still reads, and a fractional end reaches the store
// unchanged.
func TestCurrenciesUnitsSpend_WindowBounds(t *testing.T) {
	_, _, r := currenciesFixture(t)

	past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	future := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	overYear := time.Now().UTC().Add(-400 * 24 * time.Hour).Format(time.RFC3339)
	to := time.Now().UTC().Add(-time.Minute)
	yearFrom := to.Add(-366 * 24 * time.Hour).Format(time.RFC3339)

	rejected := []struct{ name, query, reason string }{
		{"future end is 400", "&to=" + future, "future"},
		{"span above 366 days is 400", "&from=" + overYear + "&to=" + past, "366"},
		// Any positive fraction over the limit is an oversized window,
		// including a tenth fractional digit no timestamp can hold.
		{"one nanosecond over 366 days is 400", "&from=2020-01-01T00:00:00Z&to=2021-01-01T00:00:00.000000001Z", "366"},
		{"a tenth of a nanosecond over 366 days is 400", "&from=2020-01-01T00:00:00Z&to=2021-01-01T00:00:00.0000000001Z", "366"},
	}
	for _, c := range rejected {
		t.Run(c.name, func(t *testing.T) {
			rec, read := spendGet(t, r, c.query)
			require.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", rec.Body.String())
			assert.Contains(t, rec.Body.String(), c.reason)
			assert.False(t, read, "a rejected window must not reach the store")
		})
	}

	t.Run("span of 366 days reads", func(t *testing.T) {
		rec, read := spendGet(t, r, "&from="+yearFrom+"&to="+past)
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		assert.True(t, read)
	})

	t.Run("span of exactly 366 days across a leap year reads", func(t *testing.T) {
		rec, read := spendGet(t, r, "&from=2020-01-01T00:00:00Z&to=2021-01-01T00:00:00Z")
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		assert.True(t, read)
	})

	t.Run("trailing zero padding keeps the instant", func(t *testing.T) {
		rec, read := spendGet(t, r, "&from=2020-01-01T00:00:00Z&to=2021-01-01T00:00:00.0000000000Z")
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		assert.True(t, read)
	})

	t.Run("sub-microsecond end reads and reaches the store unchanged", func(t *testing.T) {
		rec := currenciesRequest(t, r, "root-op", true, http.MethodGet,
			"/api/units/spend?org_id=org-2&from=2020-01-01T00:00:00.0000005Z&to=2020-01-02T00:00:00.0000005Z", "")
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		assert.Equal(t, 500, currenciesLastTo.Nanosecond())
		var got adminstore.UnitSpendRollup
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, "2020-01-02T00:00:00.0000005Z", got.Window.To, "the served window must carry the measured fraction")
	})

	t.Run("a past window with digits past the nanosecond reads", func(t *testing.T) {
		rec, read := spendGet(t, r, "&from=2024-02-01T12:00:00.0000010001Z&to=2024-02-01T13:00:00.0000010001Z")
		require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		assert.True(t, read, "a valid RFC3339 window must not be refused for its precision")
	})
}

// TestCostAnalyticsHandler_WindowBounds proves the cost handler window: the
// end is computed in UTC, `days` bounds the window (≤366), anything larger
// is refused with 400 before the store is read, and non-positive or
// non-integer input keeps the default whatever its leading digits would be
// worth as a number.
func TestCostAnalyticsHandler_WindowBounds(t *testing.T) {
	spy := &costWindowRecorder{mockStore: newMockStore()}
	h := &testAdminHandlers{AdminHandlers: New(spy, "", "", []string{}), store: spy.mockStore}
	t.Cleanup(h.Stop)

	get := func(t *testing.T, query string) *httptest.ResponseRecorder {
		t.Helper()
		spy.from, spy.to = time.Time{}, time.Time{}
		return serveHandlerWithParams(t, h.CostAnalyticsHandler(),
			"/api/analytics/{org_id}/cost", http.MethodGet,
			"/api/analytics/org-1/cost"+query, nil)
	}

	t.Run("window ends in UTC with the 7-day default", func(t *testing.T) {
		rec := get(t, "")
		require.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, spy.to.Location() == time.UTC, "the window end must be UTC, got %s", spy.to.Location())
		assert.WithinDuration(t, time.Now().UTC(), spy.to, time.Minute)
		assert.WithinDuration(t, spy.to.AddDate(0, 0, -7), spy.from, time.Minute)
	})

	t.Run("explicit days bound the window", func(t *testing.T) {
		require.Equal(t, http.StatusOK, get(t, "?days=9").Code)
		assert.WithinDuration(t, spy.to.AddDate(0, 0, -9), spy.from, time.Minute)
	})

	t.Run("366 days still reads", func(t *testing.T) {
		require.Equal(t, http.StatusOK, get(t, "?days=366").Code)
		assert.WithinDuration(t, spy.to.AddDate(0, 0, -366), spy.from, time.Minute)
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
			assert.True(t, spy.to.IsZero(), "a rejected days value must not reach the store")
		})
	}

	// Not positive decimal integers: the 7-day default applies.
	for _, days := range []string{"not-a-number", "4e2", "367.0", "-9", "0", "-99999999999999999999", "184467440737095516160oops"} {
		t.Run("days="+days+" keeps the default", func(t *testing.T) {
			require.Equal(t, http.StatusOK, get(t, "?days="+days).Code)
			assert.WithinDuration(t, spy.to.AddDate(0, 0, -7), spy.from, time.Minute)
		})
	}
}

// TestInternalCostReport_WindowPolicy: the service-key cost route is the
// dashboard's per-org mirror and shares its window policy. A days value
// above 366 is 400 before any cost read, and a valid window is the bounded
// UTC window the dashboard handler computes for the same request.
func TestInternalCostReport_WindowPolicy(t *testing.T) {
	spy := &costWindowRecorder{mockStore: newMockStore()}
	h := New(spy, "test-secret-32-bytes-long-here!!", "", []string{})
	h.SetInternalServiceKey("svc-test-key")
	t.Cleanup(h.Stop)
	srv := httptest.NewServer(h.SetupRouter())
	t.Cleanup(srv.Close)

	get := func(t *testing.T, key, days string) (int, string) {
		t.Helper()
		spy.from, spy.to = time.Time{}, time.Time{}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
			srv.URL+"/internal/analytics/cost?org_id=org-1&days="+days, nil)
		require.NoError(t, err)
		req.Header.Set("X-Admin-Key", key)
		resp, err := srv.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(raw)
	}

	for _, days := range []string{"367", "400", "%2B400", "9223372036854775808"} {
		t.Run("days="+days+" is 400 without a cost read", func(t *testing.T) {
			code, body := get(t, "svc-test-key", days)
			require.Equal(t, http.StatusBadRequest, code, "body=%s", body)
			assert.Contains(t, body, "366")
			assert.True(t, spy.to.IsZero(), "an oversized window must not reach the store")
		})
	}

	t.Run("a valid window is the dashboard's UTC window", func(t *testing.T) {
		code, body := get(t, "svc-test-key", "9")
		require.Equal(t, http.StatusOK, code, "body=%s", body)
		machineFrom, machineTo := spy.from, spy.to
		// A local-clock window keeps the Local pointer whatever the host
		// zone is; only a UTC computation yields time.UTC itself.
		assert.True(t, machineTo.Location() == time.UTC, "the window end must be UTC, got %s", machineTo.Location())

		dash := &testAdminHandlers{AdminHandlers: New(spy, "", "", []string{}), store: spy.mockStore}
		t.Cleanup(dash.Stop)
		rec := serveHandlerWithParams(t, dash.CostAnalyticsHandler(),
			"/api/analytics/{org_id}/cost", http.MethodGet, "/api/analytics/org-1/cost?days=9", nil)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, spy.to.Location() == time.UTC)
		assert.WithinDuration(t, spy.from, machineFrom, time.Minute, "the start must match the dashboard's")
		assert.WithinDuration(t, spy.to, machineTo, time.Minute, "the end must match the dashboard's")
	})

	t.Run("the service key is still required before the window is read", func(t *testing.T) {
		for _, key := range []string{"", "wrong-key"} {
			code, body := get(t, key, "9")
			assert.Equal(t, http.StatusUnauthorized, code, "key=%q body=%s", key, body)
			assert.True(t, spy.to.IsZero(), "key=%q must not reach the store", key)
		}
	})
}
