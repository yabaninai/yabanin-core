package adminstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const (
	errorsRetriesMaxWindow  = 90 * 24 * time.Hour
	errorsRetriesMaxBuckets = 360
)

// errorsRetriesIntervals maps each accepted interval to its width and to the
// SQL spellings of the same bucket: the date_trunc unit and the stride that
// ends a bucket.
var errorsRetriesIntervals = map[string]struct {
	width        time.Duration
	unit, stride string
}{
	"1h": {time.Hour, "hour", "1 hour"},
	"1d": {24 * time.Hour, "day", "1 day"},
}

// ErrorsRetriesQuery is a validated request for one errors-and-retries
// series. Only ParseErrorsRetriesQuery builds a usable value: it also picks
// the SQL bucket unit and stride that match Interval.
type ErrorsRetriesQuery struct {
	OrgID    string
	From     time.Time
	To       time.Time
	Interval time.Duration

	bucketUnit   string
	bucketStride string
}

// ParseErrorsRetriesQuery validates the parameters of an errors-and-retries
// read: a canonical organization UUID, an explicit half-open window of at
// most 90 days, and a bucket width of 1h (the default) or 1d that covers at
// most 360 buckets. Bounds are read in UTC; buckets align to the UTC grid.
func ParseErrorsRetriesQuery(orgID, from, to, interval string) (ErrorsRetriesQuery, error) {
	id, err := uuid.Parse(orgID)
	if err != nil || len(orgID) != 36 {
		return ErrorsRetriesQuery{}, errors.New("org_id must be a UUID")
	}
	start, err := time.Parse(time.RFC3339Nano, from)
	if err != nil {
		return ErrorsRetriesQuery{}, errors.New("from must be an RFC3339 timestamp")
	}
	end, err := time.Parse(time.RFC3339Nano, to)
	if err != nil {
		return ErrorsRetriesQuery{}, errors.New("to must be an RFC3339 timestamp")
	}
	if interval == "" {
		interval = "1h"
	}
	width, ok := errorsRetriesIntervals[interval]
	if !ok {
		return ErrorsRetriesQuery{}, errors.New("interval must be 1h or 1d")
	}
	q := ErrorsRetriesQuery{
		OrgID: id.String(), From: start.UTC(), To: end.UTC(),
		Interval: width.width, bucketUnit: width.unit, bucketStride: width.stride,
	}
	if err := q.validate(); err != nil {
		return ErrorsRetriesQuery{}, err
	}
	return q, nil
}

func (q ErrorsRetriesQuery) validate() error {
	if q.From.Year() < 1 {
		return errors.New("from must be in year 0001 or later")
	}
	if !q.From.Before(q.To) {
		return errors.New("from must precede to")
	}
	if q.To.Sub(q.From) > errorsRetriesMaxWindow {
		return errors.New("window must not exceed 90 days")
	}
	if q.To.Sub(q.From.Truncate(q.Interval)) > errorsRetriesMaxBuckets*q.Interval {
		return errors.New("window must not span more than 360 buckets; narrow it or use interval=1d")
	}
	return nil
}

// ErrorsRetriesSeries is the JSON body of one errors-and-retries read: a
// snapshot of the retained request-log rows of the window, not of traffic
// completeness.
type ErrorsRetriesSeries struct {
	OrgID           string                `json:"org_id"`
	From            time.Time             `json:"from"`
	To              time.Time             `json:"to"`
	IntervalSeconds int64                 `json:"interval_seconds"`
	Buckets         []ErrorsRetriesBucket `json:"buckets"`
}

// ErrorsRetriesBucket is one fixed UTC bucket, clipped to the window at the
// first and last bucket.
type ErrorsRetriesBucket struct {
	From     time.Time             `json:"from"`
	To       time.Time             `json:"to"`
	Requests int64                 `json:"requests"`
	Errors   TerminalStatusErrors  `json:"errors"`
	Retries  *int64                `json:"retries"`
	Coverage ErrorsRetriesCoverage `json:"coverage"`
}

// TerminalStatusErrors counts error rows by the documented status classes
// of the analytics query: 429, the other 4xx, and 5xx (500 and above).
type TerminalStatusErrors struct {
	HTTP429 int64 `json:"429"`
	HTTP4xx int64 `json:"4xx"`
	HTTP5xx int64 `json:"5xx"`
}

// ErrorsRetriesCoverage says how many rows of a bucket the counts do not
// fully explain. One row can appear in several fields.
type ErrorsRetriesCoverage struct {
	RowsWithoutRecordedRetries int64 `json:"rows_without_recorded_retries"`
	LateRows                   int64 `json:"late_rows"`
	RowsWithoutArrivalTime     int64 `json:"rows_without_arrival_time"`
	UnattributedRows           int64 `json:"unattributed_rows"`
}

