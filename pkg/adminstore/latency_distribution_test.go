package adminstore

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	pgconn "github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

const (
	latencyTestOrg  = "11111111-1111-4111-8111-111111111111"
	latencyTestFrom = "2026-09-01T00:00:00Z"
	latencyTestTo   = "2026-09-08T00:00:00Z"
)

func latencyTestValues(pairs ...string) url.Values {
	v := url.Values{"org_id": {latencyTestOrg}, "from": {latencyTestFrom}, "to": {latencyTestTo}}
	for _, pair := range pairs {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			panic("latency test pair must be key=value: " + pair)
		}
		v.Add(key, value)
	}
	return v
}

func requireLatencyCode(t *testing.T, err error, code string) {
	t.Helper()
	var ae *AnalyticsQueryError
	require.ErrorAs(t, err, &ae)
	require.Equal(t, code, ae.Code)
}

func TestParseLatencyDistributionQuery(t *testing.T) {
	t.Run("bounded window", func(t *testing.T) {
		q, err := ParseLatencyDistributionQuery(latencyTestValues())
		require.NoError(t, err)
		require.Equal(t, LatencyDistributionScope{
			OrgID: latencyTestOrg,
			From:  time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
			To:    time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC),
		}, q.scope)
	})

	t.Run("window bound is 93 days inclusive", func(t *testing.T) {
		v := latencyTestValues()
		v.Set("to", "2026-12-03T00:00:00Z")
		_, err := ParseLatencyDistributionQuery(v)
		require.NoError(t, err)
		v.Set("to", "2026-12-03T00:00:00.000000001Z")
		_, err = ParseLatencyDistributionQuery(v)
		requireLatencyCode(t, err, "range_too_large")
	})

	t.Run("metadata filter binds values as arguments", func(t *testing.T) {
		q, err := ParseLatencyDistributionQuery(latencyTestValues("filter=model = gpt-4o and label.env = prod"))
		require.NoError(t, err)
		require.Equal(t, "model = gpt-4o and label.env = prod", q.scope.Filter)
		fragment, args := q.filter.whereSQL(nil)
		require.Equal(t, []any{"gpt-4o", "env", "prod"}, args)
		require.Contains(t, fragment, "rl.model_used = $1")
		require.Contains(t, fragment, "rl.labels @> jsonb_build_object($2::text, $3::text)")
		require.NotContains(t, fragment, "gpt-4o")
	})

	for _, tc := range []struct {
		name string
		edit func(v url.Values)
		code string
	}{
		{"missing org", func(v url.Values) { v.Del("org_id") }, "invalid_org"},
		{"non-uuid org", func(v url.Values) { v.Set("org_id", "org-1") }, "invalid_org"},
		{"nil uuid org", func(v url.Values) { v.Set("org_id", "00000000-0000-0000-0000-000000000000") }, "invalid_org"},
		{"non-canonical org", func(v url.Values) { v.Set("org_id", "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA") }, "invalid_org"},
		{"missing from", func(v url.Values) { v.Del("from") }, "invalid_range"},
		{"reversed range", func(v url.Values) { v.Set("from", latencyTestTo); v.Set("to", latencyTestFrom) }, "invalid_range"},
		{"unknown parameter", func(v url.Values) { v.Set("metrics", "requests") }, "invalid_parameter"},
		{"repeated parameter", func(v url.Values) { v.Add("org_id", latencyTestOrg) }, "invalid_parameter"},
		{"order by", func(v url.Values) { v.Set("filter", "model = gpt-4o order by latency") }, "invalid_filter"},
		{"payload text", func(v url.Values) { v.Set("filter", `text ~ "secret"`) }, "invalid_filter"},
		{"tool facts", func(v url.Values) { v.Set("filter", "tool = web_search") }, "invalid_filter"},
		{"event time", func(v url.Values) { v.Set("filter", "created > -24h") }, "invalid_filter"},
		{"unknown field", func(v url.Values) { v.Set("filter", "nope = 1") }, "invalid_filter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := latencyTestValues()
			tc.edit(v)
			_, err := ParseLatencyDistributionQuery(v)
			requireLatencyCode(t, err, tc.code)
		})
	}
}

