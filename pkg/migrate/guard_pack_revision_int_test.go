//go:build integration

package migrate

import (
	"testing"

	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

func TestGuardPackRevisionMigration_Integration(t *testing.T) {
	ctx := t.Context()
	pool := testdb.Postgres(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	down, err := migrationsFS.ReadFile("migrations/0040_guard_pack_revision.down.sql")
	require.NoError(t, err)
	up, err := migrationsFS.ReadFile("migrations/0040_guard_pack_revision.up.sql")
	require.NoError(t, err)
	exec := func(sql string) {
		t.Helper()
		_, err := tx.Exec(ctx, sql)
		require.NoError(t, err)
	}
	exec("DELETE FROM guard_pack_state")
	exec(string(down))
	exec("INSERT INTO guard_pack_state (id, active_version) VALUES (1, 'legacy@1')")
	exec(string(up))
	var legacy bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT active_version = 'legacy@1' AND revision = 0
	    AND active_manifest_sha256 = '' FROM guard_pack_state WHERE id = 1`).Scan(&legacy))
	require.True(t, legacy)
	exec("UPDATE guard_pack_state SET active_version = 'reviewed@1', revision = 1, active_manifest_sha256 = repeat('a',64)")
	exec("SAVEPOINT stale")
	_, err = tx.Exec(ctx, "UPDATE guard_pack_state SET active_version = 'other@1'")
	require.ErrorContains(t, err, "stale guard pack revision")
	exec("ROLLBACK TO SAVEPOINT stale")
	_, err = tx.Exec(ctx, string(down))
	require.ErrorContains(t, err, "restore built-in guard hooks")
	exec("ROLLBACK TO SAVEPOINT stale")
	exec("UPDATE guard_pack_state SET active_version = 'core', revision = 2, active_manifest_sha256 = ''")
	exec(string(down))
}
