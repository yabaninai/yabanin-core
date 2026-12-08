//go:build integration

package migrate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	testpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func TestRun_DimensionalCSVIdentityUniqueScopeAndRollback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	container, err := testpostgres.Run(ctx, "pgvector/pgvector:pg16",
		testpostgres.WithDatabase("yabanin"), testpostgres.WithUsername("postgres"),
		testpostgres.WithPassword("postgres"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	connStr := dimensional0038Connection(t, ctx, container)
	p := mustPool(t, connStr)
	t.Cleanup(p.Close)
	waitForDBReady(t, ctx, p)
	requireCSVIdentityVersion(t, ctx, connStr)
	orgA := createCSVIdentityOrg(t, ctx, p, "csv-identity-a")
	orgB := createCSVIdentityOrg(t, ctx, p, "csv-identity-b")

	insertCSVIdentity(t, ctx, p, orgA, "tenant-a", "meter-a", "source-a", "ref-a", "id-1", "event-1", "component-1")
	insertCSVIdentityDuplicateError(t, ctx, p, orgA, "tenant-a", "meter-a", "source-a", "ref-a", "id-1", "event-2", "component-2")
	for i, tuple := range [][5]string{
		{"tenant-b", "meter-a", "source-a", "ref-a", "id-1"},
		{"tenant-a", "meter-b", "source-a", "ref-a", "id-1"},
		{"tenant-a", "meter-a", "source-b", "ref-a", "id-1"},
		{"tenant-a", "meter-a", "source-a", "ref-b", "id-1"},
	} {
		insertCSVIdentity(t, ctx, p, orgA, tuple[0], tuple[1], tuple[2], tuple[3], tuple[4], fmt.Sprintf("variation-%d", i), fmt.Sprintf("variation-component-%d", i))
	}
	insertCSVIdentity(t, ctx, p, orgB, "tenant-a", "meter-a", "source-a", "ref-a", "id-1", "other-org-event", "other-org-component")
	insertCSVIdentity(t, ctx, p, orgA, "tenant-a", "meter-a", "source-a", "ref-a", "id-2", "different-id-event", "different-id-component")
	insertCSVIdentityNull(t, ctx, p, orgA, "legacy-event-1", "legacy-component-1")
	insertCSVIdentityNull(t, ctx, p, orgA, "legacy-event-2", "legacy-component-2")

	_, err = Down(ctx, connStr, "sg", 37)
	pgErr, ok := csvIdentityRollbackPgError(err)
	require.True(t, ok, "rollback guard must surface as database.Error.OrigErr *pgconn.PgError")
	require.Equal(t, "P0001", pgErr.Code)
	require.Equal(t, csvIdentityRollbackGuardMessage, pgErr.Message)
	requireCSVIdentityDirty(t, ctx, p)
	requireCSVIdentityColumn(t, ctx, p, true)
	requireCSVIdentityCount(t, ctx, p, orgA, 8)

	// A rejected golang-migrate down marks its ledger dirty. Exercise the clean
	// rollback on an independent fresh database; never retry the dirty one.
	_, err = p.Exec(ctx, `CREATE DATABASE yabanin_csv_identity_nulls`)
	require.NoError(t, err)
	cleanConnStr := strings.Replace(connStr, "/yabanin?", "/yabanin_csv_identity_nulls?", 1)
	requireCSVIdentityVersion(t, ctx, cleanConnStr)
	clean := mustPool(t, cleanConnStr)
	cleanOrg := createCSVIdentityOrg(t, ctx, clean, "csv-identity-null-rows")
	insertCSVIdentityNull(t, ctx, clean, cleanOrg, "legacy-event-1", "legacy-component-1")
	insertCSVIdentityNull(t, ctx, clean, cleanOrg, "legacy-event-2", "legacy-component-2")
	down, err := Down(ctx, cleanConnStr, "sg", 37)
	require.NoError(t, err)
	require.EqualValues(t, 37, down.Version)
	requireCSVIdentityColumn(t, ctx, clean, false)
	requireCSVIdentityCount(t, ctx, clean, cleanOrg, 2)
}

func TestCSVIdentityRollbackPgErrorRequiresOriginalPostgresCause(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "postgres guard error",
			err: database.Error{OrigErr: &pgconn.PgError{
				Code: "P0001", Message: csvIdentityRollbackGuardMessage,
			}},
			want: true,
		},
		{
			name: "wrong SQLSTATE",
			err: database.Error{OrigErr: &pgconn.PgError{
				Code: "23505", Message: csvIdentityRollbackGuardMessage,
			}},
		},
		{
			name: "wrong postgres message",
			err:  database.Error{OrigErr: &pgconn.PgError{Code: "P0001", Message: "another server exception"}},
		},
		{
			name: "statement echo is not the postgres cause",
			err:  database.Error{OrigErr: errors.New("statement failed"), Query: []byte(csvIdentityRollbackGuardMessage)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pgErr, ok := csvIdentityRollbackPgError(tt.err)
			if !tt.want {
				require.False(t, ok)
				return
			}
			require.True(t, ok)
			require.Equal(t, "P0001", pgErr.Code)
			require.Equal(t, csvIdentityRollbackGuardMessage, pgErr.Message)
		})
	}
}

