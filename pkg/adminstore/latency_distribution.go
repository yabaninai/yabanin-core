package adminstore

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

// latencyDistributionMaxWindow matches the raw analytics window: the read
// scans retained request_logs rows and never a rollup.
const latencyDistributionMaxWindow = 93 * 24 * time.Hour

// latencyDistributionReadTimeout mirrors the analytics statement_timeout so
// both raw reads fail within the same bound.
const latencyDistributionReadTimeout = 5 * time.Second

// latencyEdges are the fixed bucket boundaries in milliseconds. width_bucket
// numbers the bucket that starts at each edge from 1, puts every duration at
// or above the last edge into bucket len(latencyEdges), and returns 0 below
// the first edge.
var latencyEdges = [...]int32{0, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000}

// LatencyDistributionQuery is a validated single-org histogram query.
type LatencyDistributionQuery struct {
	scope  LatencyDistributionScope
	filter *RequestQuery
}

// LatencyDistributionScope echoes the org, window and filter a distribution covers.
type LatencyDistributionScope struct {
	OrgID  string    `json:"org_id"`
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	Filter string    `json:"filter"`
}

// LatencyBucket is one half-open [lower_ms, upper_ms) interval; the last
// bucket has no upper bound.
type LatencyBucket struct {
	LowerMs int32  `json:"lower_ms"`
	UpperMs *int32 `json:"upper_ms"`
	Count   int64  `json:"count"`
}

// LatencyDistributionCoverage states what the buckets leave out.
type LatencyDistributionCoverage struct {
	KnownDurationRequests   int64  `json:"known_duration_requests"`
	UnknownDurationRequests int64  `json:"unknown_duration_requests"`
	Sampled                 bool   `json:"sampled"`
	Population              string `json:"population"`
	// LateRows stays null: request_logs records the event time, not an
	// arrival time, so rows delivered late cannot be counted.
	LateRows *int64 `json:"late_rows"`
}

// LatencyDistribution is the JSON body of GET /api/analytics/latency/distribution.
type LatencyDistribution struct {
	Query            LatencyDistributionScope    `json:"query"`
	Buckets          []LatencyBucket             `json:"buckets"`
	TotalRequests    int64                       `json:"total_requests"`
	P50Ms            *float64                    `json:"p50_ms"`
	P95Ms            *float64                    `json:"p95_ms"`
	P99Ms            *float64                    `json:"p99_ms"`
	PercentileMethod string                      `json:"percentile_method"`
	Coverage         LatencyDistributionCoverage `json:"coverage"`
}

// ParseLatencyDistributionQuery validates the latency distribution query
// string: a canonical org UUID, a window of at most 93 days and an optional
// metadata filter.
func ParseLatencyDistributionQuery(v url.Values) (LatencyDistributionQuery, error) {
	for key, values := range v {
		switch key {
		case "org_id", "from", "to", "filter":
		default:
			return LatencyDistributionQuery{}, aqErr("invalid_parameter", "only org_id, from, to and filter are supported")
		}
		if len(values) != 1 {
			return LatencyDistributionQuery{}, aqErr("invalid_parameter", key+" must not be repeated")
		}
	}
	orgID, err := latencyDistributionOrg(v.Get("org_id"))
	if err != nil {
		return LatencyDistributionQuery{}, err
	}
	from, to, err := analyticsQueryRange(v)
	if err != nil {
		return LatencyDistributionQuery{}, err
	}
	if to.Sub(from) > latencyDistributionMaxWindow {
		return LatencyDistributionQuery{}, aqErr("range_too_large", "latency distribution covers at most 93 days")
	}
	text := strings.TrimSpace(v.Get("filter"))
	filter, err := latencyDistributionFilter(text)
	if err != nil {
		return LatencyDistributionQuery{}, err
	}
	return LatencyDistributionQuery{
		scope:  LatencyDistributionScope{OrgID: orgID, From: from.UTC(), To: to.UTC(), Filter: text},
		filter: filter,
	}, nil
}

// latencyDistributionOrg admits only a canonical nonzero UUID: the value is
// cast to uuid in SQL, where anything else would surface as a server error.
func latencyDistributionOrg(raw string) (string, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil || id.String() != raw {
		return "", aqErr("invalid_org", "org_id must be a canonical nonzero UUID")
	}
	return raw, nil
}

// latencyDistributionFilter accepts predicates over request metadata only:
// analytics.read alone does not permit predicates on protected payloads or
// tool facts, and the window comes from from/to rather than a time clause.
func latencyDistributionFilter(text string) (*RequestQuery, error) {
	if text == "" {
		return yqlNoQuery, nil
	}
	filter, err := analyticsQueryFilter(text)
	if err != nil {
		return nil, err
	}
	if filter.Order != nil || !latencyFilterAllowed(filter.root) {
		return nil, aqErr("invalid_filter", "use request metadata filters only; set the window with from and to")
	}
	return filter, nil
}

