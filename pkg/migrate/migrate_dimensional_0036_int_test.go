//go:build integration

package migrate

// 0036_dimensional_lineage_index lifecycle audit on a disposable database
// (Docker/testcontainers, same gate as the 0035 cycle audit):
//   - the fresh install runs through the index migration and lands at the
//     0036 head with the lineage index present,
//   - the down to 0035 drops ONLY the index — the dimensional table and its
//     rows survive untouched (the index is pure additive structure),
//   - re-upgrading restores the index with the data still in place.
//
// The index is deliberately non-unique: the CM-00-03 lineage gate must be
// able to OBSERVE multiple same-tenant candidates for one component_id (its
// ambiguity verdict), which a unique index would turn into an admission
// failure instead.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	testpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// TestRun_DimensionalLineageIndexUpDownReupgrade runs the 0036 cycle
// against a fresh container.
func TestRun_DimensionalLineageIndexUpDownReupgrade(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	container, err := testpostgres.Run(ctx, "pgvector/pgvector:pg16",
		testpostgres.WithDatabase("yabanin"),
		testpostgres.WithUsername("postgres"),
		testpostgres.WithPassword("postgres"),
	)
	require.NoError(t, err, "docker/testcontainers must be available for the 0036 cycle audit")
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })

	host, err := container.Host(ctx)
	require.NoError(t, err)
	port, err := container.MappedPort(ctx, "5432")
	require.NoError(t, err)
	parts := strings.Split(port.Port(), "/")
	connStr := fmt.Sprintf("postgres://postgres:postgres@%s:%s/yabanin?sslmode=disable", host, parts[0])

	waitPool, err := pgxpool.New(ctx, connStr)
	require.NoError(t, err)
	t.Cleanup(func() { waitPool.Close() })
	waitForDBReady(t, ctx, waitPool)

	// Fresh install: the full set including 0036 applies.
	up1, err := Run(ctx, connStr, "sg")
	require.NoError(t, err, "initial upgrade should apply the full schema")
	require.EqualValues(t, 36, up1.Version, "the fresh install must land at the 0036 head")
	requireTableExists(t, connStr, "dimensional_components")
	requireLineageIndexPresent(t, ctx, connStr, true,
		"the 0036 up must create the lineage lookup index")

	// Seed one dimensional row: the index is structure, the data must
	// survive the index's own cycle untouched.
	p := mustPool(t, connStr)
	seedDimensionalAndMoneyRow(t, ctx, p)
	var dimRow string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT row_to_json(dc)::text FROM dimensional_components dc
		 WHERE dc.component_id = 'comp-cycle'`).Scan(&dimRow))

	// Down to 0035: the index is gone, the table and its row survive.
	down1, err := Down(ctx, connStr, "sg", 35)
	require.NoError(t, err, "downgrade to 0035 should succeed")
	require.EqualValues(t, 35, down1.Version)
	requireLineageIndexPresent(t, ctx, connStr, false,
		"the 0036 down must drop the lineage index (structural reverse)")
	requireTableExists(t, connStr, "dimensional_components")
	var dimRowAfterDown string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT row_to_json(dc)::text FROM dimensional_components dc
		 WHERE dc.component_id = 'comp-cycle'`).Scan(&dimRowAfterDown))
	require.Equal(t, dimRow, dimRowAfterDown, "the dimensional row must survive the 0036 down bit-for-bit")

	// Re-upgrade to the 0036 head: the index is back, the data unchanged.
	up2, err := Run(ctx, connStr, "sg")
	require.NoError(t, err, "re-upgrade should succeed")
	require.EqualValues(t, 36, up2.Version)
	requireLineageIndexPresent(t, ctx, connStr, true,
		"re-upgrading must restore the lineage index")
	var dimRowAfterUp string
	require.NoError(t, p.QueryRow(ctx,
		`SELECT row_to_json(dc)::text FROM dimensional_components dc
		 WHERE dc.component_id = 'comp-cycle'`).Scan(&dimRowAfterUp))
	require.Equal(t, dimRow, dimRowAfterUp, "the dimensional row must survive the whole cycle bit-for-bit")
}

// requireLineageIndexPresent asserts the 0036 index's presence directly in
// pg_indexes (independent of any Go-side migration bookkeeping).
func requireLineageIndexPresent(t *testing.T, ctx context.Context, connStr string, want bool, msg string) {
	t.Helper()
	p := mustPool(t, connStr)
	var n int64
	require.NoError(t, p.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes
		 WHERE schemaname = 'public' AND indexname = 'idx_dimensional_components_lineage'`).Scan(&n))
	if want {
		require.EqualValues(t, 1, n, msg)
		return
	}
	require.Zero(t, n, msg)
}
