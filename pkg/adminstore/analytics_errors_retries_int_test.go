package adminstore

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type errorsRetriesFixture struct {
	OrgA, OrgB string
}

type errorsRetriesLogRow struct {
	org        string
	at         time.Time
	status     int
	invocation string
	shadow     bool
	retries    *int
}

type errorsRetriesAdmission struct {
	invocation, org, state string
	resolvedAt             *time.Time
}

// seedErrorsRetriesFixture seeds org A across an hourly window
// [00:30, 03:00) on 2026-09-01 UTC plus the rows that must stay out of it.
func seedErrorsRetriesFixture(t *testing.T, pool *pgxpool.Pool) errorsRetriesFixture {
	t.Helper()
	ctx := context.Background()
	token := fmt.Sprintf("er09%x", time.Now().UnixNano())
	fx := errorsRetriesFixture{}
	for i, org := range []*string{&fx.OrgA, &fx.OrgB} {
		name := fmt.Sprintf("%s-%d", token, i)
		require.NoError(t, pool.QueryRow(ctx,
			`INSERT INTO organizations (name, slug) VALUES ($1, $2) RETURNING id::text`,
			name, name).Scan(org))
	}
	// Admission identities are minted per seed: the shared stand keeps
	// rows of other tests, and request_admissions has no org cascade.
	inv := func(n int) string {
		return fmt.Sprintf("00000000-0000-4000-8000-%012d", time.Now().UnixNano()%1e10*100+int64(n))
	}
	i3, i4, i6, i7, i8 := inv(3), inv(4), inv(6), inv(7), inv(8)
	at := func(h, m, s int) time.Time { return time.Date(2026, 9, 1, h, m, s, 0, time.UTC) }
	three := 3
	logs := []errorsRetriesLogRow{
		{fx.OrgA, at(0, 45, 0), 200, "", false, nil},
		{fx.OrgA, at(0, 50, 0), 429, "", false, nil},
		{fx.OrgA, at(0, 55, 0), 404, i3, false, nil},
		// A recorded summary retry counter must not become a retry count.
		{fx.OrgA, at(0, 59, 0), 503, i4, false, &three},
		{fx.OrgA, at(0, 59, 30), 0, "", false, nil},
		{fx.OrgA, at(1, 10, 0), 200, i6, false, nil},
		{fx.OrgA, at(1, 20, 0), 500, i7, false, nil},
		{fx.OrgA, at(1, 40, 0), 200, i8, false, nil},
		// 600 or above is a 5xx error as in the query API, never an
		// unattributed row.
		{fx.OrgA, at(1, 50, 0), 600, "", false, nil},
		{fx.OrgA, at(2, 30, 0), 200, "", true, nil},
		{fx.OrgB, at(2, 40, 0), 200, "", false, nil},
		{fx.OrgA, at(3, 0, 0), 500, "", false, nil},
		{fx.OrgA, at(0, 29, 59), 500, "", false, nil},
	}
	for _, r := range logs {
		ab := ""
		if r.shadow {
			ab = "shadow"
		}
		var invocation *string
		if r.invocation != "" {
			invocation = &r.invocation
		}
		_, err := pool.Exec(ctx, `
			INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms,
			  created_at, invocation_id, ab_group, retry_count)
			VALUES ($1::uuid, 'GLOBAL', 'm', 'm', $2, 10, $3, $4::uuid, $5, $6)`,
			r.org, r.status, r.at, invocation, ab, r.retries)
		require.NoError(t, err, "seed request_logs row at %s", r.at)
	}
	late, onTime := at(1, 20, 0), at(0, 59, 30)
	resolved := at(1, 25, 0)
	admissions := []errorsRetriesAdmission{
		{i3, fx.OrgA, "reconciled", &late},
		{i4, fx.OrgA, "reconciled", &onTime},
		{i6, fx.OrgA, "admitted", nil},
		{i7, fx.OrgA, "reconciled", &resolved},
		// An admission of another org never lends this row an arrival time.
		{i8, fx.OrgB, "reconciled", &resolved},
	}
	for _, a := range admissions {
		_, err := pool.Exec(ctx, `
			INSERT INTO request_admissions (invocation_id, org_id, kind, state, resolved_at, resolve_reason)
			VALUES ($1::uuid, $2, 'chat', $3, $4, 'seed')`, a.invocation, a.org, a.state, a.resolvedAt)
		require.NoError(t, err, "seed admission %s", a.invocation)
	}

	t.Cleanup(func() {
		orgs := []string{fx.OrgA, fx.OrgB}
		cleanup := func(q string, args ...any) {
			if _, err := pool.Exec(ctx, q, args...); err != nil {
				t.Errorf("errors-retries fixture cleanup: %v", err)
			}
		}
		cleanup(`DELETE FROM request_admissions WHERE org_id = ANY($1)`, orgs)
		cleanup(`DELETE FROM request_logs WHERE org_id::text = ANY($1)`, orgs)
		cleanup(`DELETE FROM organizations WHERE id::text = ANY($1)`, orgs)
	})
	return fx
}

