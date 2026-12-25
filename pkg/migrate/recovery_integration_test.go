//go:build integration

package migrate

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// Recovery narrative on real stands: failure, refusal, operator-assisted
// recovery, and the full down/up cycle across the schema-ownership seams,
// each staged the honest way — the states a real interrupted deployment
// produces, created by the driver itself rather than hand-made bookkeeping
// edits:
//
//  1. an apply that fails mid-flight (a poisoned 0001 up the server rejects
//     before its first real statement) leaves the driver's own dirty record
//     (version marked before execution, never cleaned after failure) and no
//     partial structures; the shipped runner refuses loudly on it, and after
//     the operator clears the dirty position to the true schema position —
//     the driver's NilVersion, written by `migrate force -1` — the re-run
//     applies the baseline cleanly. A forced 0 names a version the squashed
//     source does not carry, and the runner fail-closes on that ledger row,
//     which the test pins too;
//  2. a revert that fails mid-down leaves the driver's honest dirty record —
//     for the only shipped pair the interrupted full revert is recorded as
//     dirty at NilVersion (the postgres driver re-writes the nil version
//     with the dirty flag for exactly this case, golang-migrate#330) — with
//     the structure untouched; the force-then-retry recovery lands exactly
//     on the requested target (the empty ledger the full reset pins), and
//     the re-upgrade brings the dropped structure back empty.
//
// The single-row bookkeeping contract pinned by the boundary corpus
// (exactly one schema_migrations row at every versioned position) is asserted
// at every step. Docker is a hard prerequisite: the stands are not skipped.
//
// The 2026-12-25 squash collapsed the 45-migration chain into the single
// 0001_init pair, so the between-versions interruption class (a partial
// subset applied, the shipped runner resuming from a clean intermediate
// boundary) has no target left: there is no mid-chain position to interrupt
// at, and the resume test was retired with it. The former dirty-at-0
// intermediate record is gone with the chain: an interrupted revert of the
// single pair records dirty at NilVersion, and a forced-0 ledger row names a
// version no migration defines, which the runner fail-closes on. If the
// embedded head moves, the version probes must be re-pinned in the same
// change.

// extractEmbeddedSubset writes the embedded migration pairs through the named
// version (inclusive) into a fresh temp directory — the same file:// source
// shape the shipped runner builds — and returns the source URL. A
// reserved-absent version (a reservedGaps entry in mirror_numbering_test.go,
// currently none) would contribute nothing; the pair-count assertion is
// therefore per PRESENT version, not per version number.
func extractEmbeddedSubset(t *testing.T, through int) string {
	t.Helper()
	tmpDir := t.TempDir()
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	require.NoError(t, err, "the embedded migration set must be readable")
	versions := map[int]bool{}
	written := 0
	present := 0
	for _, e := range entries {
		m := migrationFileNameRe.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		ver, convErr := strconv.Atoi(m[1])
		require.NoError(t, convErr, "migration version must be numeric: %s", e.Name())
		if ver > through {
			continue
		}
		data, err := migrationsFS.ReadFile("migrations/" + e.Name())
		require.NoError(t, err, "embedded pair %s must be readable", e.Name())
		// 0600: read only by the migrator in this same process/user.
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, e.Name()), data, 0600))
		versions[ver] = true
		written++
		if strings.HasSuffix(e.Name(), ".up.sql") {
			present++
		}
	}
	require.Equal(t, 2*present, written,
		"the subset through %d must carry exactly an up/down pair per PRESENT version (reserved gaps carry none)", through)
	return "file://" + tmpDir
}

// corruptEmbeddedSubsetFile builds the subset through the named version but
// replaces one file's body with a leading statement the server rejects
// before any real statement of that file runs — so the failed step leaves no
// partial changes, the same recoverable position a real interrupted apply
// rolls back to. The pair is still shipped (the file source requires both
// directions), only its body is poisoned.
func corruptEmbeddedSubsetFile(t *testing.T, through int, fileName string) string {
	t.Helper()
	sourceURL := extractEmbeddedSubset(t, through)
	body, err := migrationsFS.ReadFile("migrations/" + fileName)
	require.NoError(t, err, "the poisoned pair must exist in the embedded set")
	poisoned := append([]byte("THIS STATEMENT MUST FAIL;\n"), body...)
	require.NoError(t, os.WriteFile(
		filepath.Join(strings.TrimPrefix(sourceURL, "file://"), fileName), poisoned, 0600))
	return sourceURL
}

