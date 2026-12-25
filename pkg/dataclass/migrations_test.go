package dataclass

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/testdb"
)

// TestDataclassTaxonomiesBaselineFinalShape pins the shipped taxonomy table
// on a baseline stand: the exact column vocabulary and order, the house RLS
// posture (ENABLE, deliberately without FORCE — bypass roles keep access by
// design) and the single org_isolation policy, plus a live row with the
// version default. The former down→up cycle legs retired with the mid-chain
// target they exercised: the squashed set ships one pair whose down side is
// the full schema reset, covered by pkg/migrate's down-side guards rather
// than a per-table reversal. Pattern: pkg/inventory
// TestInventoryAssetsBaselineFinalShape, itself the pkg/secevents precedent.
func TestDataclassTaxonomiesBaselineFinalShape(t *testing.T) {
	pool := testdb.Postgres(t) // full baseline incl. dataclass_taxonomies
	ctx := context.Background()

	require.True(t, tableExists(t, pool, "dataclass_taxonomies"),
		"baseline stand must carry the taxonomy table")

	// Vocabulary and RLS posture as shipped.
	require.Equal(t, []string{"org_id", "version", "labels", "updated_at", "updated_by"},
		tableColumns(t, pool, "dataclass_taxonomies"),
		"column set and order must match the store's expectations")
	require.True(t, rlsEnabled(t, pool, "dataclass_taxonomies"), "RLS must be enabled")
	require.Equal(t, []string{"org_isolation"}, tablePolicies(t, pool, "dataclass_taxonomies"),
		"exactly the house org_isolation policy (the 0001 pattern)")

	// A live row lands, defaults hold.
	var orgID string
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO organizations (name, slug) VALUES ('dc-cycle', 'dc-cycle') RETURNING id::text`).Scan(&orgID))
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM organizations WHERE id::text = $1`, orgID)
	})
	var version int64
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO dataclass_taxonomies (org_id, labels, updated_by)
		VALUES ($1::uuid, '[{"key":"a"}]'::jsonb, 'cycle-test')
		RETURNING version`, orgID).Scan(&version))
	require.Equal(t, int64(1), version, "version defaults to 1 (bigint NOT NULL DEFAULT 1)")
}

func tableExists(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var exists bool
	require.NoError(t, pool.QueryRow(context.Background(), `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema = 'public' AND table_name = $1)`, name).Scan(&exists))
	return exists
}

func tableColumns(t *testing.T, pool *pgxpool.Pool, name string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT column_name FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = $1
		ORDER BY ordinal_position`, name)
	require.NoError(t, err)
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		require.NoError(t, rows.Scan(&c))
		cols = append(cols, c)
	}
	require.NoError(t, rows.Err())
	return cols
}

func rlsEnabled(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var enabled bool
	require.NoError(t, pool.QueryRow(context.Background(), `
		SELECT relrowsecurity FROM pg_class
		WHERE relname = $1 AND relnamespace = 'public'::regnamespace`, name).Scan(&enabled))
	return enabled
}

func tablePolicies(t *testing.T, pool *pgxpool.Pool, name string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT policyname FROM pg_policies
		WHERE schemaname = 'public' AND tablename = $1
		ORDER BY policyname`, name)
	require.NoError(t, err)
	defer rows.Close()
	var pols []string
	for rows.Next() {
		var p string
		require.NoError(t, rows.Scan(&p))
		pols = append(pols, p)
	}
	require.NoError(t, rows.Err())
	return pols
}
