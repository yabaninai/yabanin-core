//go:build integration

package migrate

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

const (
	cmPrivateOptInEnv = "YABANIN_CM_FRESH_SESSION"
	cmPrivateDBName   = "postgres"
)

var (
	cmPrivatePeerIDPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	cmPrivateMarkerPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	cmPrivatePasswordPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	cmPrivateDBPattern       = regexp.MustCompile(`^cm_[a-z0-9]{24}$`)
	cmPrivateOwnerPattern    = regexp.MustCompile(`^cm_owner_[a-z0-9]{24}$`)
)

type cmPrivateStandConfig struct {
	password string
	marker   string
	peerID   string
}

func cmReadPrivateStandConfig(getenv func(string) string) (cmPrivateStandConfig, bool, error) {
	optIn := getenv(cmPrivateOptInEnv)
	if optIn == "" {
		return cmPrivateStandConfig{}, false, nil
	}
	if optIn != "1" {
		return cmPrivateStandConfig{}, false, fmt.Errorf("%s must be exactly 1", cmPrivateOptInEnv)
	}
	if err := cmRejectAmbientPGConfiguration(); err != nil {
		return cmPrivateStandConfig{}, false, err
	}
	passwordPath := getenv("YABANIN_CM_PRIVATE_PASSWORD_FILE")
	marker := getenv("YABANIN_CM_PRIVATE_JOB_MARKER")
	peerID := getenv("YABANIN_CM_PRIVATE_PEER_ID")
	if err := cmValidatePrivateStandInputs(passwordPath, marker, peerID); err != nil {
		return cmPrivateStandConfig{}, false, err
	}
	password, err := cmReadPrivatePassword(passwordPath)
	if err != nil {
		return cmPrivateStandConfig{}, false, err
	}
	app, err := cmPrivateApplicationName(marker)
	if err != nil {
		return cmPrivateStandConfig{}, false, err
	}
	return cmPrivateStandConfig{password: password, marker: app, peerID: peerID}, true, nil
}

