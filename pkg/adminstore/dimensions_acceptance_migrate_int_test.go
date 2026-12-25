//go:build integration

package adminstore

// Migration-cycle acceptance of the dimensional store on a disposable
// database driven by the real runner: upgrade to the head, store through the
// real store, downgrade one step, re-upgrade, and read back through a fresh
// store. The columns version 0035 does not carry — the lineage binding, the
// CSV identity, the method input binding and the 0045 integer second image —
// are the only ones absent at the down version; every other column of every
// row, and the monetary data,
// survive bit-for-bit, and the single-candidate backfill — never a guess —
// restores lineage.

import (
	"context"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/dimensions"
	migrate "github.com/reireirei/yabanin/pkg/migrate"
	"github.com/stretchr/testify/require"
)

func TestDimensionalAcceptance_MigrationCycleFreshStoreReadBack(t *testing.T) {
	store, connStr := startStoreDB(t)
	world := newMigrationAcceptanceWorld(t, store, connStr)
	ctx := context.Background()

	world.seedCycleMoney(t, ctx)
	world.deliverAll(t)
	world.requirePersistedExact(t, ctx)
	world.requireCSVIdentityNull(t, ctx)
	world.requireMethodInputsNull(t, ctx)
	rowsBefore := world.bothOrgsRows(t, ctx)

	cycleDownKeepsRowsAndMoney(t, world, connStr)
	cycleReupgradeBindsAndFreshStoreReadsBack(t, world, connStr, rowsBefore)
	cycleEraAmbiguityFailsClosed(t, world, connStr)
}

// newMigrationAcceptanceWorld keeps the oracle pool separate from the
// store's pool: a restart must close only the latter.
func newMigrationAcceptanceWorld(t *testing.T, store *Store, connStr string) *acceptanceWorld {
	t.Helper()
	world := &acceptanceWorld{
		pool:  acceptanceStandOver(t, connStr).pool,
		ids:   acceptanceIDs{},
		stand: &acceptanceStand{pool: store.pool, store: store},
		reopen: func(t *testing.T) *acceptanceStand {
			t.Helper()
			return acceptanceStandOver(t, connStr)
		},
	}
	world.orgA, world.orgB = dimensionalTestOrgs(t, context.Background(), world.pool)
	world.alpha, world.alpha2, world.beta = acceptanceFixtures(t, world.ids)
	return world
}

func (w *acceptanceWorld) requireCSVIdentityNull(t *testing.T, ctx context.Context) {
	t.Helper()
	var count int
	require.NoError(t, w.pool.QueryRow(ctx,
		`SELECT count(*) FROM dimensional_components WHERE org_id IN ($1::uuid, $2::uuid) AND csv_external_id IS NOT NULL`,
		w.orgA, w.orgB).Scan(&count))
	require.Zero(t, count, "legacy JSON/store observations must retain NULL CSV identity")
}

// requireMethodInputsNull: the world delivers observations only, so no row
// carries a method binding the downgrade would lose, and the re-upgraded
// column stays unbound because 0041 backfills nothing.
func (w *acceptanceWorld) requireMethodInputsNull(t *testing.T, ctx context.Context) {
	t.Helper()
	var count int
	require.NoError(t, w.pool.QueryRow(ctx,
		`SELECT count(*) FROM dimensional_components WHERE org_id IN ($1::uuid, $2::uuid) AND method_inputs IS NOT NULL`,
		w.orgA, w.orgB).Scan(&count))
	require.Zero(t, count, "delivered observations retain no method input binding")
}

func acceptanceStandOver(t *testing.T, connStr string) *acceptanceStand {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), connStr)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return &acceptanceStand{pool: pool, store: New(pool, slog.New(slog.DiscardHandler), nil)}
}

// seedCycleMoney seeds, before any dimensional delivery, both orgs' wallet
// trail and org A's settled receipt for the shared request (filed in the
// runner's region), then snapshots the money the cycle must leave untouched.
func (w *acceptanceWorld) seedCycleMoney(t *testing.T, ctx context.Context) {
	t.Helper()
	for _, org := range []string{w.orgA, w.orgB} {
		seedFixtureBalanceWallet(t, ctx, w.pool, org)
	}
	seedSharedRequestMoney(t, ctx, w.pool, w.orgA, w.ids.request(acceptanceSharedRequestEvent), acceptanceRegion)
	w.money = acceptanceMoney{
		a: acceptanceMoneyOf(t, ctx, w.pool, w.stand.store, w.orgA),
		b: acceptanceMoneyOf(t, ctx, w.pool, w.stand.store, w.orgB),
	}
}

// requireUpgradeTo runs the real runner up and pins the landed version.
func requireUpgradeTo(t *testing.T, ctx context.Context, connStr string, want int64) {
	t.Helper()
	res, err := migrate.Run(ctx, connStr, "sg")
	require.NoError(t, err)
	require.Equal(t, want, res.Version)
}

// requireDowngradeTo runs the real runner down to target.
func requireDowngradeTo(t *testing.T, ctx context.Context, connStr string, target int) {
	t.Helper()
	res, err := migrate.Down(ctx, connStr, "sg", target)
	require.NoError(t, err)
	require.EqualValues(t, target, res.Version)
}