func TestStore_QueryErrorsRetries_Integration(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	fx := seedErrorsRetriesFixture(t, pool)
	q, err := ParseErrorsRetriesQuery(fx.OrgA, "2026-09-01T00:30:00Z", "2026-09-01T03:00:00Z", "")
	require.NoError(t, err)

	got, err := store.QueryErrorsRetries(context.Background(), q)

	require.NoError(t, err)
	at := func(h, m int) time.Time { return time.Date(2026, 9, 1, h, m, 0, 0, time.UTC) }
	want := ErrorsRetriesSeries{
		OrgID: fx.OrgA, From: at(0, 30), To: at(3, 0), IntervalSeconds: 3600,
		Buckets: []ErrorsRetriesBucket{
			{
				From: at(0, 30), To: at(1, 0), Requests: 5,
				Errors: TerminalStatusErrors{HTTP429: 1, HTTP4xx: 1, HTTP5xx: 1},
				Coverage: ErrorsRetriesCoverage{
					RowsWithoutRecordedRetries: 5, LateRows: 1, RowsWithoutArrivalTime: 3, UnattributedRows: 1,
				},
			},
			{
				From: at(1, 0), To: at(2, 0), Requests: 4,
				Errors:   TerminalStatusErrors{HTTP5xx: 2},
				Coverage: ErrorsRetriesCoverage{RowsWithoutRecordedRetries: 4, RowsWithoutArrivalTime: 3},
			},
			{From: at(2, 0), To: at(3, 0)},
		},
	}
	require.Equal(t, want, *got)
	for _, b := range got.Buckets {
		require.Nil(t, b.Retries, "the summary retry_count=3 row must not be summed into retries")
	}

	q, err = ParseErrorsRetriesQuery(fx.OrgB, "2026-09-01T00:30:00Z", "2026-09-01T03:00:00Z", "")
	require.NoError(t, err)
	got, err = store.QueryErrorsRetries(context.Background(), q)
	require.NoError(t, err)
	require.Len(t, got.Buckets, 3)
	require.Equal(t, int64(1), got.Buckets[2].Requests, "org B sees only its own row")
	require.Equal(t, ErrorsRetriesCoverage{RowsWithoutRecordedRetries: 1, RowsWithoutArrivalTime: 1}, got.Buckets[2].Coverage)
}

func TestStore_QueryErrorsRetries_Integration_Daily(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	fx := seedErrorsRetriesFixture(t, pool)
	q, err := ParseErrorsRetriesQuery(fx.OrgA, "2026-09-01T00:00:00Z", "2026-09-02T00:00:00Z", "1d")
	require.NoError(t, err)

	got, err := store.QueryErrorsRetries(context.Background(), q)

	require.NoError(t, err)
	day := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	require.Equal(t, ErrorsRetriesSeries{
		OrgID: fx.OrgA, From: day, To: day.Add(24 * time.Hour), IntervalSeconds: 86400,
		Buckets: []ErrorsRetriesBucket{{
			From: day, To: day.Add(24 * time.Hour), Requests: 11,
			Errors: TerminalStatusErrors{HTTP429: 1, HTTP4xx: 1, HTTP5xx: 5},
			Coverage: ErrorsRetriesCoverage{
				RowsWithoutRecordedRetries: 11, RowsWithoutArrivalTime: 8, UnattributedRows: 1,
			},
		}},
	}, *got)
}

func TestStore_QueryErrorsRetries_Integration_TimeoutAndRefusals(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	fx := seedErrorsRetriesFixture(t, pool)
	ctx := context.Background()
	q, err := ParseErrorsRetriesQuery(fx.OrgA, "2026-09-01T00:30:00Z", "2026-09-01T03:00:00Z", "")
	require.NoError(t, err)

	oldTimeout, oldSleep := analyticsTimeout, analyticsForceSleep
	analyticsTimeout, analyticsForceSleep = "1ms", true
	t.Cleanup(func() { analyticsTimeout, analyticsForceSleep = oldTimeout, oldSleep })
	_, err = store.QueryErrorsRetries(ctx, q)
	require.ErrorIs(t, err, ErrAnalyticsTimeout)

	_, err = store.QueryErrorsRetries(ctx, ErrorsRetriesQuery{})
	require.EqualError(t, err, "errors and retries query is incomplete")
	_, err = New(nil, slog.Default(), nil).QueryErrorsRetries(ctx, q)
	require.EqualError(t, err, "database not available")
}
