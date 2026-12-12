package adminstore

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

type componentCountBarrierDB struct {
	pgxdb
	afterCount func() error
}

func (db *componentCountBarrierDB) BeginAuditTx(ctx context.Context) (auditTx, error) {
	tx, err := db.pgxdb.BeginAuditTx(ctx)
	if err != nil {
		return nil, err
	}
	return &componentCountBarrierTx{auditTx: tx, afterCount: db.afterCount}, nil
}

type componentCountBarrierTx struct {
	auditTx
	afterCount func() error
}

func (tx *componentCountBarrierTx) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	row := tx.auditTx.QueryRow(ctx, sql, args...)
	if strings.HasPrefix(sql, "SELECT count(*) FROM dimensional_components") {
		return componentCountBarrierRow{Row: row, afterCount: tx.afterCount}
	}
	return row
}

type componentCountBarrierRow struct {
	pgx.Row
	afterCount func() error
}

func (r componentCountBarrierRow) Scan(dest ...interface{}) error {
	if err := r.Row.Scan(dest...); err != nil {
		return err
	}
	return r.afterCount()
}

func TestQueryDimensionalComponents_CountPageSnapshot_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore disposable database")
	}
	pool := openAdminTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), acceptanceDeadline)
	t.Cleanup(cancel)
	orgA, orgB := dimensionalTestOrgs(t, ctx, pool)
	writer := New(pool, slog.New(slog.DiscardHandler), nil)
	registerFrozenMeters(t, writer, orgA)
	registerFrozenMeters(t, writer, orgB)
	fixture := dimensionalFrozenComponents(t)[:1]
	otherTenant := dimensionalFrozenComponents(t)[:1]
	otherTenant[0].TenantID = "tenant-canary"
	_, err := writer.IngestDimensionalObservations(ctx, orgA, otherTenant)
	require.NoError(t, err)
	_, err = writer.IngestDimensionalObservations(ctx, orgB, fixture)
	require.NoError(t, err)
	require.EqualValues(t, 0, dimensionalCount(t, ctx, pool, orgA, "tenant-frozen"))
	require.EqualValues(t, 1, dimensionalCount(t, ctx, pool, orgA, "tenant-canary"))
	require.EqualValues(t, 1, dimensionalCount(t, ctx, pool, orgB, "tenant-frozen"))

	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer func() {
		_, _ = conn.Exec(context.Background(), "RESET ROLE")
		_, _ = conn.Exec(context.Background(), "SELECT set_config('app.current_org', '', false)")
		conn.Release()
	}()
	require.NoError(t, withYabaninAppRole(t, ctx, conn))
	var user string
	require.NoError(t, conn.QueryRow(ctx, "SELECT current_user").Scan(&user))
	require.Equal(t, "yabanin_app", user)
	_, err = conn.Exec(ctx, "SELECT set_config('app.current_org', $1, false)", orgA)
	require.NoError(t, err)
	var foreignCount int64
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM dimensional_components
		WHERE org_id = $1::uuid AND tenant_id = $2`, orgB, "tenant-frozen").Scan(&foreignCount))
	require.Zero(t, foreignCount, "RLS hides the independently verified foreign row")

	barrierReached := false
	barrier := &componentCountBarrierDB{pgxdb: rlsConnAdapter{conn.Conn()}, afterCount: func() error {
		barrierReached = true
		result, err := writer.IngestDimensionalObservations(ctx, orgA, fixture)
		if err != nil {
			return err
		}
		if result.Stored != 1 {
			return fmt.Errorf("concurrent admission stored %d rows, want 1", result.Stored)
		}
		var id string
		if err := pool.QueryRow(ctx, `SELECT component_id FROM dimensional_components
			WHERE org_id = $1::uuid AND tenant_id = $2 AND request_id = $3`,
			orgA, "tenant-frozen", "req-frozen-1").Scan(&id); err != nil {
			return err
		}
		if id != "comp-usd-fee" {
			return fmt.Errorf("committed component = %q, want comp-usd-fee", id)
		}
		return nil
	}}
	reader := newForTest(barrier, slog.New(slog.DiscardHandler), nil)
	query := DimensionalComponentQuery{TenantID: "tenant-frozen", RequestID: "req-frozen-1"}
	rows, total, err := reader.QueryDimensionalComponents(ctx, orgA, query)
	require.NoError(t, err)
	require.True(t, barrierReached, "the count was scanned before the admission committed")
	require.Zero(t, total)
	require.Empty(t, rows, "page must retain the count's pre-admission snapshot")

	reader = newForTest(rlsConnAdapter{conn.Conn()}, slog.New(slog.DiscardHandler), nil)
	rows, total, err = reader.QueryDimensionalComponents(ctx, orgA, query)
	require.NoError(t, err)
	require.EqualValues(t, 1, total)
	require.Len(t, rows, 1)
	require.Equal(t, "comp-usd-fee", rows[0].ComponentID)
	require.Equal(t, "tenant-frozen", rows[0].TenantID)
	canaryRows, canaryTotal, err := reader.QueryDimensionalComponents(ctx, orgA,
		DimensionalComponentQuery{TenantID: "tenant-canary", RequestID: "req-frozen-1"})
	require.NoError(t, err)
	require.EqualValues(t, 1, canaryTotal)
	require.Len(t, canaryRows, 1)
	require.Equal(t, "tenant-canary", canaryRows[0].TenantID)
	query.PageFilter = NewPageFilter(2, 1)
	rows, total, err = reader.QueryDimensionalComponents(ctx, orgA, query)
	require.NoError(t, err)
	require.EqualValues(t, 1, total, "an empty later page retains the total")
	require.Empty(t, rows)
}
