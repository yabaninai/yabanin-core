package adminstore

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Window bounds and grouping are pure; the SQL classification of stored rows
// is covered against Postgres by TestStore_QueryErrorsRetries_Integration.

const errorsRetriesTestOrg = "35125981-77b5-41ab-8aa6-8bb1a55ceed1"

func errorsRetriesAt(day, hour, min int) time.Time {
	return time.Date(2026, 9, day, hour, min, 0, 0, time.UTC)
}

func TestParseErrorsRetriesQuery_Accepts(t *testing.T) {
	cases := []struct {
		name, from, to, interval string
		wantInterval             time.Duration
		wantFrom, wantTo         time.Time
	}{
		{
			name: "omitted interval is 1h", from: "2026-09-01T00:00:00Z", to: "2026-09-01T03:00:00Z",
			wantInterval: time.Hour, wantFrom: errorsRetriesAt(1, 0, 0), wantTo: errorsRetriesAt(1, 3, 0),
		},
		{
			name: "interval 1d", from: "2026-09-01T00:00:00Z", to: "2026-09-04T00:00:00Z", interval: "1d",
			wantInterval: 24 * time.Hour, wantFrom: errorsRetriesAt(1, 0, 0), wantTo: errorsRetriesAt(4, 0, 0),
		},
		{
			name: "offset bounds become UTC", from: "2026-09-01T02:30:00+02:00", to: "2026-09-01T05:00:00+02:00",
			wantInterval: time.Hour, wantFrom: errorsRetriesAt(1, 0, 30), wantTo: errorsRetriesAt(1, 3, 0),
		},
		{
			name: "fractional seconds are kept", from: "2026-09-01T00:00:00.5Z", to: "2026-09-01T00:00:01Z",
			wantInterval: time.Hour, wantFrom: errorsRetriesAt(1, 0, 0).Add(500 * time.Millisecond), wantTo: errorsRetriesAt(1, 0, 0).Add(time.Second),
		},
		{
			name: "hourly window of exactly 360 buckets", from: "2026-08-17T00:00:00Z", to: "2026-09-01T00:00:00Z",
			wantInterval: time.Hour, wantFrom: time.Date(2026, 8, 17, 0, 0, 0, 0, time.UTC), wantTo: errorsRetriesAt(1, 0, 0),
		},
		{
			name: "clipped leading bucket still counts", from: "2026-09-01T00:30:00Z", to: "2026-09-15T23:30:00Z",
			wantInterval: time.Hour, wantFrom: errorsRetriesAt(1, 0, 30), wantTo: errorsRetriesAt(15, 23, 30),
		},
		{
			name: "daily window of exactly 90 days", from: "2026-06-03T00:00:00Z", to: "2026-09-01T00:00:00Z", interval: "1d",
			wantInterval: 24 * time.Hour, wantFrom: time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC), wantTo: errorsRetriesAt(1, 0, 0),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := ParseErrorsRetriesQuery(errorsRetriesTestOrg, tc.from, tc.to, tc.interval)
			require.NoError(t, err)
			require.Equal(t, errorsRetriesTestOrg, q.OrgID)
			require.Equal(t, tc.wantInterval, q.Interval)
			require.True(t, tc.wantFrom.Equal(q.From), "from = %v, want %v", q.From, tc.wantFrom)
			require.True(t, tc.wantTo.Equal(q.To), "to = %v, want %v", q.To, tc.wantTo)
			require.Equal(t, time.UTC, q.From.Location(), "bounds are read in UTC")
		})
	}
}

func TestParseErrorsRetriesQuery_NormalizesUUIDSpelling(t *testing.T) {
	q, err := ParseErrorsRetriesQuery(strings.ToUpper(errorsRetriesTestOrg), "2026-09-01T00:00:00Z", "2026-09-01T01:00:00Z", "")
	require.NoError(t, err)
	require.Equal(t, errorsRetriesTestOrg, q.OrgID, "the store receives the canonical lowercase spelling")
}