func latencyFilterAllowed(node yqlNode) bool {
	switch n := node.(type) {
	case *yqlClause:
		if n.field.kind == yqlLabel {
			return true
		}
		switch n.field.name {
		case "request", "model", "model_requested", "status", "cost", "tokens", "tokens_in", "tokens_out",
			"latency", "ttft", "retries", "attempts", "task", "agent", "session", "cache":
			return true
		}
	case *yqlBinary:
		return latencyFilterAllowed(n.l) && latencyFilterAllowed(n.r)
	case *yqlNot:
		return latencyFilterAllowed(n.child)
	}
	return false
}

const latencyDistributionSQL = `SELECT
	CASE WHEN rl.duration_ms > 0 THEN width_bucket(rl.duration_ms, $4::integer[]) ELSE 0 END AS bucket,
	count(*)
	FROM request_logs rl
	WHERE rl.org_id = $1::uuid AND rl.created_at >= $2 AND rl.created_at < $3
	  AND COALESCE(rl.ab_group, '') <> 'shadow'`

// latencyCounts holds the rows without a measured duration at index 0 and
// the width_bucket result of every other row at its bucket number.
type latencyCounts [len(latencyEdges) + 1]int64

// ReadLatencyDistribution aggregates one retained-row snapshot without
// exporting requests.
func (s *Store) ReadLatencyDistribution(ctx context.Context, q LatencyDistributionQuery) (*LatencyDistribution, error) {
	if s.db == nil || q.scope.OrgID == "" {
		return nil, fmt.Errorf("latency distribution requires a database and validated query")
	}
	ctx, cancel := context.WithTimeout(ctx, latencyDistributionReadTimeout)
	defer cancel()
	counts, err := readLatencyCounts(ctx, s.db, q)
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, ErrAnalyticsTimeout
	}
	if err != nil {
		return nil, fmt.Errorf("read latency distribution: %w", mapAnalyticsTimeout(err))
	}
	return shapeLatencyDistribution(q.scope, counts), nil
}

func readLatencyCounts(ctx context.Context, db RequestQueryRunner, q LatencyDistributionQuery) (latencyCounts, error) {
	args := []any{q.scope.OrgID, dbTimeGrid(q.scope.From), dbTimeGrid(q.scope.To), latencyEdges[:]}
	sql := latencyDistributionSQL
	if fragment, withFilter := q.filter.whereSQL(args); fragment != "" {
		sql += " AND " + fragment
		args = withFilter
	}
	rows, err := db.Query(ctx, sql+" GROUP BY 1", args...)
	if err != nil {
		return latencyCounts{}, err
	}
	defer rows.Close()
	var counts latencyCounts
	for rows.Next() {
		var bucket int
		var count int64
		if err := rows.Scan(&bucket, &count); err != nil {
			return latencyCounts{}, err
		}
		if bucket < 0 || bucket >= len(counts) {
			return latencyCounts{}, fmt.Errorf("invalid latency bucket %d", bucket)
		}
		counts[bucket] = count
	}
	return counts, rows.Err()
}

func shapeLatencyDistribution(scope LatencyDistributionScope, counts latencyCounts) *LatencyDistribution {
	buckets := make([]LatencyBucket, len(latencyEdges))
	var known int64
	for i, count := range counts[1:] {
		buckets[i] = LatencyBucket{LowerMs: latencyEdges[i], Count: count}
		if i+1 < len(latencyEdges) {
			upper := latencyEdges[i+1]
			buckets[i].UpperMs = &upper
		}
		known += count
	}
	return &LatencyDistribution{
		Query: scope, Buckets: buckets, TotalRequests: known + counts[0],
		P50Ms:            latencyQuantile(buckets, known, 0.50),
		P95Ms:            latencyQuantile(buckets, known, 0.95),
		P99Ms:            latencyQuantile(buckets, known, 0.99),
		PercentileMethod: "linear_within_bucket",
		Coverage: LatencyDistributionCoverage{
			KnownDurationRequests: known, UnknownDurationRequests: counts[0],
			Population: "retained_matching_rows",
		},
	}
}

// latencyQuantile places quantile * known at its rank, takes the first bucket
// whose cumulative count reaches that rank and interpolates linearly inside
// it. The open top bucket and an empty population have no estimate.
func latencyQuantile(buckets []LatencyBucket, known int64, quantile float64) *float64 {
	rank := float64(known) * quantile
	var before int64
	for _, b := range buckets {
		through := before + b.Count
		if b.Count > 0 && rank <= float64(through) {
			if b.UpperMs == nil {
				return nil
			}
			fraction := (rank - float64(before)) / float64(b.Count)
			estimate := float64(b.LowerMs) + fraction*float64(*b.UpperMs-b.LowerMs)
			return &estimate
		}
		before = through
	}
	return nil
}
