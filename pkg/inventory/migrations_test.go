package inventory

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

// TestInventoryAssetsBaselineFinalShape pins the shipped inventory registry
// on a baseline stand: the table exists, the closed-vocabulary checks are
// live (bad kind rejected, unknown confidence rejected, tombstone coupled
// to tombstoned_at) and a valid row lands. The former down→up cycle legs
// retired with the mid-chain target they exercised: the squashed set ships
// one pair whose down side is the full schema reset, covered by pkg/migrate's
// down-side guards rather than a per-table reversal.
func TestInventoryAssetsBaselineFinalShape(t *testing.T) {
	pool := testdb.Postgres(t) // full baseline incl. inventory_assets
	ctx := context.Background()

	require.True(t, tableExists(t, ctx, pool, "inventory_assets"), "baseline stand must carry the registry table")

	at := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx,
		`INSERT INTO inventory_assets (org_id, asset_key, kind, payload, source, confidence, first_seen, last_seen)
		 VALUES ('org-1', 'mcp_server:fs', 'mcp_server', '{"name":"fs"}', 'mcp_registry', 'high', $1, $1)`, at)
	require.NoError(t, err, "a valid row must land")

	_, err = pool.Exec(ctx,
		`INSERT INTO inventory_assets (org_id, asset_key, kind, payload, source, confidence, first_seen, last_seen)
		 VALUES ('org-1', 'x', 'vendor', '{}', 'mcp_registry', 'high', $1, $1)`, at)
	require.Error(t, err, "chk_inventory_assets_kind must reject an unknown kind")

	_, err = pool.Exec(ctx,
		`INSERT INTO inventory_assets (org_id, asset_key, kind, payload, source, confidence, first_seen, last_seen)
		 VALUES ('org-1', 'x', 'tool', '{}', 'mcp_registry', 'certain', $1, $1)`, at)
	require.Error(t, err, "chk_inventory_assets_confidence must reject an unknown confidence")

	// Tombstone shape coupling: tombstone without tombstoned_at is invalid.
	_, err = pool.Exec(ctx,
		`UPDATE inventory_assets SET tombstone = true WHERE asset_key = 'mcp_server:fs'`)
	require.Error(t, err, "chk_inventory_assets_tombstone must couple tombstone to tombstoned_at")
}

// TestEnsureSchemaIdempotentOverBaseline pins the two DDL homes against
// drift: the EnsureSchema bootstrap must be a no-op over the migrated
// table and must never disturb data. Pattern: TestBaselineMirrorsDurableSchema
// (pkg/secevents).
func TestEnsureSchemaIdempotentOverBaseline(t *testing.T) {
	pool := testdb.Postgres(t) // one stand: baseline applied by bootstrap
	ctx := context.Background()
	s := NewStore(pool)

	at := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	_, err := pool.Exec(ctx,
		`INSERT INTO inventory_assets (org_id, asset_key, kind, payload, source, confidence, first_seen, last_seen)
		 VALUES ('org-mirror', 'model:gpt-x', 'model', '{"m":1}', 'mcp_registry', 'high', $1, $1)`, at)
	require.NoError(t, err)

	require.NoError(t, s.EnsureSchema(ctx), "EnsureSchema is idempotent over the baseline table")
	require.NoError(t, s.EnsureSchema(ctx), "a second run stays a no-op")

	var n int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM inventory_assets WHERE org_id = 'org-mirror'").Scan(&n))
	require.Equal(t, 1, n, "bootstrap re-run must not disturb data")
}

func tableExists(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	// to_regclass answers NULL for missing relations instead of erroring.
	var exists bool
	err := pool.QueryRow(ctx, `SELECT to_regclass($1::text) IS NOT NULL`, "public."+name).Scan(&exists)
	require.NoError(t, err)
	return exists
}