// lineageColumnCount reads the binding column's presence straight from the
// catalog, independent of the runner's own bookkeeping.
func lineageColumnCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int64 {
	t.Helper()
	var n int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'dimensional_components' AND column_name = 'corrects_event_id'`).Scan(&n))
	return n
}

func requireLineageColumnPresent(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	require.EqualValues(t, 1, lineageColumnCount(t, ctx, pool), "the binding column must exist")
}

func requireLineageColumnAbsent(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	require.Zero(t, lineageColumnCount(t, ctx, pool), "the binding column must be gone")
}

func cycleDownKeepsRowsAndMoney(t *testing.T, world *acceptanceWorld, connStr string) {
	t.Helper()
	ctx := context.Background()
	// Only the columns version 0035 does not carry are excluded; each one
	// keeps its own NULL assertion at the head.
	columnsAbsentAtDownVersion := []string{"corrects_event_id", "csv_external_id", "method_inputs", "event_time_unix_i"}
	rowsAWithoutLaterColumns := acceptanceRowsDigest(t, ctx, world.pool, world.orgA, columnsAbsentAtDownVersion)
	rowsBWithoutLaterColumns := acceptanceRowsDigest(t, ctx, world.pool, world.orgB, columnsAbsentAtDownVersion)

	requireDowngradeTo(t, ctx, connStr, 35)
	requireLineageColumnAbsent(t, ctx, world.pool)
	require.Equal(t, rowsAWithoutLaterColumns, acceptanceRowsDigest(t, ctx, world.pool, world.orgA, columnsAbsentAtDownVersion),
		"org A rows survive the downgrade bit-for-bit")
	require.Equal(t, rowsBWithoutLaterColumns, acceptanceRowsDigest(t, ctx, world.pool, world.orgB, columnsAbsentAtDownVersion),
		"org B rows survive the downgrade bit-for-bit")
	world.requireQuantities(t, ctx)
	world.requireMoneyUnchanged(t, ctx)
}

func cycleReupgradeBindsAndFreshStoreReadsBack(t *testing.T, world *acceptanceWorld, connStr string, rowsBefore acceptanceBothOrgsRows) {
	t.Helper()
	ctx := context.Background()

	requireUpgradeTo(t, ctx, connStr, 45)
	requireLineageColumnPresent(t, ctx, world.pool)
	world.requireCSVIdentityNull(t, ctx)
	world.requireMethodInputsNull(t, ctx)
	world.requireLineage(t, ctx)
	require.Equal(t, rowsBefore, world.bothOrgsRows(t, ctx), "the whole cycle restores both orgs' rows bit-for-bit, bindings included")
	world.requireMoneyUnchanged(t, ctx)

	world.restart(t)
	world.requirePersistedExact(t, ctx)
	world.requireStoreReadsScoped(t, ctx)
	world.requireStoreReadBackPinned(t, ctx)
	world.assertExactReplayDedups(t)
	world.requireMoneyUnchanged(t, ctx)
}

func cycleEraAmbiguityFailsClosed(t *testing.T, world *acceptanceWorld, connStr string) {
	t.Helper()
	ctx := context.Background()
	primary := world.ids.tenant()

	// At 0035 a writer has no binding column; a second row under the chain's
	// predecessor id leaves the reference ambiguous for the 0036 backfill.
	requireDowngradeTo(t, ctx, connStr, 35)
	acceptanceSeedRaw(t, ctx, world.pool, world.orgA, primary, "evt-1002b", world.ids.comp("cost.usd.chain"), "usage.cost", "USD", "0.11")
	requireUpgradeTo(t, ctx, connStr, 45)
	world.requireCSVIdentityNull(t, ctx)
	require.Nil(t, world.boundEvent(t, ctx, world.orgA, primary, world.ids.comp("cost.usd.v2")), "an ambiguous reference is never guessed")
	require.Equal(t, world.ids.event("1003"), world.mustBoundEvent(t, ctx, world.ids.comp("cost.usd.v3")))
	world.requireMoneyUnchanged(t, ctx)

	world.restart(t)
	c1 := world.alpha[acceptanceChainStart+1 : acceptanceChainStart+2]
	before := world.rowsDigest(t, ctx, world.orgA)
	err := world.stand.store.StoreDimensionalComponents(ctx, world.orgA, c1)
	require.Equal(t, before, world.rowsDigest(t, ctx, world.orgA), "the refused legacy replay changes nothing")
	var legacy *DimensionalLegacyCorrectionError
	require.Error(t, err)
	require.ErrorAs(t, err, &legacy)
	require.Equal(t, world.ids.comp("cost.usd.v2"), legacy.ComponentID)

	world.storeBatch(t, ctx, world.orgA, world.alpha[acceptanceChainStart+2:])
	require.Equal(t, before, world.rowsDigest(t, ctx, world.orgA), "the still-bound successor dedups")

	bare := []dimensions.Component{world.correction(t, "3009", "usage.cost", "cost.usd.chain", "0.09")}
	err = world.stand.store.StoreDimensionalComponents(ctx, world.orgA, bare)
	require.Equal(t, before, world.rowsDigest(t, ctx, world.orgA), "the refused bare correction changes nothing")
	var target *DimensionalCorrectionTargetError
	require.Error(t, err)
	require.ErrorAs(t, err, &target)
	require.Equal(t, CorrectionTargetAmbiguous, target.Reason)
	require.EqualValues(t, 2, target.Matches)
	world.requireMoneyUnchanged(t, ctx)
}