func csvIdentityRollbackPgError(err error) (*pgconn.PgError, bool) {
	var migrationErr database.Error
	if !errors.As(err, &migrationErr) {
		return nil, false
	}
	pgErr, ok := migrationErr.OrigErr.(*pgconn.PgError)
	if !ok || pgErr.Code != "P0001" || pgErr.Message != csvIdentityRollbackGuardMessage {
		return nil, false
	}
	return pgErr, true
}

const csvIdentityRollbackGuardMessage = "cannot roll back dimensional CSV identity while CSV observations exist"

func dimensional0038Connection(t *testing.T, ctx context.Context, container *testpostgres.PostgresContainer) string {
	t.Helper()
	host, err := container.Host(ctx)
	require.NoError(t, err)
	port, err := container.MappedPort(ctx, "5432")
	require.NoError(t, err)
	parts := strings.Split(port.Port(), "/")
	return fmt.Sprintf("postgres://postgres:postgres@%s:%s/yabanin?sslmode=disable", host, parts[0])
}

func requireCSVIdentityVersion(t *testing.T, ctx context.Context, connStr string) {
	t.Helper()
	result, err := Run(ctx, connStr, "sg")
	require.NoError(t, err)
	require.EqualValues(t, 38, result.Version)
}

func createCSVIdentityOrg(t *testing.T, ctx context.Context, p *pgxpool.Pool, name string) string {
	t.Helper()
	var id string
	require.NoError(t, p.QueryRow(ctx,
		`INSERT INTO organizations (name, slug) VALUES ($1, $1) RETURNING id::text`, name).Scan(&id))
	return id
}

func insertCSVIdentity(t *testing.T, ctx context.Context, p *pgxpool.Pool, org, tenant, meter, kind, ref, external, event, component string) {
	t.Helper()
	_, err := p.Exec(ctx, csvIdentityInsertSQL, org, tenant, meter, kind, ref, external, event, component)
	require.NoError(t, err)
}

func insertCSVIdentityDuplicateError(t *testing.T, ctx context.Context, p *pgxpool.Pool, org, tenant, meter, kind, ref, external, event, component string) {
	t.Helper()
	_, err := p.Exec(ctx, csvIdentityInsertSQL, org, tenant, meter, kind, ref, external, event, component)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23505", pgErr.Code)
	require.Equal(t, "ux_dimensional_components_csv_identity", pgErr.ConstraintName)
}

func insertCSVIdentityNull(t *testing.T, ctx context.Context, p *pgxpool.Pool, org, event, component string) {
	t.Helper()
	_, err := p.Exec(ctx, `INSERT INTO public.dimensional_components
		(org_id, tenant_id, event_id, component_id, request_id, meter, unit, source_kind, source_ref,
		 method, event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos,
		 boundary, precision_kind, lifecycle, csv_external_id)
		VALUES ($1::uuid, 'tenant-a', $2, $3, 'request', 'meter-a', 'unit', 'source-a', 'ref-a',
		 'method', 0, 0, 0, 0, 'measurement', 'exact', 'final', NULL)`, org, event, component)
	require.NoError(t, err)
}

func requireCSVIdentityColumn(t *testing.T, ctx context.Context, p *pgxpool.Pool, want bool) {
	t.Helper()
	var count int
	require.NoError(t, p.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_schema='public' AND table_name='dimensional_components' AND column_name='csv_external_id'`).Scan(&count))
	if want {
		require.Equal(t, 1, count)
		return
	}
	require.Zero(t, count)
}

func requireCSVIdentityDirty(t *testing.T, ctx context.Context, p *pgxpool.Pool) {
	t.Helper()
	var version int64
	var dirty bool
	require.NoError(t, p.QueryRow(ctx,
		`SELECT version, dirty FROM public.schema_migrations`).Scan(&version, &dirty))
	require.EqualValues(t, 37, version)
	require.True(t, dirty, "failed down must leave the migration ledger dirty")
}

func requireCSVIdentityCount(t *testing.T, ctx context.Context, p *pgxpool.Pool, org string, want int) {
	t.Helper()
	var count int
	require.NoError(t, p.QueryRow(ctx,
		`SELECT count(*) FROM public.dimensional_components WHERE org_id = $1::uuid`, org).Scan(&count))
	require.Equal(t, want, count)
}

const csvIdentityInsertSQL = `INSERT INTO public.dimensional_components
	(org_id, tenant_id, event_id, component_id, request_id, meter, unit, source_kind, source_ref,
	 method, event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos,
	 boundary, precision_kind, lifecycle, csv_external_id)
	VALUES ($1::uuid, $2, $7, $8, 'request', $3, 'unit', $4, $5,
	 'method', 0, 0, 0, 0, 'measurement', 'exact', 'final', $6)`