func TestParseErrorsRetriesQuery_Rejects(t *testing.T) {
	const (
		from = "2026-09-01T00:00:00Z"
		to   = "2026-09-01T03:00:00Z"
		org  = errorsRetriesTestOrg
	)
	cases := []struct {
		name, org, from, to, interval, wantError string
	}{
		{"org missing", "", from, to, "", "org_id must be a UUID"},
		{"org not a uuid", "org-rbac-1", from, to, "", "org_id must be a UUID"},
		{"org in urn form", "urn:uuid:" + org, from, to, "", "org_id must be a UUID"},
		{"org without hyphens", strings.ReplaceAll(org, "-", ""), from, to, "", "org_id must be a UUID"},
		{"from missing", org, "", to, "", "from must be an RFC3339 timestamp"},
		{"from is a date only", org, "2026-09-01", to, "", "from must be an RFC3339 timestamp"},
		{"to missing", org, from, "", "", "to must be an RFC3339 timestamp"},
		{"empty window", org, from, from, "", "from must precede to"},
		{"reversed window", org, to, from, "", "from must precede to"},
		{"from in year zero", org, "0000-12-31T00:00:00Z", "0001-01-03T00:00:00Z", "", "from must be in year 0001 or later"},
		{"window over 90 days", org, "2026-06-02T00:00:00Z", "2026-09-01T00:00:00Z", "1d", "window must not exceed 90 days"},
		{"hourly window over 360 buckets", org, "2026-08-16T00:00:00Z", "2026-09-01T00:00:00Z", "",
			"window must not span more than 360 buckets; narrow it or use interval=1d"},
		{"clipped leading bucket over 360", org, "2026-09-01T00:30:00Z", "2026-09-16T00:30:00Z", "",
			"window must not span more than 360 buckets; narrow it or use interval=1d"},
		{"interval unsupported", org, from, to, "1m", "interval must be 1h or 1d"},
		{"interval is case sensitive", org, from, to, "1H", "interval must be 1h or 1d"},
		{"24h is not a bucket width", org, from, to, "24h", "interval must be 1h or 1d"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := ParseErrorsRetriesQuery(tc.org, tc.from, tc.to, tc.interval)
			require.EqualError(t, err, tc.wantError)
			require.Equal(t, ErrorsRetriesQuery{}, q, "a refused query is not partially usable")
		})
	}
}

func TestErrorsRetriesQuery_SeriesHourly(t *testing.T) {
	q, err := ParseErrorsRetriesQuery(errorsRetriesTestOrg, "2026-09-01T00:30:00Z", "2026-09-01T03:00:00Z", "")
	require.NoError(t, err)
	// Aggregates as SQL returns them for two of the three buckets; the keys
	// are Unix hours. The middle bucket has no row and must be zero-filled.
	hour := func(day, h int) int64 { return time.Date(2026, 9, day, h, 0, 0, 0, time.UTC).Unix() / 3600 }
	groups := map[int64]ErrorsRetriesBucket{
		hour(1, 0): {Requests: 4, Errors: TerminalStatusErrors{HTTP429: 1, HTTP4xx: 2},
			Coverage: ErrorsRetriesCoverage{LateRows: 1, RowsWithoutArrivalTime: 3, UnattributedRows: 1}},
		hour(1, 2): {Requests: 2, Errors: TerminalStatusErrors{HTTP5xx: 1},
			Coverage: ErrorsRetriesCoverage{RowsWithoutArrivalTime: 1}},
	}

	got := q.series(groups)

	want := ErrorsRetriesSeries{
		OrgID: errorsRetriesTestOrg, From: errorsRetriesAt(1, 0, 30), To: errorsRetriesAt(1, 3, 0), IntervalSeconds: 3600,
		Buckets: []ErrorsRetriesBucket{
			{
				From: errorsRetriesAt(1, 0, 30), To: errorsRetriesAt(1, 1, 0), Requests: 4,
				Errors:  TerminalStatusErrors{HTTP429: 1, HTTP4xx: 2, HTTP5xx: 0},
				Retries: nil,
				Coverage: ErrorsRetriesCoverage{
					RowsWithoutRecordedRetries: 4, LateRows: 1, RowsWithoutArrivalTime: 3, UnattributedRows: 1,
				},
			},
			{
				From: errorsRetriesAt(1, 1, 0), To: errorsRetriesAt(1, 2, 0), Requests: 0,
				Errors:   TerminalStatusErrors{},
				Retries:  nil,
				Coverage: ErrorsRetriesCoverage{},
			},
			{
				From: errorsRetriesAt(1, 2, 0), To: errorsRetriesAt(1, 3, 0), Requests: 2,
				Errors:   TerminalStatusErrors{HTTP5xx: 1},
				Retries:  nil,
				Coverage: ErrorsRetriesCoverage{RowsWithoutRecordedRetries: 2, RowsWithoutArrivalTime: 1},
			},
		},
	}
	require.Equal(t, want, got)
	for _, b := range got.Buckets {
		require.Nil(t, b.Retries, "retries stay unknown: no per-attempt record exists")
		require.Equal(t, b.Requests, b.Coverage.RowsWithoutRecordedRetries)
	}
}

