//go:build integration

package handlers

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/migrate"
	"github.com/reireirei/yabanin/pkg/testdb"
)

const mountedPeerTest = "TestMountedDimensionalRegistryScopes_RealStore"

var mountedPeerID = regexp.MustCompile(`^[a-f0-9]{64}$`)

func mountedRegistryPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	enabled, err := mountedPeerOptIn()
	if err != nil {
		t.Fatal(err)
	}
	if !enabled {
		return testdb.Postgres(t)
	}
	if t.Name() != mountedPeerTest || testing.Short() {
		t.Fatal("private peer requires the named non-short mounted test")
	}
	return mountedRegistryPrivatePeer(t)
}

func mountedPeerOptIn() (bool, error) {
	mode, present := os.LookupEnv("YABANIN_CM_MOUNTED_PEER")
	if !present {
		return false, nil
	}
	if mode != "1" {
		return false, errors.New("private peer opt-in must be exactly 1")
	}
	return true, nil
}

func mountedPeerDSN(password string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword("postgres", password), Host: "127.0.0.1:5432", Path: "/yabanin", RawQuery: url.Values{
		"sslmode":      []string{"disable"},
		"require_auth": []string{"scram-sha-256"},
		"search_path":  []string{"public"},
	}.Encode()}
	return u.String()
}

func mountedPeerInputs() (string, string, error) {
	if !mountedPeerID.MatchString(os.Getenv("YABANIN_CM_PG_CONTAINER_ID")) || !mountedPeerID.MatchString(os.Getenv("YABANIN_CM_PG_MARKER")) {
		return "", "", errors.New("full peer ID and job marker required")
	}
	for _, env := range os.Environ() {
		name, _, _ := strings.Cut(env, "=")
		if strings.HasPrefix(name, "PG") {
			return "", "", errors.New("inherited PG configuration forbidden")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", errors.New("home unavailable")
	}
	for _, name := range []string{".pg_service.conf", ".pgpass"} {
		if _, err = os.Stat(filepath.Join(home, name)); !os.IsNotExist(err) {
			return "", "", errors.New("postgres home configuration forbidden")
		}
	}
	password, err := mountedPeerPassword(os.Getenv("YABANIN_CM_PG_PASSWORD_FILE"))
	return password, os.Getenv("YABANIN_CM_PG_MARKER"), err
}

func mountedPeerPassword(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("private regular password file required")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", errors.New("password file unavailable")
	}
	password := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if password == "" || strings.ContainsAny(password, "\r\n\x00") {
		return "", errors.New("invalid password file")
	}
	return password, nil
}

func mountedRegistryPrivatePeer(t *testing.T) *pgxpool.Pool {
	t.Helper()
	password, marker, err := mountedPeerInputs()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	dsn, poolConfig := mountedPeerConnectionConfigs(t, password)
	verifyMountedPeerRejectsWrongPassword(t, ctx, password)
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatal("private peer pool setup failed")
	}
	t.Cleanup(pool.Close)
	verifyMountedPeer(t, ctx, pool, marker)
	if err = verifyMountedPeerPristine(t, ctx, pool); err != nil {
		t.Fatal("private peer was not pristine before migration")
	}
	result, err := migrate.Run(ctx, dsn, "sg")
	if err != nil {
		t.Fatal("private peer migration failed")
	}
	if result.Version != 38 || result.Applied <= 0 {
		t.Fatal("private peer migration returned no applied version")
	}
	verifyMountedPeer(t, ctx, pool, marker)
	var version int64
	var rows int
	var dirty bool
	if err = pool.QueryRow(ctx, "SELECT count(*), COALESCE(MAX(version), 0), COALESCE(bool_or(dirty), true) FROM public.schema_migrations").Scan(&rows, &version, &dirty); err != nil || !mountedPeerCleanVersion(rows, version, dirty) {
		t.Fatal("private peer post-migration version binding failed")
	}
	return pool
}

func mountedPeerConnectionConfigs(t *testing.T, password string) (string, *pgxpool.Config) {
	t.Helper()
	dsn := mountedPeerDSN(password)
	poolConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil || !mountedPeerConfigSafe(poolConfig.ConnConfig) {
		t.Fatal("private peer pool config is unsafe")
	}
	// migrate.Run parses this same DSN into its own pgx pool for DDL connections.
	migrationConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil || !mountedPeerConfigSafe(migrationConfig.ConnConfig) {
		t.Fatal("private peer migration config is unsafe")
	}
	return dsn, poolConfig
}

