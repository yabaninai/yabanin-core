//go:build integration

package migrate

import (
	"testing"

	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

// guard_pack_state final-shape audit on the shared fixture stand. The
// baseline ships the final shape directly (a legacy-row backfill class has
// no step below the head), so the live contract is the row's fresh shape
// and the optimistic-concurrency trigger:
//   - a directly inserted row starts at revision 0 with empty manifests (the
//     column defaults; the baseline seeds no guard pack row),
//   - the first update from revision 0 is unguarded (the caller establishes
//     the revision baseline),
//   - every later update must increment revision by exactly one, or the
//     guard rejects it as stale.
//
// The single baseline down is covered by the down-side packet.
func TestGuardPackRevisionFinalShape_Integration(t *testing.T) {
	ctx := t.Context()
	pool := testdb.Postgres(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	exec := func(sql string) {
		t.Helper()
		_, err := tx.Exec(ctx, sql)
		require.NoError(t, err)
	}
	exec(`INSERT INTO guard_pack_state (id, active_version) VALUES (1, 'fresh@1')`)
	var fresh bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT active_version = 'fresh@1' AND revision = 0
	    AND active_manifest_sha256 = '' AND previous_manifest_sha256 = ''
	    FROM guard_pack_state WHERE id = 1`).Scan(&fresh))
	require.True(t, fresh)
	// The first update from revision 0 is unguarded and establishes the
	// baseline.
	exec("UPDATE guard_pack_state SET active_version = 'reviewed@1', revision = 1, active_manifest_sha256 = repeat('a',64)")
	// A later update that forgets the increment is rejected as stale.
	exec("SAVEPOINT stale")
	_, err = tx.Exec(ctx, "UPDATE guard_pack_state SET active_version = 'other@1'")
	require.ErrorContains(t, err, "stale guard pack revision")
	exec("ROLLBACK TO SAVEPOINT stale")
	// The exact +1 increment is admitted.
	exec("UPDATE guard_pack_state SET active_version = 'core', revision = 2, active_manifest_sha256 = ''")
}
