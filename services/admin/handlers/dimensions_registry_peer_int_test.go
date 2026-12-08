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
	mode := os.Getenv("YABANIN_CM_MOUNTED_PEER")
	if mode == "" {
		return testdb.Postgres(t)
	}
	if mode != "1" || t.Name() != mountedPeerTest || testing.Short() {
		t.Fatal("private peer requires the named non-short mounted test")
	}
	return mountedRegistryPrivatePeer(t)
}

func mountedPeerDSN(password string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword("postgres", password), Host: "127.0.0.1:5432", Path: "/yabanin", RawQuery: "sslmode=disable"}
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
	if _, err = os.Stat(filepath.Join(home, ".pg_service.conf")); !os.IsNotExist(err) {
		return "", "", errors.New("postgres service configuration forbidden")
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
	dsn := mountedPeerDSN(password)
	wrong, err := pgx.Connect(ctx, mountedPeerDSN(password+"-deliberately-wrong"))
	if wrong != nil {
		_ = wrong.Close(ctx)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "28P01" {
		t.Fatal("private peer wrong-password control failed")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("private peer pool setup failed")
	}
	t.Cleanup(pool.Close)
	verifyMountedPeer(t, ctx, pool, marker)
	if _, err = migrate.Run(ctx, dsn, "sg"); err != nil {
		t.Fatal("private peer migration failed")
	}
	return pool
}

func verifyMountedPeer(t *testing.T, ctx context.Context, pool *pgxpool.Pool, marker string) {
	t.Helper()
	var db, user, session, addr, actualMarker string
	var scram bool
	var version, objects int
	err := pool.QueryRow(ctx, `SELECT current_database(), current_user, session_user, host(inet_server_addr()),
		current_setting('yabanin.fixture_marker', true),
		coalesce((SELECT rolpassword LIKE 'SCRAM-SHA-256$%' FROM pg_authid WHERE rolname=current_user), false),
		current_setting('server_version_num')::int,
		(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public')`).Scan(&db, &user, &session, &addr, &actualMarker, &scram, &version, &objects)
	if err != nil || db != "yabanin" || user != "postgres" || session != user || addr != "127.0.0.1" || actualMarker != marker || !scram {
		t.Fatal("private peer identity check failed")
	}
	if !mountedPeerPG16(version) || objects != 0 {
		t.Fatal("private peer identity or empty database check failed")
	}
}

func mountedPeerPG16(version int) bool {
	return version >= 160000 && version < 170000
}

func TestMountedPeerInputsRejectUnsafeInputs(t *testing.T) {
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
	if err != nil || c.Host != "127.0.0.1" || c.Port != 5432 || c.Database != "yabanin" || c.User != "postgres" {
		t.Fatal("unexpected peer target")
	}
}

func TestMountedPeerRejectsInvalidJobAndPasswordFile(t *testing.T) {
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