func TestShapeLatencyDistribution_LiteralBucketsAndPercentiles(t *testing.T) {
	// counts follows width_bucket order: index 0 holds the rows without a
	// known duration, index k >= 1 holds [edges[k-1], edges[k]) and index 12
	// the open bucket at or above 60000 ms.
	for _, tc := range []struct {
		name   string
		counts []int64
		bucket int
		count  int64
		total  int64
		known  int64
		p50    float64
		p95    float64
		p99    float64
		open   bool // p95 and p99 fall into the open bucket and stay null
	}{
		{
			name: "no rows", counts: []int64{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
			bucket: 0, count: 0, total: 0, known: 0, open: true,
		},
		{
			name: "only unknown durations", counts: []int64{3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
			bucket: 0, count: 0, total: 3, known: 0, open: true,
		},
		{
			// 5 in [25,50), 3 in [250,500), 1 in [5000,10000), 1 unknown.
			name: "spread", counts: []int64{1, 0, 5, 0, 0, 3, 0, 0, 0, 1, 0, 0, 0},
			bucket: 1, count: 5, total: 10, known: 9,
			p50: 47.5, p95: 7750, p99: 9550,
		},
		{
			// 4 in [0,25), 3 in [50,100), 1 in [2500,5000), 2 at or above 60000.
			name: "rank reaches the open bucket", counts: []int64{0, 4, 0, 3, 0, 0, 0, 0, 1, 0, 0, 0, 2},
			bucket: 0, count: 4, total: 10, known: 10, p50: 200.0 / 3, open: true,
		},
		{
			name: "single sample", counts: []int64{0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0},
			bucket: 3, count: 1, total: 1, known: 1,
			p50: 175, p95: 242.5, p99: 248.5,
		},
		{
			// The median rank of ten rows lands exactly on the [0,25) edge.
			name: "rank on a bucket edge", counts: []int64{0, 5, 5, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
			bucket: 1, count: 5, total: 10, known: 10,
			p50: 25, p95: 47.5, p99: 49.5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Len(t, tc.counts, len(latencyEdges)+1)
			var counts latencyCounts
			copy(counts[:], tc.counts)
			got := shapeLatencyDistribution(LatencyDistributionScope{OrgID: latencyTestOrg}, counts)

			require.Len(t, got.Buckets, len(latencyEdges))
			for i, b := range got.Buckets {
				require.Equal(t, latencyEdges[i], b.LowerMs, "bucket %d lower edge", i)
				if i+1 < len(latencyEdges) {
					require.Equal(t, latencyEdges[i+1], *b.UpperMs, "bucket %d upper edge", i)
				} else {
					require.Nil(t, b.UpperMs, "the last bucket is open")
				}
			}
			var bucketSum int64
			for _, b := range got.Buckets {
				bucketSum += b.Count
			}
			require.Equal(t, tc.known, bucketSum, "buckets hold exactly the known-duration rows")
			require.Equal(t, tc.count, got.Buckets[tc.bucket].Count)
			require.Equal(t, tc.total, got.TotalRequests)
			require.Equal(t, tc.known, got.Coverage.KnownDurationRequests)
			require.Equal(t, tc.total-tc.known, got.Coverage.UnknownDurationRequests)
			require.Equal(t, "linear_within_bucket", got.PercentileMethod)

			// A distribution with no known durations has no percentiles at all.
			if tc.known == 0 || tc.open {
				require.Nil(t, got.P95Ms)
				require.Nil(t, got.P99Ms)
			} else {
				requireLatencyValue(t, tc.p95, got.P95Ms)
				requireLatencyValue(t, tc.p99, got.P99Ms)
			}
			if tc.known == 0 {
				require.Nil(t, got.P50Ms)
			} else {
				requireLatencyValue(t, tc.p50, got.P50Ms)
			}

			// Honest coverage: a complete retained-row aggregate, and late
			// rows unknown (null) rather than a reassuring zero.
			require.False(t, got.Coverage.Sampled)
			require.Equal(t, "retained_matching_rows", got.Coverage.Population)
			require.Nil(t, got.Coverage.LateRows)
		})
	}
}

func requireLatencyValue(t *testing.T, want float64, got *float64) {
	t.Helper()
	require.NotNil(t, got)
	require.InDelta(t, want, *got, 1e-6)
}

func TestReadLatencyDistribution_ShapeAndSQL(t *testing.T) {
	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC)
	type capturedQuery struct {
		sql  string
		args []any
	}
	run := func(t *testing.T, query *capturedQuery, rows pgx.Rows, queryErr error, pairs ...string) (*LatencyDistribution, error) {
		t.Helper()
		db := &mockDB{queryFn: func(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
			query.sql, query.args = sql, args
			return rows, queryErr
		}}
		store := newForTest(db, newTestLogger(), nil)
		q, err := ParseLatencyDistributionQuery(latencyTestValues(pairs...))
		require.NoError(t, err)
		return store.ReadLatencyDistribution(context.Background(), q)
	}
	// width_bucket rows: 5 in bucket 2 ([25,50)), 1 unknown, 3 in bucket 5
	// ([250,500)), 1 in bucket 9 ([5000,10000)).
	aggregateRows := &mockPGXRows{data: [][]any{{2, int64(5)}, {0, int64(1)}, {5, int64(3)}, {9, int64(1)}}}

	t.Run("sql aggregates buckets without exporting rows", func(t *testing.T) {
		var query capturedQuery
		got, err := run(t, &query, aggregateRows, nil)
		require.NoError(t, err)
		require.Equal(t, int64(10), got.TotalRequests)
		require.Equal(t, int64(5), got.Buckets[1].Count)
		require.Equal(t, int64(3), got.Buckets[4].Count)
		require.Equal(t, int64(1), got.Coverage.UnknownDurationRequests)
		requireLatencyValue(t, 47.5, got.P50Ms)

		require.Contains(t, query.sql, "width_bucket(rl.duration_ms, $4::integer[])")
		require.Contains(t, query.sql, "rl.org_id = $1::uuid AND rl.created_at >= $2 AND rl.created_at < $3")
		require.Contains(t, query.sql, "COALESCE(rl.ab_group, '') <> 'shadow'")
		require.Contains(t, query.sql, "GROUP BY 1")
		require.Contains(t, query.sql, "count(*)")
		require.NotContains(t, query.sql, "request_id")
		require.Equal(t, []any{latencyTestOrg, dbTimeGrid(from), dbTimeGrid(to), []int32{0, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000}}, query.args)
	})

	t.Run("filter extends the where clause", func(t *testing.T) {
		var query capturedQuery
		_, err := run(t, &query, aggregateRows, nil, "filter=status >= 500")
		require.NoError(t, err)
		require.Contains(t, query.sql, "AND (rl.status_code >= $5)")
		require.Len(t, query.args, 5)
		require.Equal(t, int64(500), query.args[4])
	})

	t.Run("query error", func(t *testing.T) {
		_, err := run(t, &capturedQuery{}, nil, errors.New("boom"))
		require.ErrorContains(t, err, "boom")
	})

	t.Run("statement timeout", func(t *testing.T) {
		_, err := run(t, &capturedQuery{}, nil, context.DeadlineExceeded)
		require.ErrorIs(t, err, ErrAnalyticsTimeout)
		_, err = run(t, &capturedQuery{}, nil, &pgconn.PgError{Code: "57014"})
		require.ErrorIs(t, err, ErrAnalyticsTimeout)
	})

	t.Run("rows error", func(t *testing.T) {
		_, err := run(t, &capturedQuery{}, &mockPGXRows{err: errors.New("rows broke")}, nil)
		require.ErrorContains(t, err, "rows broke")
	})

	t.Run("bucket outside the edge array", func(t *testing.T) {
		_, err := run(t, &capturedQuery{}, &mockPGXRows{data: [][]any{{len(latencyEdges) + 2, int64(1)}}}, nil)
		require.ErrorContains(t, err, "invalid latency bucket")
	})

	t.Run("store without database", func(t *testing.T) {
		_, err := (&Store{}).ReadLatencyDistribution(context.Background(), LatencyDistributionQuery{})
		require.Error(t, err)
	})
}
