//go:build integration

package migrate

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	testpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

func TestRun_DownRefusesDirtyLedgerAtOrBelowTarget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	container, err := testpostgres.Run(ctx, "pgvector/pgvector:pg16",
		testpostgres.WithDatabase("yabanin"),
		testpostgres.WithUsername("postgres"),
		testpostgres.WithPassword("postgres"),
	)
	require.NoError(t, err, "Docker/testcontainers must be available for dirty Down regression")
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })

	host, err := container.Host(ctx)
	require.NoError(t, err)
	port, err := container.MappedPort(ctx, "5432")
	require.NoError(t, err)
	parts := strings.Split(port.Port(), "/")
	connStr := fmt.Sprintf("postgres://postgres:postgres@%s:%s/yabanin?sslmode=disable&pool_max_conns=1", host, parts[0])

	owner, err := pgxpool.New(ctx, connStr)
	require.NoError(t, err)
	t.Cleanup(func() { owner.Close() })
	waitForDBReady(t, ctx, owner)

	up, err := Run(ctx, connStr, "sg")
	require.NoError(t, err)
	cleanNoop, err := Down(ctx, connStr, "sg", int(up.Version))
	require.NoError(t, err, "clean current version at target remains a successful no-op")
	require.Equal(t, up.Version, cleanNoop.Version)

	var tablesBefore int
	require.NoError(t, owner.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public'`).Scan(&tablesBefore))
	_, err = owner.Exec(ctx, `UPDATE schema_migrations SET dirty = true`)
	require.NoError(t, err)

	for _, target := range []int{int(up.Version), int(up.Version) - 1} {
		_, err = Down(ctx, connStr, "sg", target)
		var dirtyErr migrate.ErrDirty
		require.ErrorAs(t, err, &dirtyErr, "dirty state must fail closed for target %d", target)
		require.Equal(t, int(up.Version), dirtyErr.Version)
		var tablesAfter int
		require.NoError(t, owner.QueryRow(ctx,
			`SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public'`).Scan(&tablesAfter))
		require.Equal(t, tablesBefore, tablesAfter, "dirty refusal must not change the schema")
		var version int
		var dirty bool
		require.NoError(t, owner.QueryRow(ctx,
			`SELECT version, dirty FROM schema_migrations`).Scan(&version, &dirty))
		require.Equal(t, int(up.Version), version)
		require.True(t, dirty, "refusal must not force or clear the dirty ledger")
	}
}