func verifyMountedPeerRejectsWrongPassword(t *testing.T, ctx context.Context, password string) {
	t.Helper()
	wrongConfig, err := pgx.ParseConfig(mountedPeerDSN(password + "-deliberately-wrong"))
	if err != nil || !mountedPeerConfigSafe(wrongConfig) {
		t.Fatal("private peer wrong-password config is unsafe")
	}
	wrong, err := pgx.ConnectConfig(ctx, wrongConfig)
	if wrong != nil {
		_ = wrong.Close(ctx)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "28P01" {
		t.Fatal("private peer wrong-password control failed")
	}
}

func mountedPeerCleanVersion(rows int, version int64, dirty bool) bool {
	return rows == 1 && version == 38 && !dirty
}

func mountedPeerConfigSafe(config *pgx.ConnConfig) bool {
	return config != nil && config.RequireAuth == "scram-sha-256" && config.RuntimeParams["search_path"] == "public"
}

func verifyMountedPeerPristine(t *testing.T, ctx context.Context, pool *pgxpool.Pool) error {
	t.Helper()
	var userSchemas, publicObjects, ledger int
	err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM pg_namespace WHERE nspname !~ '^pg_' AND nspname <> 'information_schema'),
		(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public'),
		(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relname='schema_migrations')`).Scan(&userSchemas, &publicObjects, &ledger)
	if err != nil {
		return err
	}
	if userSchemas != 1 || publicObjects != 0 || ledger != 0 {
		return errors.New("unexpected user schema, public object, or migration ledger")
	}
	return nil
}

func verifyMountedPeer(t *testing.T, ctx context.Context, pool *pgxpool.Pool, marker string) {
	t.Helper()
	var db, user, session, addr, actualMarker string
	var scram bool
	var version int
	var searchPath string
	var schema string
	var explicitPath []string
	var tempSchema uint32
	err := pool.QueryRow(ctx, `SELECT current_database(), current_user, session_user, host(inet_server_addr()),
		current_setting('yabanin.fixture_marker', true),
		coalesce((SELECT rolpassword LIKE 'SCRAM-SHA-256$%' FROM pg_authid WHERE rolname=current_user), false),
		current_setting('server_version_num')::int,
		current_setting('search_path'), current_schema(), current_schemas(false), pg_my_temp_schema()`).Scan(&db, &user, &session, &addr, &actualMarker, &scram, &version, &searchPath, &schema, &explicitPath, &tempSchema)
	if err != nil || db != "yabanin" || user != "postgres" || session != user || addr != "127.0.0.1" || actualMarker != marker || !scram || !mountedPeerSchemaSafe(searchPath, schema, explicitPath, tempSchema) {
		t.Fatal("private peer identity check failed")
	}
	if !mountedPeerPG16(version) {
		t.Fatal("private peer PostgreSQL version check failed")
	}
}

func mountedPeerSchemaSafe(setting, schema string, path []string, tempSchema uint32) bool {
	return setting == "public" && schema == "public" && len(path) == 1 && path[0] == "public" && tempSchema == 0
}

func mountedPeerPG16(version int) bool {
	return version >= 160000 && version < 170000
}

func TestMountedPeerInputsRejectUnsafeInputs(t *testing.T) {
	clearMountedPeerEnvironment(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("YABANIN_CM_PG_CONTAINER_ID", strings.Repeat("a", 64))
	t.Setenv("YABANIN_CM_PG_MARKER", strings.Repeat("b", 64))
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte("fixture-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YABANIN_CM_PG_PASSWORD_FILE", path)
	password, marker, err := mountedPeerInputs()
	if err != nil || password != "fixture-secret" || marker != strings.Repeat("b", 64) {
		t.Fatal("valid fixture input rejected")
	}
	t.Setenv("PGHOST", "attacker.invalid")
	if _, _, err = mountedPeerInputs(); err == nil {
		t.Fatal("inherited PGHOST accepted")
	}
	t.Setenv("PGHOST", "") // Even an empty inherited PG setting must be rejected.
	if _, _, err = mountedPeerInputs(); err == nil {
		t.Fatal("empty PGHOST accepted")
	}
}

func TestMountedPeerDSNFixedEndpoint(t *testing.T) {
	c, err := pgx.ParseConfig(mountedPeerDSN("synthetic"))
	if err != nil || c.Host != "127.0.0.1" || c.Port != 5432 || c.Database != "yabanin" || c.User != "postgres" || !mountedPeerConfigSafe(c) {
		t.Fatal("unexpected peer target")
	}
}

func TestMountedPeerOptInFailsClosed(t *testing.T) {
	t.Setenv("YABANIN_CM_MOUNTED_PEER", "")
	if enabled, err := mountedPeerOptIn(); err == nil || enabled {
		t.Fatal("present-empty private peer opt-in accepted")
	}
	if err := os.Unsetenv("YABANIN_CM_MOUNTED_PEER"); err != nil {
		t.Fatal(err)
	}
	if enabled, err := mountedPeerOptIn(); err != nil || enabled {
		t.Fatal("absent private peer opt-in did not remain disabled")
	}
	t.Setenv("YABANIN_CM_MOUNTED_PEER", "1")
	if enabled, err := mountedPeerOptIn(); err != nil || !enabled {
		t.Fatal("exact private peer opt-in rejected")
	}
}

func TestMountedPeerRejectsInvalidJobAndPasswordFile(t *testing.T) {
	clearMountedPeerEnvironment(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("YABANIN_CM_PG_CONTAINER_ID", strings.Repeat("a", 64))
	t.Setenv("YABANIN_CM_PG_MARKER", strings.Repeat("b", 64))
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YABANIN_CM_PG_PASSWORD_FILE", path)
	t.Setenv("YABANIN_CM_PG_CONTAINER_ID", "invalid")
	if _, _, err := mountedPeerInputs(); err == nil {
		t.Fatal("invalid container ID accepted")
	}
	t.Setenv("YABANIN_CM_PG_CONTAINER_ID", strings.Repeat("a", 64))
	t.Setenv("YABANIN_CM_PG_MARKER", "invalid")
	if _, _, err := mountedPeerInputs(); err == nil {
		t.Fatal("invalid marker accepted")
	}
	t.Setenv("YABANIN_CM_PG_MARKER", strings.Repeat("b", 64))
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mountedPeerInputs(); err == nil {
		t.Fatal("public password file accepted")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("first\nsecond\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mountedPeerInputs(); err == nil {
		t.Fatal("multiline password accepted")
	}
}

func clearMountedPeerEnvironment(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "PG") {
			value, present := os.LookupEnv(name)
			if present {
				if err := os.Unsetenv(name); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Setenv(name, value) })
			}
		}
	}
}
