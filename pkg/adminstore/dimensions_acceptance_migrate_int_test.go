//go:build integration

package adminstore

// Fresh-install acceptance of the dimensional store on a job-owned database
// driven by the real runner: the squashed baseline applies to an empty
// database, the store delivers through the real store, and a fresh store
// instance reads the same rows back with scoped reads. The former
// migration-cycle legs (downgrade to the pre-lineage version, re-upgrade,
// 0036-era backfill ambiguity) retired with the mid-chain targets they
// exercised: the squashed set ships one pair, its down side is the full
// schema reset covered by pkg/migrate's down-side guards, and the
// ambiguous-correction fail-closed behavior is pinned at the shipped head
// by dimensions_int_test.go and dimensions_acceptance_int_test.go.

import (
	"context"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestDimensionalAcceptance_FreshRunnerMigrationStoreReadBack(t *testing.T) {
	store, connStr := startStoreDB(t)
	world := newMigrationAcceptanceWorld(t, store, connStr)
	ctx := context.Background()

	requireHeadLedgerClean(t, ctx, world.pool)

	world.seedCycleMoney(t, ctx)
	world.deliverAll(t)
	world.requirePersistedExact(t, ctx)
	world.requireCSVIdentityNull(t, ctx)
	world.requireMethodInputsNull(t, ctx)

	world.restart(t)
	world.requireStoreReadsScoped(t, ctx)
	world.requireStoreReadBackPinned(t, ctx)
	world.assertExactReplayDedups(t)
	world.requireMoneyUnchanged(t, ctx)
}

// requireHeadLedgerClean pins the job-owned database's bookkeeping: the
// runner recorded exactly the shipped head (version 1) and left it clean.
func requireHeadLedgerClean(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	var version int64
	var dirty bool
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT version, dirty FROM public.schema_migrations").Scan(&version, &dirty))
	require.EqualValues(t, 1, version, "a fresh job-owned database records the squashed head")
	require.False(t, dirty, "the runner must leave the ledger clean")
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

// requireCSVIdentityNull: the delivered observations are store deliveries,
// not CSV ingests, so no row carries a CSV external identity at the head.
func (w *acceptanceWorld) requireCSVIdentityNull(t *testing.T, ctx context.Context) {
	t.Helper()
	var count int
	require.NoError(t, w.pool.QueryRow(ctx,
		`SELECT count(*) FROM dimensional_components WHERE org_id IN ($1::uuid, $2::uuid) AND csv_external_id IS NOT NULL`,
		w.orgA, w.orgB).Scan(&count))
	require.Zero(t, count, "store deliveries must retain NULL CSV identity")
}

// requireMethodInputsNull: the world delivers observations only, so no row
// carries a method input binding — only applying a calculation method
// writes one.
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
// runner's region), then snapshots the money the run must leave untouched.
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
