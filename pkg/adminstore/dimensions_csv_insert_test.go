package adminstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

type csvInsertTx struct {
	auditTx
	sql             string
	args            []interface{}
	err             error
	calls           int
	rowsAffected    int64
	setRowsAffected bool
}

func (tx *csvInsertTx) Exec(_ context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	tx.calls++
	tx.sql = sql
	tx.args = args
	rowsAffected := int64(1)
	if tx.setRowsAffected {
		rowsAffected = tx.rowsAffected
	}
	return pgconn.NewCommandTag(fmt.Sprintf("INSERT 0 %d", rowsAffected)), tx.err
}

func TestInsertCSVDimensionalComponentBindsOneValidatedRow(t *testing.T) {
	component := dimensionalFrozenComponents(t)[0]
	tx := &csvInsertTx{}
	org := "550E8400-E29B-41D4-A716-446655440000"
	require.NoError(t, insertCSVDimensionalComponent(context.Background(), tx, org, component, "csv-row-17"))
	require.Equal(t, 1, tx.calls)
	require.Equal(t, dimensionalCSVInsertSQL, tx.sql)
	require.Contains(t, tx.sql, "INSERT INTO public.dimensional_components")
	require.NotContains(t, tx.sql, "ON CONFLICT")
	require.NotContains(t, tx.sql, "DO NOTHING")
	require.Len(t, tx.args, 27)
	require.Equal(t, "550e8400-e29b-41d4-a716-446655440000", tx.args[0])
	require.Equal(t, dimensionalInsertArgs("550e8400-e29b-41d4-a716-446655440000", dimensionalCarrierFromComponent(component)), tx.args[:26])
	require.Equal(t, "csv-row-17", tx.args[26])
	require.Equal(t, 1, strings.Count(tx.sql, "$27"))
}

func TestInsertCSVDimensionalComponentRefusesMalformedInputsBeforeExec(t *testing.T) {
	component := dimensionalFrozenComponents(t)[0]
	badComponent := component
	badComponent.ComponentID = ""
	tests := []struct {
		name, org, externalID string
		component             dimensions.Component
	}{
		{name: "organization", org: "not-a-uuid", externalID: "external", component: component},
		{name: "component", org: "550e8400-e29b-41d4-a716-446655440000", externalID: "external", component: badComponent},
		{name: "empty external id", org: "550e8400-e29b-41d4-a716-446655440000", externalID: "", component: component},
		{name: "oversized external id", org: "550e8400-e29b-41d4-a716-446655440000", externalID: strings.Repeat("x", 129), component: component},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tx := &csvInsertTx{}
			require.Error(t, insertCSVDimensionalComponent(context.Background(), tx, tt.org, tt.component, tt.externalID))
			require.Zero(t, tx.calls)
		})
	}
}

func TestInsertCSVDimensionalComponentClassifiesOnlyCSVIdentityUniqueViolation(t *testing.T) {
	component := dimensionalFrozenComponents(t)[0]
	for _, tt := range []struct {
		name       string
		pgErr      *pgconn.PgError
		isConflict bool
	}{
		{name: "CSV unique index", pgErr: csvIdentityPGError("23505", "public", "dimensional_components", dimensionalCSVIdentityIndex), isConflict: true},
		{name: "primary key collision", pgErr: csvIdentityPGError("23505", "public", "dimensional_components", "dimensional_components_pkey")},
		{name: "other unique index", pgErr: csvIdentityPGError("23505", "public", "dimensional_components", "some_other_unique_index")},
		{name: "non-unique SQLSTATE", pgErr: csvIdentityPGError("23503", "public", "dimensional_components", dimensionalCSVIdentityIndex)},
		{name: "absent schema metadata", pgErr: csvIdentityPGError("23505", "", "dimensional_components", dimensionalCSVIdentityIndex)},
		{name: "mismatched schema metadata", pgErr: csvIdentityPGError("23505", "other", "dimensional_components", dimensionalCSVIdentityIndex)},
		{name: "absent table metadata", pgErr: csvIdentityPGError("23505", "public", "", dimensionalCSVIdentityIndex)},
		{name: "mismatched table metadata", pgErr: csvIdentityPGError("23505", "public", "other_table", dimensionalCSVIdentityIndex)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tx := &csvInsertTx{err: tt.pgErr}
			err := insertCSVDimensionalComponent(context.Background(), tx, "550e8400-e29b-41d4-a716-446655440000", component, "csv-row-17")
			require.Error(t, err)
			var conflict *DimensionalCSVIdentityConflictError
			require.Equal(t, tt.isConflict, errors.As(err, &conflict))
			if tt.isConflict {
				require.Equal(t, "csv-row-17", conflict.ExternalID)
				require.Equal(t, "dimensional CSV identity conflict", err.Error())
				require.NotContains(t, err.Error(), "csv-row-17")
				require.NotContains(t, err.Error(), component.TenantID)
			} else {
				require.ErrorIs(t, err, tt.pgErr)
			}
		})
	}
}

func TestInsertCSVDimensionalComponentRequiresExactlyOneAffectedRow(t *testing.T) {
	component := dimensionalFrozenComponents(t)[0]
	for _, rowsAffected := range []int64{0, 2} {
		t.Run(fmt.Sprintf("rows affected %d", rowsAffected), func(t *testing.T) {
			tx := &csvInsertTx{rowsAffected: rowsAffected, setRowsAffected: true}
			err := insertCSVDimensionalComponent(context.Background(), tx, "550e8400-e29b-41d4-a716-446655440000", component, "csv-row-17")
			require.Error(t, err)
			require.Contains(t, err.Error(), fmt.Sprintf("got %d", rowsAffected))
			require.Equal(t, 1, tx.calls)
		})
	}
	tx := &csvInsertTx{rowsAffected: 1, setRowsAffected: true}
	require.NoError(t, insertCSVDimensionalComponent(context.Background(), tx, "550e8400-e29b-41d4-a716-446655440000", component, "csv-row-17"))
}

func csvIdentityPGError(code, schema, table, constraint string) *pgconn.PgError {
	return &pgconn.PgError{Code: code, SchemaName: schema, TableName: table, ConstraintName: constraint}
}

var _ auditTx = (*csvInsertTx)(nil)
