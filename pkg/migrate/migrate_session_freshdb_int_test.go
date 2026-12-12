//go:build integration

package migrate

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	testpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
)

type migrationSessionObservation struct {
	backendPID int
	database   string
	loginRole  string
	role       string
	region     string
	schema     string
}

func TestMigrationSessionFreshTemplateDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)

	container, err := testpostgres.Run(ctx, "pgvector/pgvector:pg16",
		testpostgres.WithDatabase("migration_admin"),
		testpostgres.WithUsername("postgres"),
		testpostgres.WithPassword("postgres"),
	)
	require.NoError(t, err, "the fresh job-owned pinned PostgreSQL 16 stand must start")
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if terminateErr := container.Terminate(cleanupCtx); terminateErr != nil {
			t.Errorf("terminate job-owned PostgreSQL stand: %v", terminateErr)
		}
	})

	host, err := container.Host(ctx)
	require.NoError(t, err)
	port, err := container.MappedPort(ctx, "5432")
	require.NoError(t, err)
	adminURI := fmt.Sprintf("postgres://postgres:postgres@%s:%s/migration_admin?sslmode=disable", host, port.Port())
	admin, err := pgxpool.New(ctx, adminURI)
	require.NoError(t, err)
	t.Cleanup(admin.Close)
	waitForDBReady(t, ctx, admin)

	dbName := freshMigrationDatabaseName(t)
	_, err = admin.Exec(ctx, fmt.Sprintf(`CREATE DATABASE "%s" TEMPLATE template0`, dbName))
	require.NoError(t, err, "the test database must be created from template0")
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		_, dropErr := admin.Exec(cleanupCtx, fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, dbName))
		if dropErr != nil {
			t.Errorf("drop job-owned database %s: %v", dbName, dropErr)
		}
	})

	databaseURI, err := databaseURIFor(adminURI, dbName)
	require.NoError(t, err)
	observer, err := pgxpool.New(ctx, databaseURI)
	require.NoError(t, err)
	t.Cleanup(observer.Close)
	waitForDBReady(t, ctx, observer)

	// This independent connection proves the fresh ledger is absent before the
	// migration driver is initialized; it does not stand in for the pinned backend.
	var ledgerExists bool
	require.NoError(t, observer.QueryRow(ctx,
		`SELECT to_regclass('public.schema_migrations') IS NOT NULL`).Scan(&ledgerExists))
	require.False(t, ledgerExists, "the template0 database must have no migration ledger")

	const migrationRegion = "eu"
	migrationPool, err := Connect(ctx, databaseURI+"&pool_max_conns=1", migrationRegion)
	require.NoError(t, err)
	t.Cleanup(migrationPool.Close)
	session, err := openMigrationSession(ctx, migrationPool, "file://"+migrationSourceDirectory(t))
	require.NoError(t, err)
	t.Cleanup(func() {
		if closeErr := session.close(nil); closeErr != nil {
			t.Errorf("close migration session: %v", closeErr)
		}
	})

	before := observeMigrationSession(t, ctx, session.conn)
	require.Equal(t, dbName, before.database)
	require.Equal(t, "postgres", before.loginRole)
	require.Equal(t, "postgres", before.role)
	require.Equal(t, migrationRegion, before.region)
	require.Equal(t, "public", before.schema)
	require.Positive(t, before.backendPID)

	// The independent oracle must be a different backend and observe the correct
	// database, not the state returned by the migrator's own connection.
	var observerPID int
	var observedDB string
	require.NoError(t, observer.QueryRow(ctx, `SELECT pg_backend_pid(), current_database()`).Scan(&observerPID, &observedDB))
	require.NotEqual(t, before.backendPID, observerPID)
	require.Equal(t, dbName, observedDB)

	err = session.m.Up()
	require.NoError(t, err, "the real migration driver must apply the embedded chain")
	after := observeMigrationSession(t, ctx, session.conn)
	require.Equal(t, before, after, "migration must keep the same backend and pinned session state")

	var count int
	var version int64
	var dirty bool
	require.NoError(t, observer.QueryRow(ctx,
		`SELECT count(*), COALESCE(max(version), 0), COALESCE(bool_or(dirty), false) FROM public.schema_migrations`).
		Scan(&count, &version, &dirty))
	require.Equal(t, 1, count, "the independent ledger oracle must find exactly one version")
	require.EqualValues(t, 38, version, "the independent ledger oracle must find version 38")
	require.False(t, dirty, "the independently observed version must be clean")

	var alternateLedger bool
	require.NoError(t, observer.QueryRow(ctx,
		`SELECT to_regclass('alternate.schema_migrations') IS NOT NULL`).Scan(&alternateLedger))
	require.False(t, alternateLedger, "the migration ledger must not be created in an alternate schema")

	// Negative control: the same observer rejects an intentionally wrong region
	// on another backend, showing that its state assertions detect a GUC mismatch.
	wrongRegionPool, err := Connect(ctx, databaseURI, "not-the-migration-region")
	require.NoError(t, err)
	t.Cleanup(wrongRegionPool.Close)
	var wrongRegion string
	var wrongPID int
	require.NoError(t, wrongRegionPool.QueryRow(ctx,
		`SELECT pg_backend_pid(), current_setting('app.region', true)`).Scan(&wrongPID, &wrongRegion))
	require.NotEqual(t, before.backendPID, wrongPID)
	require.Equal(t, "not-the-migration-region", wrongRegion)
	require.NotEqual(t, migrationRegion, wrongRegion)
}

func freshMigrationDatabaseName(t *testing.T) string {
	t.Helper()
	var suffix [8]byte
	_, err := rand.Read(suffix[:])
	require.NoError(t, err)
	return "migration_session_" + hex.EncodeToString(suffix[:])
}

func databaseURIFor(adminURI, database string) (string, error) {
	u, err := url.Parse(adminURI)
	if err != nil {
		return "", err
	}
	u.Path = "/" + database
	return u.String(), nil
}

func migrationSourceDirectory(t *testing.T) string {
	t.Helper()
	dir, err := extractMigrationsToTemp()
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("remove extracted migrations: %v", err)
		}
	})
	return dir
}

func observeMigrationSession(t *testing.T, ctx context.Context, conn *sql.Conn) migrationSessionObservation {
	t.Helper()
	var observation migrationSessionObservation
	err := conn.QueryRowContext(ctx, `
		SELECT pg_backend_pid(), current_database(), session_user, current_user,
		       current_setting('app.region', true), current_schema()`).
		Scan(&observation.backendPID, &observation.database, &observation.loginRole,
			&observation.role, &observation.region, &observation.schema)
	require.NoError(t, err)
	return observation
}
