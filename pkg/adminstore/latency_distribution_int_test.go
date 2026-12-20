package adminstore

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

type latencyDistributionFixture struct {
	OrgA, OrgB string
}

// seedLatencyDistributionFixture seeds org A with one row per asserted bucket
// edge, a zero-duration refusal, a shadow mirror and a row outside the main
// window, and org B with a single row that must never leak into org A.
func seedLatencyDistributionFixture(t *testing.T, pool *pgxpool.Pool) *latencyDistributionFixture {
	t.Helper()
	ctx := context.Background()
	token := fmt.Sprintf("ld08%x", time.Now().UnixNano())
	fx := &latencyDistributionFixture{}
	for _, org := range []struct {
		id   *string
		slug string
	}{{&fx.OrgA, "a"}, {&fx.OrgB, "b"}} {
		require.NoError(t, pool.QueryRow(ctx,
			"INSERT INTO organizations (name, slug) VALUES ($1, $2) RETURNING id::text",
			token+"-org-"+org.slug, token+"-org-"+org.slug).Scan(org.id))
	}

	at := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	rows := []struct {
		orgA       bool
		model      string
		status     int
		durationMs int
		abGroup    string
		offset     time.Duration
	}{
		{true, "m-fast", 200, 10, "", 0},
		{true, "m-fast", 200, 25, "", 0}, // the lower edge of [25,50) belongs to it
		{true, "m-slow", 200, 49, "", 0},
		{true, "m-slow", 200, 50, "", 0},
		{true, "m-fast", 200, 240, "", 0},
		{true, "m-slow", 200, 250, "", 0},
		{true, "m-slow", 200, 59999, "", 0},
		{true, "m-slow", 200, 60000, "", 0}, // the lower edge of the open bucket
		{true, "m-fast", 429, 0, "", 0},     // budget refusal: no measured duration
		{true, "m-fast", 200, 1000, "shadow", 0},
		{true, "m-fast", 200, 10, "", 9 * 24 * time.Hour},
		{false, "m-fast", 200, 10, "", 0},
	}
	orgs := map[bool]string{true: fx.OrgA, false: fx.OrgB}
	for i, r := range rows {
		_, err := pool.Exec(ctx, `
			INSERT INTO request_logs (org_id, home_region, model_requested, model_used, status_code, duration_ms,
			  tokens_in, tokens_out, request_id, created_at, ab_group)
			VALUES ($1::uuid, 'GLOBAL', $2, $2, $3, $4, 1, 1, $5, $6, NULLIF($7, ''))`,
			orgs[r.orgA], r.model, r.status, r.durationMs, fmt.Sprintf("%s-%d", token, i), at.Add(r.offset), r.abGroup)
		require.NoError(t, err, "seed request_logs row %d", i)
	}

	t.Cleanup(func() {
		orgList := []string{fx.OrgA, fx.OrgB}
		for _, q := range []string{
			`DELETE FROM request_logs WHERE org_id::text = ANY($1)`,
			`DELETE FROM organizations WHERE id::text = ANY($1)`,
		} {
			if _, err := pool.Exec(ctx, q, orgList); err != nil {
				t.Errorf("latency distribution fixture cleanup: %v", err)
			}
		}
	})
	return fx
}

func latencyDistributionQuery(t *testing.T, org, from, to, filter string) LatencyDistributionQuery {
	t.Helper()
	v := url.Values{"org_id": {org}, "from": {from}, "to": {to}}
	if filter != "" {
		v.Set("filter", filter)
	}
	q, err := ParseLatencyDistributionQuery(v)
	require.NoError(t, err)
	return q
}

func requireBucketCounts(t *testing.T, got *LatencyDistribution, want []int64) {
	t.Helper()
	counts := make([]int64, 0, len(got.Buckets))
	for _, b := range got.Buckets {
		counts = append(counts, b.Count)
	}
	require.Equal(t, want, counts)
}

