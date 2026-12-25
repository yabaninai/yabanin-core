//go:build integration

package migrate

import (
	"context"
	"io"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	testpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

// Fresh install vs the down/up round trip — live schema parity. Two
// disposable pgvector stands go through the shipped seams only:
//
//  1. fresh install: migrate.Run applies the whole embedded set
//     and records the pinned head;
//  2. down/up round trip: the same full Run, then the documented full reset
//     (Down to 0 — the only downgrade target in the squashed set), then the
//     re-upgrade;
//
// then pg_dump --schema-only of both stands must be byte-identical (after
// guard-token normalization): the round trip walks the same embedded files
// (sync test) through the same runner, so a structural difference would have
// to originate inside that set. A sensitivity arm mutates one stand
// afterwards and proves the comparison actually notices a schema difference,
// so an empty or vacuous equality can never pass silently. Down migrations
// make no data-restoration promise anywhere on this path (structural
// reverses only; 0001_init.down is an honest full reset).
//
// The 2026-12-25 squash collapsed the 45-migration chain into the single
// 0001_init pair, so the stamp-1 upgrade cohort (a stand recorded at the old
// baseline-only stamp, upgraded to the head by the shared 0002..head
// incrementals) no longer exists: a fresh install applies the same baseline
// the former cohort converged onto, and the surviving parity question is the
// round trip.
//
// Docker is a hard prerequisite: the stands are not skipped.

// schemaOnlyDump runs pg_dump --schema-only inside the stand's own container
// (the postgres image ships the matching pg_dump for the exact server
// version) and returns the dump bytes. Writing to a file inside the container
// keeps the compared bytes free of stdout/stderr stream multiplexing.
func schemaOnlyDump(t *testing.T, ctx context.Context, container *testpostgres.PostgresContainer) []byte {
	t.Helper()
	const dumpPath = "/tmp/parity_schema_only.sql"
	code, _, err := container.Exec(ctx, []string{"sh", "-c",
		"pg_dump --schema-only 'postgres://postgres:postgres@127.0.0.1:5432/yabanin?sslmode=disable' > " + dumpPath})
	require.NoError(t, err, "pg_dump exec must run")
	require.Equal(t, 0, code, "pg_dump --schema-only must exit 0")
	reader, err := container.CopyFileFromContainer(ctx, dumpPath)
	require.NoError(t, err, "the schema dump must be copyable out of the stand")
	dump, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	return dump
}

// dumpGuardRe matches the per-run psql guard meta-commands this pg_dump emits
// as CVE-2025-8714 hardening: "\restrict <random-token>" at the top and
// "\unrestrict <random-token>" at the end. The token is fresh for every dump
// invocation (verified: two dumps of the same database differ only there) and
// carries no schema information, so exactly these lines are dropped from both
// dumps before the byte comparison; every other byte must match.
var dumpGuardRe = regexp.MustCompile(`(?m)^\\(?:un)?restrict .*\n?`)

// normalizeDumpGuards strips the per-run guard meta-commands from a dump.
func normalizeDumpGuards(dump []byte) []byte {
	return []byte(dumpGuardRe.ReplaceAllString(string(dump), ""))
}

// TestRun_FreshAndDownUpRoundTripConvergeToIdenticalSchema — the parity
// acceptance as a live check: a fresh install and the full down/up round
// trip converge to one and the same schema.
func TestRun_FreshAndDownUpRoundTripConvergeToIdenticalSchema(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	// Stand 1 — fresh install: the whole embedded set applies in one Run.
	freshDSN, _, freshStand := spinBaselineStand(t, ctx)
	upFresh, err := Run(ctx, freshDSN, "sg")
	require.NoError(t, err, "fresh-DB apply of the full embedded set must succeed")
	require.Equal(t, 1, upFresh.Applied)
	require.Equal(t, int64(jointScenario.headVersion), upFresh.Version)

	// Stand 2 — down/up round trip: full Run, then the documented full reset
	// to the only downgrade target (0), then the re-upgrade to the head.
	roundTripDSN, roundTripPool, roundTripStand := spinBaselineStand(t, ctx)
	up1, err := Run(ctx, roundTripDSN, "sg")
	require.NoError(t, err, "the round trip's first apply must succeed")
	require.Equal(t, int64(jointScenario.headVersion), up1.Version)
	down1, err := Down(ctx, roundTripDSN, "sg", 0)
	require.NoError(t, err, "the documented full reset must succeed")
	require.Equal(t, int64(0), down1.Version)
	requireTableMissing(t, ctx, roundTripPool, jointScenario.probeTable,
		"the baseline down must drop the whole structure (honest full reset)")
	up2, err := Run(ctx, roundTripDSN, "sg")
	require.NoError(t, err, "the re-upgrade must succeed")
	require.Equal(t, int64(jointScenario.headVersion), up2.Version)
	require.Equal(t, 1, up2.Applied)

	// Parity: schema-only dumps must be byte-identical (modulo the per-run
	// guard tokens, which carry no schema information).
	freshDump := normalizeDumpGuards(schemaOnlyDump(t, ctx, freshStand))
	roundTripDump := normalizeDumpGuards(schemaOnlyDump(t, ctx, roundTripStand))
	require.Contains(t, string(freshDump), "CREATE TABLE public.organizations",
		"the dump must carry the real schema, not an empty DB (non-vacuity guard)")
	require.Equal(t, string(freshDump), string(roundTripDump),
		"the down/up round trip must converge back to the fresh-install schema")

	// Sensitivity arm: the comparison must be able to fail. Mutate one stand
	// (both are disposable) and require the dumps to diverge — the parity
	// assertion above is a live check, not a vacuous equality.
	_, err = roundTripPool.Exec(ctx,
		`COMMENT ON TABLE public.organizations IS 'parity sensitivity probe'`)
	require.NoError(t, err)
	mutatedDump := normalizeDumpGuards(schemaOnlyDump(t, ctx, roundTripStand))
	require.Contains(t, string(mutatedDump), "parity sensitivity probe")
	require.NotEqual(t, string(freshDump), string(mutatedDump),
		"the byte comparison must notice a schema difference (sensitivity proof)")
}
