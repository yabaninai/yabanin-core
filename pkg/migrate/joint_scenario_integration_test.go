//go:build integration

package migrate

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The packet's joint scenario, executed on the agreed environment: real
// pgvector/pgvector:pg16 stands of the same class every live check in this
// package uses. One ordered chain exercises the packet claims on a shared
// stand instead of in isolation:
//
//	fresh install ── Run ───────────────────► head ──┐
//	  seed probe row → Down(0) → exact landing at    │ (packet negative holds
//	  the only downgrade target, probe structure     │ inside the joint chain,
//	  gone → re-Run → head → probe data still        │ not only in isolation)
//	  deleted ───────────────────────────────────────┤
//	  → and the round-tripped stand still dumps      │ (post-round-trip parity
//	  byte-identical to the fresh install ───────────┘ closure)
//
// Real vs structural: THIS test is the real arm — live Postgres, shipped
// seams only (Run, Down). No mocks stand in for the database anywhere in it.
// The structural arm without a database is TestJointScenarioAnchorsPresent,
// which pins the head and probe tables this chain walks and fails first when
// the embedded set moves.
//
// The 2026-12-25 squash collapsed the 45-migration chain into the single
// 0001_init pair: the stamp-1 upgrade cohort stand (baseline-only stamp, then
// the shared incrementals) no longer exists — fresh install and any
// pre-squash stand converge to head 1 by applying the same baseline, and the
// only downgrade target is 0, the documented full reset.
func TestRun_JointScenarioFreshUpgradeDownReUpIdenticalSchema(t *testing.T) {
	if dups := duplicateUpVersions(); len(dups) > 0 {
		t.Skipf("skipping: embedded migrations have duplicate version(s) %s — fix the numbering first", dups)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	// Stand 1 — fresh install: the whole embedded set applies in one Run and
	// lands on the pinned head (the anchor test guarantees the pin matches
	// the embedded set on this tree).
	freshDSN, _, freshStand := spinBaselineStand(t, ctx)
	upFresh, err := Run(ctx, freshDSN, "sg")
	require.NoError(t, err, "fresh-DB apply of the full embedded set must succeed")
	require.Equal(t, 1, upFresh.Applied)
	require.Equal(t, int64(jointScenario.headVersion), upFresh.Version)
	freshDump := normalizeDumpGuards(schemaOnlyDump(t, ctx, freshStand))
	require.Contains(t, string(freshDump), "CREATE TABLE public.organizations",
		"the dump must carry the real schema, not an empty DB (non-vacuity guard)")

	// Stand 2 — the joint chain continues on a second stand: full Run, then
	// seed a probe row the downgrade must not restore.
	chainDSN, chainPool, chainStand := spinBaselineStand(t, ctx)
	up1, err := Run(ctx, chainDSN, "sg")
	require.NoError(t, err, "the joint chain's apply must succeed")
	require.Equal(t, int64(jointScenario.headVersion), up1.Version)
	_, err = chainPool.Exec(ctx,
		`INSERT INTO guard_pack_state (id, active_version) VALUES (1, 'joint-scenario-probe')`)
	require.NoError(t, err, "seeding the probe row into the probe table must succeed")
	requireRowCount(t, ctx, chainPool, jointScenario.probeTable, 1, "after seeding")

	// Downgrade to 0 — the only downgrade target in the squashed set: exact
	// landing, probe structure gone (its structural reverse), nothing left
	// below the target.
	down1, err := Down(ctx, chainDSN, "sg", 0)
	require.NoError(t, err, "downgrade to the full reset should succeed")
	require.Equal(t, int64(0), down1.Version,
		"the downgrade must land exactly on the requested version")
	requireTableMissing(t, ctx, chainPool, jointScenario.probeTable,
		"the probe version's down must drop the probe table (structural reverse)")

	// Re-upgrade: the structure returns, the probe row does not — the packet
	// negative holds inside the joint chain, not only in isolation.
	up2, err := Run(ctx, chainDSN, "sg")
	require.NoError(t, err, "re-upgrade should succeed")
	require.Equal(t, int64(jointScenario.headVersion), up2.Version)
	requireTableExists(t, chainDSN, jointScenario.probeTable)
	requireRowCount(t, ctx, chainPool, jointScenario.probeTable, 0,
		"deleted data must stay deleted across down → re-up inside the joint chain")

	// Joint closure: the round-tripped stand (upgrade → downgrade →
	// re-upgrade) still dumps byte-identical to the fresh install.
	roundTripDump := normalizeDumpGuards(schemaOnlyDump(t, ctx, chainStand))
	require.Equal(t, string(freshDump), string(roundTripDump),
		"the joint chain's stand must converge back to the fresh-install schema after the down/up round trip")

	// Sensitivity arm: the closure comparison must be able to fail. Mutate
	// the joint stand (both stands are disposable) and require divergence.
	_, err = chainPool.Exec(ctx,
		`COMMENT ON TABLE public.organizations IS 'joint scenario sensitivity probe'`)
	require.NoError(t, err)
	mutatedDump := normalizeDumpGuards(schemaOnlyDump(t, ctx, chainStand))
	require.Contains(t, string(mutatedDump), "joint scenario sensitivity probe")
	require.NotEqual(t, string(freshDump), string(mutatedDump),
		"the byte comparison must notice a schema difference (sensitivity proof)")
}