func TestErrorsRetriesQuery_SeriesDaily(t *testing.T) {
	q, err := ParseErrorsRetriesQuery(errorsRetriesTestOrg, "2026-09-01T06:00:00Z", "2026-09-04T00:00:00Z", "1d")
	require.NoError(t, err)
	day := func(d int) int64 { return time.Date(2026, 9, d, 0, 0, 0, 0, time.UTC).Unix() / 86400 }
	groups := map[int64]ErrorsRetriesBucket{day(2): {Requests: 7, Errors: TerminalStatusErrors{HTTP4xx: 5, HTTP5xx: 2}}}

	got := q.series(groups)

	require.Equal(t, int64(86400), got.IntervalSeconds)
	require.Len(t, got.Buckets, 3)
	wantBounds := [][2]time.Time{
		{errorsRetriesAt(1, 6, 0), errorsRetriesAt(2, 0, 0)},
		{errorsRetriesAt(2, 0, 0), errorsRetriesAt(3, 0, 0)},
		{errorsRetriesAt(3, 0, 0), errorsRetriesAt(4, 0, 0)},
	}
	for i, bounds := range wantBounds {
		require.True(t, got.Buckets[i].From.Equal(bounds[0]), "bucket %d from = %v", i, got.Buckets[i].From)
		require.True(t, got.Buckets[i].To.Equal(bounds[1]), "bucket %d to = %v", i, got.Buckets[i].To)
	}
	require.Equal(t, int64(7), got.Buckets[1].Requests)
	require.Equal(t, TerminalStatusErrors{HTTP4xx: 5, HTTP5xx: 2}, got.Buckets[1].Errors)
	require.Equal(t, ErrorsRetriesCoverage{RowsWithoutRecordedRetries: 7}, got.Buckets[1].Coverage)
	require.Equal(t, ErrorsRetriesBucket{
		From: errorsRetriesAt(3, 0, 0), To: errorsRetriesAt(4, 0, 0),
		Errors: TerminalStatusErrors{}, Coverage: ErrorsRetriesCoverage{},
	}, got.Buckets[2])
}

func TestErrorsRetriesSeries_WireShape(t *testing.T) {
	q, err := ParseErrorsRetriesQuery(errorsRetriesTestOrg, "2026-09-01T00:00:00Z", "2026-09-01T01:00:00Z", "")
	require.NoError(t, err)
	groups := map[int64]ErrorsRetriesBucket{
		time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC).Unix() / 3600: {
			Requests: 3,
			Errors:   TerminalStatusErrors{HTTP429: 1, HTTP4xx: 1, HTTP5xx: 1},
			Coverage: ErrorsRetriesCoverage{LateRows: 1, RowsWithoutArrivalTime: 2, UnattributedRows: 1},
		},
	}
	raw, err := json.Marshal(q.series(groups))
	require.NoError(t, err)

	const want = `{"org_id":"35125981-77b5-41ab-8aa6-8bb1a55ceed1","from":"2026-09-01T00:00:00Z","to":"2026-09-01T01:00:00Z",` +
		`"interval_seconds":3600,"buckets":[{"from":"2026-09-01T00:00:00Z","to":"2026-09-01T01:00:00Z","requests":3,` +
		`"errors":{"429":1,"4xx":1,"5xx":1},"retries":null,` +
		`"coverage":{"rows_without_recorded_retries":3,"late_rows":1,"rows_without_arrival_time":2,"unattributed_rows":1}}]}`
	require.JSONEq(t, want, string(raw))
	require.Contains(t, string(raw), `"retries":null`, "unknown retries are an explicit null, never 0 or absent")
}