// subsetMigrator opens a golang-migrate migrator over a subset source and the
// stand DSN — the same invocation the shipped runner uses, so every state it
// produces (including failures) is one the real deployment path can produce.
func subsetMigrator(t *testing.T, ctx context.Context, pgURI, sourceURL string) *migrate.Migrate {
	t.Helper()
	pool, err := Connect(ctx, pgURI, "test")
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	session, err := openMigrationSession(ctx, pool, sourceURL)
	require.NoError(t, err, "the subset source must build")
	t.Cleanup(func() { _ = session.close(nil) })
	m := session.m
	return m
}

// requireBookkeeping asserts the exact schema_migrations row — the driver
// keeps the table single-row at every versioned position.
func requireBookkeeping(t *testing.T, ctx context.Context, pool *pgxpool.Pool, wantVersion int64, wantDirty bool, msgAndArgs ...interface{}) {
	t.Helper()
	var version int64
	var dirty bool
	require.NoError(t, pool.QueryRow(ctx, "SELECT version, dirty FROM schema_migrations").Scan(&version, &dirty),
		"the bookkeeping row must exist and be single")
	require.Equal(t, wantVersion, version, append([]interface{}{"bookkeeping version"}, msgAndArgs...)...)
	require.Equal(t, wantDirty, dirty, append([]interface{}{"bookkeeping dirty flag"}, msgAndArgs...)...)
}

// TestRun_RecoversAfterRealFailedMigration — an apply that fails mid-flight
// (a poisoned 0001 up the server rejects before its first real statement):
// the driver records version 1 dirty and never cleans it, and no structure
// of the baseline exists. The shipped runner refuses loudly, the operator
// clears the dirty position with the force recovery against the true schema
// position (the driver's NilVersion — nothing applied — because the squashed
// source carries no version 0 for a `migrate force 0` row to name, and the
// runner fail-closes on that row instead of proceeding), and the re-run
// applies the baseline cleanly.
func TestRun_RecoversAfterRealFailedMigration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	dsn, pool, _ := spinBaselineStand(t, ctx)

	// The honest crash: golang-migrate marks the version dirty before running
	// the file and leaves it dirty when the file fails.
	poisoned := subsetMigrator(t, ctx, dsn,
		corruptEmbeddedSubsetFile(t, jointScenario.headVersion, "0001_init.up.sql"))
	require.Error(t, poisoned.Up(), "the poisoned 0001 must fail the apply mid-run")
	requireBookkeeping(t, ctx, pool, 1, true,
		"the failed apply must leave the driver's own dirty record")

	// The crashed apply must not have executed any statement of the poisoned
	// file: no baseline structure exists (the failed file rolled back whole).
	requireTableMissing(t, ctx, pool, "guard_pack_state",
		"the rejected migration file must leave no partial structures")

	// The shipped runner refuses loudly on the dirty record: no auto-heal.
	_, err := Run(ctx, dsn, "sg")
	require.Error(t, err, "the runner must refuse a dirty database")
	require.Contains(t, err.Error(), "Dirty database version 1",
		"the refusal must name the dirty position")
	requireBookkeeping(t, ctx, pool, 1, true,
		"the refusal must not auto-heal the dirty record")

	// Operator recovery: the squashed source carries no version 0, so the
	// plausible `migrate force 0` row is a position no migration defines —
	// the runner must fail closed on it, never silently proceed. The true
	// schema position is the driver's NilVersion (`migrate force -1`), which
	// removes the ledger row entirely; the re-run then applies the baseline
	// from scratch.
	full := subsetMigrator(t, ctx, dsn, extractEmbeddedSubset(t, jointScenario.headVersion))
	require.NoError(t, full.Force(0), "the forced-0 recovery attempt must write the ledger row")
	requireBookkeeping(t, ctx, pool, 0, false)
	_, err = Run(ctx, dsn, "sg")
	require.Error(t, err, "the runner must refuse a ledger row the migration source cannot migrate from")
	require.Contains(t, err.Error(), "no migration found for version 0",
		"the forced-0 refusal must name the undefined version")
	requireBookkeeping(t, ctx, pool, 0, false,
		"the refusal must leave the forced-0 row untouched")
	require.NoError(t, full.Force(-1), "the true schema position is NilVersion: force -1 must clear the row")
	var ledgerRows int
	require.NoError(t, pool.QueryRow(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&ledgerRows))
	require.Equal(t, 0, ledgerRows, "force -1 must remove the ledger row entirely (NilVersion)")

	res, err := Run(ctx, dsn, "sg")
	require.NoError(t, err, "the re-run must apply the baseline from the recovered position")
	require.Equal(t, int64(jointScenario.headVersion), res.Version)
	require.Equal(t, 1, res.Applied)

	// No duplicates: exactly one bookkeeping row and the baseline structure
	// present exactly once.
	requireBookkeeping(t, ctx, pool, int64(jointScenario.headVersion), false)
	requireTableExists(t, dsn, "guard_pack_state")
}