// PostgreSQL truncates application_name at 63 bytes. Encode all 256 bits in
// 43 URL-safe characters so the server can attest the exact session marker.
func cmPrivateApplicationName(marker string) (string, error) {
	b, err := hex.DecodeString(marker)
	if err != nil || len(b) != 32 {
		return "", errors.New("invalid private job marker")
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func cmRejectAmbientPGConfiguration() error {
	for _, key := range os.Environ() {
		name, _, _ := strings.Cut(key, "=")
		if strings.HasPrefix(name, "PG") || name == "HOME" {
			return fmt.Errorf("ambient PostgreSQL or home configuration is not permitted")
		}
	}
	return nil
}

func cmValidatePrivateStandInputs(passwordPath, marker, peerID string) error {
	if passwordPath == "" || !filepath.IsAbs(passwordPath) || !cmPrivateMarkerPattern.MatchString(marker) || !cmPrivatePeerIDPattern.MatchString(peerID) {
		return fmt.Errorf("private stand requires an absolute password-file path, safe job marker, and full peer ID")
	}
	return nil
}

func cmReadPrivatePassword(passwordPath string) (string, error) {
	info, err := os.Lstat(passwordPath)
	if err != nil {
		return "", fmt.Errorf("private password file is unavailable")
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return "", fmt.Errorf("private password file must be a regular 0600 file")
	}
	passwordBytes, err := os.ReadFile(passwordPath)
	if err != nil {
		return "", fmt.Errorf("private password file is unreadable")
	}
	password := strings.TrimSuffix(string(passwordBytes), "\n")
	if !cmPrivatePasswordPattern.MatchString(password) {
		return "", fmt.Errorf("private password file must contain one 256-bit hexadecimal password")
	}
	return password, nil
}

func cmPrivateRequirePeer(t *testing.T, peerID string) {
	t.Helper()
	for _, path := range []string{"/proc/self/cgroup", "/proc/1/cgroup"} {
		data, err := os.ReadFile(path)
		require.NoError(t, err, "private peer identity must be observable")
		if strings.Contains(string(data), peerID) {
			return
		}
	}
	t.Fatalf("verified full peer identity is not present in this process cgroup")
}

func cmPrivatePool(t *testing.T, ctx context.Context, database, password, marker, region string) *pgxpool.Pool {
	t.Helper()
	uri := fmt.Sprintf("postgres://postgres:%s@127.0.0.1:5432/%s?sslmode=disable&application_name=%s", password, database, marker)
	pool, err := Connect(ctx, uri, region)
	require.NoError(t, err, "connect to private PG peer")
	t.Cleanup(pool.Close)
	return pool
}

func cmPrivateRandomName(t *testing.T) string {
	t.Helper()
	bytes := make([]byte, 12)
	_, err := rand.Read(bytes)
	require.NoError(t, err)
	return "cm_" + hex.EncodeToString(bytes)
}

func cmPrivateCheckIdentity(ctx context.Context, conn *sql.Conn, database, marker, owner, wantRegion, wantSchema string) error {
	var db, login, current, dbOwner, region, schema, app string
	var serverAddr net.IP
	var serverPort int
	var version int
	err := conn.QueryRowContext(ctx, `SELECT current_database(), session_user, current_user,
 pg_get_userbyid(d.datdba), current_setting('app.region', true), current_schema(),
 current_setting('application_name'), inet_server_addr(), inet_server_port(), current_setting('server_version_num')::int
 FROM pg_database d WHERE d.datname=current_database()`).Scan(&db, &login, &current, &dbOwner, &region, &schema, &app, &serverAddr, &serverPort, &version)
	if err != nil {
		return err
	}
	if err := cmCheckDatabaseIdentity(db, login, current, dbOwner, database, owner); err != nil {
		return err
	}
	if err := cmCheckRegionSchemaIdentity(region, schema, wantRegion, wantSchema); err != nil {
		return err
	}
	if err := cmCheckPeerIdentity(app, marker, serverAddr, serverPort, version); err != nil {
		return err
	}
	return nil
}

func cmCheckDatabaseIdentity(database, login, current, actualOwner, expectedDB, expectedOwner string) error {
	if database != expectedDB || login != "postgres" || current != "postgres" || actualOwner != expectedOwner || expectedOwner != "postgres" {
		return errors.New("private migration database owner or role identity mismatch")
	}
	return nil
}

func cmCheckRegionSchemaIdentity(region, schema, expectedRegion, expectedSchema string) error {
	if region != "eu" || schema != "public" || expectedRegion != "eu" || expectedSchema != "public" {
		return errors.New("private migration region or schema identity mismatch")
	}
	return nil
}

func cmCheckPeerIdentity(app, marker string, address net.IP, port, version int) error {
	if app != marker || address.String() != "127.0.0.1" || port != 5432 || version < 160000 || version >= 170000 {
		return errors.New("private migration peer identity mismatch")
	}
	return nil
}

func cmPrivateRequirePristine(ctx context.Context, observer *pgxpool.Pool, database string) error {
	var currentDB string
	if err := observer.QueryRow(ctx, "SELECT current_database()").Scan(&currentDB); err != nil {
		return err
	}
	if currentDB != database {
		return errors.New("pristine observer is connected to an unexpected database")
	}
	var exists bool
	err := observer.QueryRow(ctx, `SELECT to_regclass('public.schema_migrations') IS NOT NULL`).Scan(&exists)
	if err != nil {
		return err
	}
	if exists {
		return errors.New("fresh database already has a migration ledger")
	}
	var owner string
	if err := observer.QueryRow(ctx, `SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname=$1`, database).Scan(&owner); err != nil {
		return err
	}
	if owner != "postgres" {
		return errors.New("fresh database owner is not postgres")
	}
	return nil
}

func cmPrivateCreateTemplate0DB(ctx context.Context, admin *pgxpool.Pool, name, owner string) error {
	if !cmPrivateDBPattern.MatchString(name) || owner != "postgres" && !cmPrivateOwnerPattern.MatchString(owner) {
		return errors.New("unsafe generated database name or owner")
	}
	_, err := admin.Exec(ctx, `CREATE DATABASE "`+name+`" TEMPLATE template0 OWNER "`+owner+`"`)
	return err
}

func cmPrivateVerifyLedger(ctx context.Context, observer *pgxpool.Pool, database string) error {
	var currentDB string
	if err := observer.QueryRow(ctx, "SELECT current_database()").Scan(&currentDB); err != nil {
		return err
	}
	if currentDB != database {
		return errors.New("ledger observer is connected to an unexpected database")
	}
	var count int
	var version int64
	var dirty bool
	err := observer.QueryRow(ctx, `SELECT COUNT(*), COALESCE(MAX(version),0), COALESCE(BOOL_OR(dirty),false) FROM public.schema_migrations`).Scan(&count, &version, &dirty)
	if err != nil {
		return err
	}
	if count != 1 || version != 39 || dirty {
		return fmt.Errorf("independent ledger observation was not exactly clean version 39")
	}
	return nil
}

func TestCMPrivateApplicationNamePreservesMarker(t *testing.T) {
	prefix := strings.Repeat("f", 63)
	first, err := cmPrivateApplicationName(prefix + "0")
	require.NoError(t, err)
	last, err := cmPrivateApplicationName(prefix + "f")
	require.NoError(t, err)
	require.Len(t, last, 43)
	require.NotEqual(t, first, last)
	data, err := base64.RawURLEncoding.DecodeString(last)
	require.NoError(t, err)
	require.Equal(t, prefix+"f", hex.EncodeToString(data))
	_, err = cmPrivateApplicationName(prefix)
	require.Error(t, err)
}

func TestCMFreshPrivatePeerMigrationSessionOptInGuards(t *testing.T) {
	if _, opted, err := cmReadPrivateStandConfig(func(string) string { return "" }); err != nil || opted {
		t.Fatalf("absent opt-in must remain inert: opted=%v err=%v", opted, err)
	}
	if _, _, err := cmReadPrivateStandConfig(func(key string) string {
		if key == cmPrivateOptInEnv {
			return "true"
		}
		return ""
	}); err == nil {
		t.Fatal("malformed opt-in must fail closed")
	}
	for label, values := range map[string][3]string{
		"missing marker":  {"/private/password", "", strings.Repeat("a", 64)},
		"bad peer ID":     {"/private/password", strings.Repeat("b", 64), "peer"},
		"relative secret": {"password", strings.Repeat("b", 64), strings.Repeat("a", 64)},
	} {
		t.Run(label, func(t *testing.T) {
			if err := cmValidatePrivateStandInputs(values[0], values[1], values[2]); err == nil {
				t.Fatal("malformed opt-in configuration must fail closed")
			}
		})
	}
	passwordFile := filepath.Join(t.TempDir(), "password")
	require.NoError(t, os.WriteFile(passwordFile, []byte(strings.Repeat("c", 64)+"\n"), 0600))
	require.NoError(t, os.Chmod(passwordFile, 0600))
	password, err := cmReadPrivatePassword(passwordFile)
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("c", 64), password)
	require.NoError(t, os.Chmod(passwordFile, 0644))
	_, err = cmReadPrivatePassword(passwordFile)
	require.Error(t, err, "insecure password-file mode must be rejected")
}

func TestCMFreshPrivatePeerMigrationSession(t *testing.T) {
	config, opted, err := cmReadPrivateStandConfig(os.Getenv)
	if err != nil {
		t.Fatalf("invalid private migration opt-in: %v", err)
	}
	if !opted {
		t.Skip("private PG16 peer opt-in is absent")
	}
	cmPrivateRequirePeer(t, config.peerID)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	adminURI := fmt.Sprintf("postgres://postgres:%s@127.0.0.1:5432/%s?sslmode=disable&application_name=%s", config.password, cmPrivateDBName, config.marker)
	admin, err := Connect(ctx, adminURI, "eu")
	require.NoError(t, err, "private PG admin connection")
	t.Cleanup(admin.Close)
	require.NoError(t, admin.Ping(ctx))

	badURI := fmt.Sprintf("postgres://postgres:%s@127.0.0.1:5432/%s?sslmode=disable&application_name=%s", config.password+"0", cmPrivateDBName, config.marker)
	badConn, badErr := pgx.Connect(ctx, badURI)
	if badConn != nil {
		_ = badConn.Close(ctx)
	}
	var pgErr *pgconn.PgError
	require.ErrorAs(t, badErr, &pgErr, "wrong password must be rejected before any database creation")
	require.Equal(t, "28P01", pgErr.Code)

	var version int
	var addr net.IP
	var port int
	var app string
	require.NoError(t, admin.QueryRow(ctx, `SELECT current_setting('server_version_num')::int, inet_server_addr(), inet_server_port(), current_setting('application_name')`).Scan(&version, &addr, &port, &app))
	require.GreaterOrEqual(t, version, 160000)
	require.Less(t, version, 170000)
	require.Equal(t, "127.0.0.1", addr.String())
	require.Equal(t, 5432, port)
	require.Equal(t, config.marker, app)
	var verifier string
	require.NoError(t, admin.QueryRow(ctx, `SELECT rolpassword FROM pg_authid WHERE rolname='postgres'`).Scan(&verifier))
	require.True(t, strings.HasPrefix(verifier, "SCRAM-SHA-256$"), "admin login must use a SCRAM verifier")
	var templateOwner string
	var isTemplate bool
	require.NoError(t, admin.QueryRow(ctx, `SELECT pg_get_userbyid(datdba), datistemplate FROM pg_database WHERE datname='template0'`).Scan(&templateOwner, &isTemplate))
	require.Equal(t, "postgres", templateOwner)
	require.True(t, isTemplate)

	privateDB := cmPrivateRandomName(t)
	require.NoError(t, cmPrivateCreateTemplate0DB(ctx, admin, privateDB, "postgres"))
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, _ = admin.Exec(cleanup, `DROP DATABASE IF EXISTS "`+privateDB+`" WITH (FORCE)`)
	})
	observerDB := cmPrivatePool(t, ctx, privateDB, config.password, config.marker, "eu")
	require.NoError(t, cmPrivateRequirePristine(ctx, observerDB, privateDB), "pristine template0 database must be checked before opening a migration driver")
	staleDB := cmPrivateRandomName(t)
	require.NoError(t, cmPrivateCreateTemplate0DB(ctx, admin, staleDB, "postgres"))
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, _ = admin.Exec(cleanup, `DROP DATABASE IF EXISTS "`+staleDB+`" WITH (FORCE)`)
	})
	staleObserver := cmPrivatePool(t, ctx, staleDB, config.password, config.marker, "eu")
	_, err = staleObserver.Exec(ctx, `CREATE TABLE public.schema_migrations (version bigint NOT NULL, dirty boolean NOT NULL)`)
	require.NoError(t, err)
	require.Error(t, cmPrivateRequirePristine(ctx, staleObserver, staleDB), "a pre-existing ledger must be refused before opening a migration driver")
	staleObserver.Close()
	wrongOwnerDB := cmPrivateRandomName(t)
	ownerRole := "cm_owner_" + wrongOwnerDB[3:]
	_, err = admin.Exec(ctx, `CREATE ROLE "`+ownerRole+`"`)
	require.NoError(t, err)
	require.NoError(t, cmPrivateCreateTemplate0DB(ctx, admin, wrongOwnerDB, ownerRole))
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, _ = admin.Exec(cleanup, `DROP DATABASE IF EXISTS "`+wrongOwnerDB+`" WITH (FORCE)`)
		_, _ = admin.Exec(cleanup, `DROP ROLE IF EXISTS "`+ownerRole+`"`)
	})
	wrongOwnerPool := cmPrivatePool(t, ctx, wrongOwnerDB, config.password, config.marker, "eu")
	wrongOwnerSQLDB := stdlib.OpenDBFromPool(wrongOwnerPool)
	defer wrongOwnerSQLDB.Close()
	wrongOwnerDBConn, err := wrongOwnerSQLDB.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = wrongOwnerDBConn.Close() }()
	require.Error(t, cmPrivateCheckIdentity(ctx, wrongOwnerDBConn, wrongOwnerDB, config.marker, "postgres", "eu", "public"), "a database owned by an unexpected role must be refused before migration")
	require.NoError(t, wrongOwnerDBConn.Close())
	wrongOwnerPool.Close()

	pool, err := Connect(ctx, fmt.Sprintf("postgres://postgres:%s@127.0.0.1:5432/%s?sslmode=disable&application_name=%s&pool_max_conns=1", config.password, privateDB, config.marker), "eu")
	require.NoError(t, err)
	defer pool.Close()
	preflightDB := stdlib.OpenDBFromPool(pool)
	defer preflightDB.Close()
	preflight, err := preflightDB.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = preflight.Close() }()
	var owner string
	require.NoError(t, observerDB.QueryRow(ctx, `SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname=$1`, privateDB).Scan(&owner))
	require.NoError(t, cmPrivateCheckIdentity(ctx, preflight, privateDB, config.marker, owner, "eu", "public"), "verify the fresh owner, region, schema, and backend before constructing the migration driver")
	_, err = preflight.ExecContext(ctx, "SET search_path TO pg_catalog")
	require.NoError(t, err)
	require.Error(t, cmPrivateCheckIdentity(ctx, preflight, privateDB, config.marker, owner, "eu", "public"), "wrong schema must be refused before migration")
	_, err = preflight.ExecContext(ctx, "SET search_path TO public")
	require.NoError(t, err)
	_, err = preflight.ExecContext(ctx, "SELECT set_config('app.region', 'us', false)")
	require.NoError(t, err)
	require.Error(t, cmPrivateCheckIdentity(ctx, preflight, privateDB, config.marker, owner, "eu", "public"), "wrong region must be refused before migration")
	_, err = preflight.ExecContext(ctx, "SELECT set_config('app.region', 'eu', false)")
	require.NoError(t, err)
	require.Error(t, cmPrivateCheckIdentity(ctx, preflight, privateDB, "wrong-marker", owner, "eu", "public"), "unexpected private job marker must be refused before migration")
	require.Error(t, cmPrivateCheckIdentity(ctx, preflight, privateDB, config.marker, "other_owner", "eu", "public"), "wrong owner must be refused before migration")
	require.NoError(t, preflight.Close())
	source, err := extractMigrationsToTemp()
	require.NoError(t, err)
	defer os.RemoveAll(source)
	session, err := openMigrationSession(ctx, pool, "file://"+source)
	require.NoError(t, err)
	sessionClosed := false
	defer func() {
		if !sessionClosed {
			_ = session.close(nil)
		}
	}()
	var pinnedPID int
	require.NoError(t, session.conn.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pinnedPID))
	var sessionIdentity string
	require.NoError(t, session.conn.QueryRowContext(ctx, "SELECT current_database()").Scan(&sessionIdentity))
	require.Equal(t, privateDB, sessionIdentity)
	require.NoError(t, cmPrivateCheckIdentity(ctx, session.conn, privateDB, config.marker, owner, "eu", "public"))
	applyErr := applyDirection(ctx, session, nil)
	if errors.Is(applyErr, migrate.ErrNoChange) {
		applyErr = nil
	}
	require.NoError(t, applyErr)
	var postMigrationPID int
	require.NoError(t, session.conn.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&postMigrationPID))
	require.Equal(t, pinnedPID, postMigrationPID, "migration and its post-check must use the same pinned backend")
	require.NoError(t, cmPrivateCheckIdentity(ctx, session.conn, privateDB, config.marker, owner, "eu", "public"), "the pinned session identity must remain stable after migration")
	closeErr := session.close(applyErr)
	sessionClosed = true
	require.NoError(t, closeErr)
	require.NoError(t, pool.Ping(ctx))
	var observerPID int
	require.NoError(t, observerDB.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&observerPID))
	require.NotEqual(t, pinnedPID, observerPID, "ledger oracle must be a distinct backend")
	require.NoError(t, cmPrivateVerifyLedger(ctx, observerDB, privateDB))
	observerDB.Close()

	// Full Run is an independent claim against a second template0 database.
	runDB := cmPrivateRandomName(t)
	require.NoError(t, cmPrivateCreateTemplate0DB(ctx, admin, runDB, "postgres"))
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, _ = admin.Exec(cleanup, `DROP DATABASE IF EXISTS "`+runDB+`" WITH (FORCE)`)
	})
	runObserver := cmPrivatePool(t, ctx, runDB, config.password, config.marker, "eu")
	require.NoError(t, cmPrivateRequirePristine(ctx, runObserver, runDB))
	result, err := Run(ctx, fmt.Sprintf("postgres://postgres:%s@127.0.0.1:5432/%s?sslmode=disable&application_name=%s", config.password, runDB, config.marker), "eu")
	require.NoError(t, err)
	require.EqualValues(t, 39, result.Version)
	require.NoError(t, cmPrivateVerifyLedger(ctx, runObserver, runDB))
	var viewCount int
	require.NoError(t, runObserver.QueryRow(ctx, `SELECT COUNT(*) FROM pg_views WHERE schemaname='public' AND viewname = ANY($1)`, []string{"beta_dau_daily", "beta_requests_daily", "beta_onboarding_ttfq", "beta_provider_distribution", "beta_provider_errors", "beta_latency_daily", "beta_cache_hit_rate_daily"}).Scan(&viewCount))
	require.Equal(t, 7, viewCount)
}
