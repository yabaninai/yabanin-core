//go:build integration

package adminstore

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	migrate "github.com/reireirei/yabanin/pkg/migrate"
	"github.com/stretchr/testify/require"
)

func TestDimensionalMeterRegistryRollback0037Only_Integration(t *testing.T) {
	ctx := context.Background()
	store, connStr := startStoreDB(t)
	oracle, err := pgxpool.New(ctx, connStr)
	require.NoError(t, err)
	t.Cleanup(oracle.Close)

	var version int64
	require.NoError(t, oracle.QueryRow(ctx,
		"SELECT max(version) FROM public.schema_migrations WHERE NOT dirty").Scan(&version))
	require.EqualValues(t, 40, version, "fresh job-owned database starts at the guard pack revision schema")
	registry, err := migrate.Down(ctx, connStr, "sg", 37)
	require.NoError(t, err)
	require.EqualValues(t, 37, registry.Version)

	orgID, _ := dimensionalTestOrgs(t, ctx, oracle)
	meters, err := store.ListDimensionalMeters(ctx, orgID)
	require.NoError(t, err)
	require.Empty(t, meters)

	registered, created, err := store.RegisterDimensionalMeter(ctx, orgID, dimensionalEnergyMeter())
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 1, registered.Version)
	requireRegistryRowSQL(t, ctx, oracle, orgID, registered)

	component := dimensionalFrozenComponents(t)[:1]
	require.NoError(t, store.StoreDimensionalComponents(ctx, orgID, component))
	sentinelBefore := dimensionalRollbackComponentSQL(t, ctx, oracle, orgID, component[0].TenantID, component[0].EventID, component[0].ComponentID)

	down, err := migrate.Down(ctx, connStr, "sg", 36)
	require.NoError(t, err)
	require.EqualValues(t, 36, down.Version)
	requireRelationAbsent(t, ctx, oracle, "dimensional_meters")
	require.Equal(t, sentinelBefore,
		dimensionalRollbackComponentSQL(t, ctx, oracle, orgID, component[0].TenantID, component[0].EventID, component[0].ComponentID),
		"0037 rollback removes only the registry and leaves the existing component unchanged")

	up, err := migrate.Run(ctx, connStr, "sg")
	require.NoError(t, err)
	require.EqualValues(t, 40, up.Version)
	// Compare the full sentinel row at the same schema version on both legs.
	registry, err = migrate.Down(ctx, connStr, "sg", 37)
	require.NoError(t, err)
	require.EqualValues(t, 37, registry.Version)
	requireRelationPresent(t, ctx, oracle, "dimensional_meters")
	require.EqualValues(t, 0, dimensionalRegistryCountSQL(t, ctx, oracle, orgID), "dropped registry rows do not return on upgrade")
	meters, err = store.ListDimensionalMeters(ctx, orgID)
	require.NoError(t, err)
	require.Empty(t, meters)

	registered, created, err = store.RegisterDimensionalMeter(ctx, orgID, dimensionalEnergyMeter())
	require.NoError(t, err)
	require.True(t, created, "the restored registry accepts a new definition")
	require.Equal(t, 1, registered.Version)
	meters, err = store.ListDimensionalMeters(ctx, orgID)
	require.NoError(t, err)
	require.Equal(t, []DimensionalMeter{registered}, meters)
	requireRegistryRowSQL(t, ctx, oracle, orgID, registered)
	require.Equal(t, sentinelBefore,
		dimensionalRollbackComponentSQL(t, ctx, oracle, orgID, component[0].TenantID, component[0].EventID, component[0].ComponentID),
		"component sentinel remains unchanged after the registry-only cycle")
}

func dimensionalRegistryCountSQL(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, pool.QueryRow(ctx,
		"SELECT count(*) FROM public.dimensional_meters WHERE org_id = $1::uuid", orgID).Scan(&count))
	return count
}

func requireRegistryRowSQL(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID string, want DimensionalMeter) {
	t.Helper()
	var got DimensionalMeter
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT meter, version, unit, description, source_kind, source_ref, boundary
		FROM public.dimensional_meters WHERE org_id = $1::uuid AND meter = $2 AND version = $3`,
		orgID, want.Meter, want.Version).Scan(
		&got.Meter, &got.Version, &got.Unit, &got.Description, &got.SourceKind, &got.SourceRef, &got.Boundary))
	require.Equal(t, want, got, "independent SQL sees the registered registry row")
}

func dimensionalRollbackComponentSQL(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID, tenantID, eventID, componentID string) []byte {
	t.Helper()
	var row []byte
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT to_jsonb(c) FROM public.dimensional_components AS c
		WHERE org_id = $1::uuid AND tenant_id = $2 AND event_id = $3 AND component_id = $4`,
		orgID, tenantID, eventID, componentID).Scan(&row))
	return row
}

func requireRelationAbsent(t *testing.T, ctx context.Context, pool *pgxpool.Pool, relation string) {
	t.Helper()
	var count int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = $1`, relation).Scan(&count))
	require.Zero(t, count, "relation %q is absent", relation)
}

func requireRelationPresent(t *testing.T, ctx context.Context, pool *pgxpool.Pool, relation string) {
	t.Helper()
	var count int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = $1`, relation).Scan(&count))
	require.EqualValues(t, 1, count, "relation %q is present", relation)
}