// TestDown_ResumesInterruptedRevert — a revert that fails mid-down (a
// poisoned 0001 down file): the interrupted full revert of the only shipped
// pair is recorded dirty at the driver's NilVersion (the postgres driver
// re-writes the nil version with the dirty flag before running the down
// file, golang-migrate#330 — the former intermediate 0 row is gone with the
// squashed chain), with the baseline structure untouched (the down never
// completed a statement). The runner refuses, the operator forces the true
// position and retries, the revert lands exactly on the requested target —
// the empty ledger the full reset pins — and the re-upgrade completes the
// cycle with the dropped structure back empty.
func TestDown_ResumesInterruptedRevert(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	dsn, pool, _ := spinBaselineStand(t, ctx)

	up, err := Run(ctx, dsn, "sg")
	require.NoError(t, err)
	require.Equal(t, int64(jointScenario.headVersion), up.Version)
	_, err = pool.Exec(ctx,
		`INSERT INTO organizations (name, slug) VALUES ('Revert Org', 'revert-org')`)
	require.NoError(t, err)
	requireRowCount(t, ctx, pool, "organizations", 1, "before the interrupted revert")

	// The honest mid-revert crash: the driver marks the reverted-to position
	// (NilVersion for a full reset of the only pair) dirty before running the
	// down file, and the poisoned 0001 down fails before its first real
	// statement — the true schema position stays 1, with its structure
	// untouched.
	poisoned := subsetMigrator(t, ctx, dsn,
		corruptEmbeddedSubsetFile(t, jointScenario.headVersion, "0001_init.down.sql"))
	require.Error(t, poisoned.Down(),
		"the poisoned 0001 down must fail the revert before anything drops")
	requireBookkeeping(t, ctx, pool, -1, true,
		"the failed revert must leave the driver's dirty record at the reverted-to NilVersion position")
	requireTableExists(t, dsn, "guard_pack_state")
	requireTableExists(t, dsn, "batch_files")

	// The shipped runner refuses loudly on the dirty record.
	_, err = Run(ctx, dsn, "sg")
	require.Error(t, err, "the runner must refuse a dirty database mid-revert")
	require.Contains(t, err.Error(), "Dirty database version -1")

	// Operator recovery: force the true position (1 — its down never
	// completed a statement), then retry the revert to the exact target with
	// the real files.
	full := subsetMigrator(t, ctx, dsn, extractEmbeddedSubset(t, jointScenario.headVersion))
	require.NoError(t, full.Force(1), "the force recovery must clear the dirty position")
	require.NoError(t, full.Down(), "the retried revert must land on the target")
	var ledgerRows int
	require.NoError(t, pool.QueryRow(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&ledgerRows))
	require.Equal(t, 0, ledgerRows,
		"the retried revert must land on the requested target: the full reset leaves no ledger row")
	requireTableMissing(t, ctx, pool, "guard_pack_state",
		"the retried revert must complete the drop")
	requireTableMissing(t, ctx, pool, "organizations",
		"the retried revert must drop the whole baseline structure")

	// The cycle completes: re-upgrade to the head, structure back empty, probe
	// row discarded by design (the full reset drops it with the structure —
	// deleted data is not restored), bookkeeping single-row.
	res, err := Run(ctx, dsn, "sg")
	require.NoError(t, err)
	require.Equal(t, int64(jointScenario.headVersion), res.Version)
	requireBookkeeping(t, ctx, pool, int64(jointScenario.headVersion), false)
	requireRowCount(t, ctx, pool, "guard_pack_state", 0,
		"the re-created structure starts empty: deleted data is not restored")
	requireRowCount(t, ctx, pool, "organizations", 0,
		"the probe row is discarded by the full reset: deleted data is not restored")
}
