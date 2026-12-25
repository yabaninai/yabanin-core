package adminstore

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestQueryDimensionalComponents_MeterUnitAppliesToCountAndPage(t *testing.T) {
	var countArgs, pageArgs []any
	const predicate = " WHERE org_id = $1 AND tenant_id = $2 AND request_id = $3 AND meter = $4 AND unit = $5"
	tx := &policyTxDouble{
		queryRowFn: func(_ context.Context, sql string, args ...any) pgx.Row {
			require.Equal(t, "SELECT count(*) FROM dimensional_components"+predicate, sql)
			countArgs = args
			return &mockPGXRow{data: [][]interface{}{{int64(2)}}}
		},
		queryFn: func(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
			require.Contains(t, sql, "FROM dimensional_components"+predicate+" ORDER BY ")
			require.Contains(t, sql, "LIMIT $6 OFFSET $7")
			pageArgs = args
			return &dimensionalRowsFake{}, nil
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }}, newTestLogger(), nil)
	_, total, err := store.QueryDimensionalComponents(t.Context(), dimensionalTestOrg, DimensionalComponentQuery{
		TenantID: "team-a", RequestID: "req-1", Group: DimensionalMeterUnitFilter{Meter: "usage.cost", Unit: "USD"},
		PageFilter: NewPageFilter(2, 1),
	})
	require.NoError(t, err)
	require.Equal(t, int64(2), total)
	require.Equal(t, []any{dimensionalTestOrg, "team-a", "req-1", "usage.cost", "USD"}, countArgs)
	require.Equal(t, []any{dimensionalTestOrg, "team-a", "req-1", "usage.cost", "USD", 1, 1}, pageArgs)
}

func TestQueryDimensionalComponents_RefusesPartialMeterUnit(t *testing.T) {
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		t.Fatal("invalid pair reached the database")
		return nil, errors.New("unreachable: partial meter/unit must be rejected before the database")
	}}, newTestLogger(), nil)
	for _, group := range []DimensionalMeterUnitFilter{{Meter: "usage.cost"}, {Unit: "USD"}} {
		_, _, err := store.QueryDimensionalComponents(t.Context(), dimensionalTestOrg, DimensionalComponentQuery{TenantID: "team-a", Group: group})
		require.Error(t, err)
	}
}
