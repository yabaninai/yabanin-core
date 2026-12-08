package adminstore

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

func TestStoreDimensionalCSVBatchPostgresAtomicAdmission(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore disposable database")
	}
	pool := openAdminTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), acceptanceDeadline)
	t.Cleanup(cancel)
	org, _ := dimensionalTestOrgs(t, ctx, pool)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	registerFrozenMeters(t, store, org)
	const tenant = "csv-tenant"

	t.Run("successful batch keeps CSV identity separate from internal keys", func(t *testing.T) {
		rows := []DimensionalCSVRow{csvRowForTenant("external-a", tenant), csvRowForTenant("external-b", tenant)}
		eventTime := time.Date(2026, 11, 24, 10, 15, 30, 123456789, time.UTC)
		effectiveTime := time.Date(2026, 11, 24, 10, 16, 47, 987654321, time.UTC)
		for i := range rows {
			rows[i].EventTime = eventTime
			rows[i].EffectiveTime = effectiveTime
		}
		require.NoError(t, store.StoreDimensionalCSVBatch(ctx, org, tenant, rows))
		for _, externalID := range []string{"external-a", "external-b"} {
			var stored struct {
				tenant, meter, unit, quantity, sourceKind, sourceRef     string
				eventSecond, eventNanos, effectiveSecond, effectiveNanos int64
				componentID, eventID                                     string
			}
			require.NoError(t, pool.QueryRow(ctx, `SELECT tenant_id, meter, unit, quantity_text,
				source_kind, source_ref, event_time_unix, event_time_nanos,
				effective_time_unix, effective_time_nanos, component_id, event_id
				FROM dimensional_components WHERE org_id = $1::uuid AND tenant_id = $2 AND csv_external_id = $3`,
				org, tenant, externalID).Scan(&stored.tenant, &stored.meter, &stored.unit, &stored.quantity,
				&stored.sourceKind, &stored.sourceRef, &stored.eventSecond, &stored.eventNanos,
				&stored.effectiveSecond, &stored.effectiveNanos, &stored.componentID, &stored.eventID))
			require.Equal(t, "csv-tenant", stored.tenant)
			require.Equal(t, "usage.cost", stored.meter)
			require.Equal(t, "USD", stored.unit)
			require.Equal(t, "0.02", stored.quantity)
			require.Equal(t, "gateway", stored.sourceKind)
			require.Equal(t, "resp-body", stored.sourceRef)
			require.Equal(t, eventTime.Unix(), stored.eventSecond)
			require.Equal(t, int64(123456789), stored.eventNanos)
			require.Equal(t, effectiveTime.Unix(), stored.effectiveSecond)
			require.Equal(t, int64(987654321), stored.effectiveNanos)
			require.NotEqual(t, externalID, stored.componentID)
			require.NotEqual(t, externalID, stored.eventID)
		}
	})

	t.Run("late external identity collision rolls back prefix and preserves winner", func(t *testing.T) {
		seed := csvRowForTenant("collision-id", tenant)
		require.NoError(t, store.StoreDimensionalCSVBatch(ctx, org, tenant, []DimensionalCSVRow{seed}))
		before := readDimensionalCSVScope(t, ctx, pool, org, tenant)
		require.NotEmpty(t, before)
		batch := []DimensionalCSVRow{csvRowForTenant("new-prefix", tenant), csvRowForTenant("collision-id", tenant)}
		batch[1].RequestID = "different-row-payload"
		err := store.StoreDimensionalCSVBatch(ctx, org, tenant, batch)
		var batchErr *DimensionalCSVBatchError
		require.ErrorAs(t, err, &batchErr)
		require.Equal(t, 2, batchErr.Row)
		require.Equal(t, "conflict", batchErr.Code)
		require.Equal(t, "dimensional CSV conflict at data row 2", batchErr.Error())
		after := readDimensionalCSVScope(t, ctx, pool, org, tenant)
		require.Equal(t, before, after, "a refused batch must preserve the complete scoped row set and every column")
	})
	t.Run("snapshot negative control detects a durable batch prefix", func(t *testing.T) {
		const controlTenant = "csv-partial-write-control"
		before := readDimensionalCSVScope(t, ctx, pool, org, controlTenant)
		require.Empty(t, before)

		prefix := csvRowForTenant("durable-prefix", controlTenant)
		require.NoError(t, store.StoreDimensionalCSVBatch(ctx, org, controlTenant, []DimensionalCSVRow{prefix}))

		after := readDimensionalCSVScope(t, ctx, pool, org, controlTenant)
		require.Len(t, after, 1)
		require.NotEqual(t, before, after, "the same scoped full-row snapshot must detect a committed prefix")
	})

	for _, tc := range []struct {
		name string
		edit func(*DimensionalCSVRow)
	}{
		{name: "wrong registry meter", edit: func(row *DimensionalCSVRow) { row.Meter = "missing.registry.meter" }},
		{name: "wrong registered unit", edit: func(row *DimensionalCSVRow) { row.Unit = "kUSD" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := dimensionalCount(t, ctx, pool, org, tenant)
			row := csvRowForTenant("unregistered-"+tc.name, tenant)
			tc.edit(&row)
			err := store.StoreDimensionalCSVBatch(ctx, org, tenant, []DimensionalCSVRow{row})
			var batchErr *DimensionalCSVBatchError
			require.ErrorAs(t, err, &batchErr)
			require.Equal(t, 1, batchErr.Row)
			require.Equal(t, "invalid_row", batchErr.Code)
			require.Equal(t, before, dimensionalCount(t, ctx, pool, org, tenant))
		})
	}
	t.Run("mismatched tenant rejects before storage", func(t *testing.T) {
		before := dimensionalCount(t, ctx, pool, org, tenant)
		row := csvRowForTenant("foreign-tenant", "another-tenant")
		err := store.StoreDimensionalCSVBatch(ctx, org, tenant, []DimensionalCSVRow{row})
		var batchErr *DimensionalCSVBatchError
		require.ErrorAs(t, err, &batchErr)
		require.Equal(t, 1, batchErr.Row)
		require.Equal(t, "invalid_row", batchErr.Code)
		require.Equal(t, before, dimensionalCount(t, ctx, pool, org, tenant))
	})
	t.Run("corrected rows cannot invent predecessor lineage", func(t *testing.T) {
		row := csvRowForTenant("orphan-correction", tenant)
		row.Lifecycle = dimensions.LifecycleCorrected
		err := store.StoreDimensionalCSVBatch(ctx, org, tenant, []DimensionalCSVRow{row})
		var batchErr *DimensionalCSVBatchError
		require.ErrorAs(t, err, &batchErr)
		require.Equal(t, "invalid_row", batchErr.Code)
		require.Equal(t, 1, batchErr.Row)
	})
}

func readDimensionalCSVScope(t *testing.T, ctx context.Context, pool *pgxpool.Pool, org, tenant string) []string {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT to_jsonb(d)::text FROM public.dimensional_components AS d
		WHERE d.org_id = $1::uuid AND d.tenant_id = $2 ORDER BY d.event_id, d.component_id`, org, tenant)
	require.NoError(t, err)
	defer rows.Close()
	var result []string
	for rows.Next() {
		var row string
		require.NoError(t, rows.Scan(&row))
		result = append(result, row)
	}
	require.NoError(t, rows.Err())
	return result
}

func csvRowForTenant(externalID, tenant string) DimensionalCSVRow {
	row := dimensionalCSVBatchRow(externalID)
	row.TenantID = tenant
	return row
}