// errorsRetriesSQL classifies each non-shadow row of the window into its UTC
// bucket. The arrival time is the admission's reconciliation timestamp,
// which the consumer writes in the transaction that stores the row; rows
// without a reconciled admission have none.
// Lateness is measured from the unclipped grid end of the bucket, so it
// means the same in the last bucket of a window. A status of 500 or above is
// a 5xx error as in the analytics query, so only a status below 100 is
// unattributed.
const errorsRetriesSQL = `
WITH scoped AS (
  SELECT date_trunc($4::text, rl.created_at AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AS bucket_start,
         rl.status_code,
         a.resolved_at AS arrived_at
  FROM request_logs rl
  LEFT JOIN request_admissions a
    ON a.invocation_id = rl.invocation_id
   AND a.org_id = rl.org_id::text
   AND a.state = 'reconciled'
  WHERE rl.org_id = $1::uuid
    AND rl.created_at >= $2 AND rl.created_at < $3
    AND COALESCE(rl.ab_group, '') <> 'shadow'
)
SELECT bucket_start,
       count(*),
       count(*) FILTER (WHERE status_code = 429),
       count(*) FILTER (WHERE status_code >= 400 AND status_code < 500 AND status_code <> 429),
       count(*) FILTER (WHERE status_code >= 500),
       count(*) FILTER (WHERE arrived_at >= bucket_start + $5::interval),
       count(*) FILTER (WHERE arrived_at IS NULL),
       count(*) FILTER (WHERE status_code < 100)
FROM scoped
GROUP BY bucket_start`

// QueryErrorsRetries reads one errors-and-retries snapshot in a read-only
// transaction; a statement cancelled by statement_timeout maps to
// ErrAnalyticsTimeout.
func (s *Store) QueryErrorsRetries(ctx context.Context, q ErrorsRetriesQuery) (*ErrorsRetriesSeries, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("database not available")
	}
	if q.Interval == 0 || q.OrgID == "" {
		return nil, fmt.Errorf("errors and retries query is incomplete")
	}
	if !analyticsTimeoutRe.MatchString(analyticsTimeout) {
		return nil, fmt.Errorf("refusing statement_timeout %q", analyticsTimeout)
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := prepareAnalyticsTx(ctx, tx, analyticsTimeout); err != nil {
		return nil, mapAnalyticsTimeout(err)
	}
	groups, err := readErrorsRetriesBuckets(ctx, tx, q)
	if err != nil {
		return nil, mapAnalyticsTimeout(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, mapAnalyticsTimeout(err)
	}
	series := q.series(groups)
	return &series, nil
}

func readErrorsRetriesBuckets(ctx context.Context, tx pgx.Tx, q ErrorsRetriesQuery) (map[int64]ErrorsRetriesBucket, error) {
	rows, err := tx.Query(ctx, errorsRetriesSQL,
		q.OrgID, dbTimeGrid(q.From), dbTimeGrid(q.To), q.bucketUnit, q.bucketStride)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := make(map[int64]ErrorsRetriesBucket)
	for rows.Next() {
		var start time.Time
		var b ErrorsRetriesBucket
		dest := []any{
			&start, &b.Requests, &b.Errors.HTTP429, &b.Errors.HTTP4xx, &b.Errors.HTTP5xx,
			&b.Coverage.LateRows, &b.Coverage.RowsWithoutArrivalTime, &b.Coverage.UnattributedRows,
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		groups[q.bucketIndex(start)] = b
	}
	return groups, rows.Err()
}

// bucketIndex names a bucket by its count of intervals since the Unix epoch.
func (q ErrorsRetriesQuery) bucketIndex(t time.Time) int64 {
	return t.Unix() / int64(q.Interval/time.Second)
}

// series lays the stored groups over every bucket the window touches. No
// stored record carries per-attempt retries: attempt_count and retry_count
// are per-request summary counters, so retries stay null and every row counts
// as lacking recorded retries.
func (q ErrorsRetriesQuery) series(groups map[int64]ErrorsRetriesBucket) ErrorsRetriesSeries {
	series := ErrorsRetriesSeries{
		OrgID: q.OrgID, From: q.From, To: q.To, IntervalSeconds: int64(q.Interval / time.Second),
		Buckets: make([]ErrorsRetriesBucket, 0, int(q.To.Sub(q.From.Truncate(q.Interval))/q.Interval)+1),
	}
	for start := q.From.Truncate(q.Interval); start.Before(q.To); start = start.Add(q.Interval) {
		b := groups[q.bucketIndex(start)]
		b.From, b.To = start, start.Add(q.Interval)
		if b.From.Before(q.From) {
			b.From = q.From
		}
		if b.To.After(q.To) {
			b.To = q.To
		}
		b.Coverage.RowsWithoutRecordedRetries = b.Requests
		series.Buckets = append(series.Buckets, b)
	}
	return series
}