func TestStore_ReadLatencyDistribution_Integration(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	fx := seedLatencyDistributionFixture(t, pool)
	ctx := context.Background()
	const from, to = "2026-09-01T00:00:00Z", "2026-09-08T00:00:00Z"

	got, err := store.ReadLatencyDistribution(ctx, latencyDistributionQuery(t, fx.OrgA, from, to, ""))
	require.NoError(t, err)

	// Shadow, out-of-window and foreign-org rows are absent; the refusal is
	// counted once, outside the buckets.
	requireBucketCounts(t, got, []int64{1, 2, 1, 1, 1, 0, 0, 0, 0, 0, 1, 1})
	require.Equal(t, int64(9), got.TotalRequests)
	require.Equal(t, int64(8), got.Coverage.KnownDurationRequests)
	require.Equal(t, int64(1), got.Coverage.UnknownDurationRequests)
	require.False(t, got.Coverage.Sampled)
	require.Nil(t, got.Coverage.LateRows)
	require.Equal(t, "linear_within_bucket", got.PercentileMethod)
	lowers := make([]int32, 0, len(got.Buckets))
	for _, b := range got.Buckets {
		lowers = append(lowers, b.LowerMs)
	}
	require.Equal(t, []int32{0, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000}, lowers)
	require.Nil(t, got.Buckets[11].UpperMs, "the bucket at 60000 ms is open")

	// The median rank (4 of 8) lands exactly on the [50,100) cumulative
	// edge; the tail ranks fall into the open bucket and stay null.
	requireLatencyValue(t, 100, got.P50Ms)
	require.Nil(t, got.P95Ms)
	require.Nil(t, got.P99Ms)

	t.Run("filter narrows the population", func(t *testing.T) {
		slow, err := store.ReadLatencyDistribution(ctx, latencyDistributionQuery(t, fx.OrgA, from, to, "model = m-slow"))
		require.NoError(t, err)
		requireBucketCounts(t, slow, []int64{0, 1, 1, 0, 1, 0, 0, 0, 0, 0, 1, 1})
		require.Equal(t, int64(5), slow.TotalRequests)
		require.Equal(t, int64(0), slow.Coverage.UnknownDurationRequests)
		requireLatencyValue(t, 375, slow.P50Ms)

		// A latency predicate keeps the zero-duration refusal as unknown.
		bounded, err := store.ReadLatencyDistribution(ctx, latencyDistributionQuery(t, fx.OrgA, from, to, "latency < 60000"))
		require.NoError(t, err)
		requireBucketCounts(t, bounded, []int64{1, 2, 1, 1, 1, 0, 0, 0, 0, 0, 1, 0})
		require.Equal(t, int64(8), bounded.TotalRequests)
		require.Equal(t, int64(1), bounded.Coverage.UnknownDurationRequests)
		requireLatencyValue(t, 75, bounded.P50Ms)
		requireLatencyValue(t, 49500, bounded.P95Ms)
		requireLatencyValue(t, 57900, bounded.P99Ms)
	})

	t.Run("org isolation", func(t *testing.T) {
		other, err := store.ReadLatencyDistribution(ctx, latencyDistributionQuery(t, fx.OrgB, from, to, ""))
		require.NoError(t, err)
		requireBucketCounts(t, other, []int64{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
		require.Equal(t, int64(1), other.TotalRequests)
		requireLatencyValue(t, 12.5, other.P50Ms)
		requireLatencyValue(t, 23.75, other.P95Ms)
		requireLatencyValue(t, 24.75, other.P99Ms)
	})

	t.Run("empty window is an honest zero", func(t *testing.T) {
		empty, err := store.ReadLatencyDistribution(ctx,
			latencyDistributionQuery(t, fx.OrgA, "2026-10-01T00:00:00Z", "2026-10-08T00:00:00Z", ""))
		require.NoError(t, err)
		requireBucketCounts(t, empty, []int64{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
		require.Equal(t, int64(0), empty.TotalRequests)
		require.Nil(t, empty.P50Ms)
		require.Nil(t, empty.P95Ms)
		require.Nil(t, empty.P99Ms)
	})
}

func TestStore_ReadLatencyDistribution_Integration_WindowBounds(t *testing.T) {
	pool := openAdminTestPool(t)
	store := New(pool, slog.Default(), nil)
	fx := seedLatencyDistributionFixture(t, pool)
	ctx := context.Background()
	total := func(from, to string) int64 {
		t.Helper()
		got, err := store.ReadLatencyDistribution(ctx, latencyDistributionQuery(t, fx.OrgA, from, to, ""))
		require.NoError(t, err)
		return got.TotalRequests
	}

	// The fixture's late row sits at 2026-09-10T10:00:00Z: created_at is
	// compared as >= from and < to.
	require.Equal(t, int64(1), total("2026-09-10T10:00:00Z", "2026-09-10T10:00:01Z"))
	require.Equal(t, int64(0), total("2026-09-10T10:00:00.000001Z", "2026-09-10T10:00:01Z"))
	require.Equal(t, int64(0), total("2026-09-10T00:00:00Z", "2026-09-10T10:00:00Z"))
	require.Equal(t, int64(10), total("2026-09-01T00:00:00Z", "2026-09-11T00:00:00Z"))
}
