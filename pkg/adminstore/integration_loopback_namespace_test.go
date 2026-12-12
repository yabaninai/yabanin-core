//go:build integration

package adminstore

import (
	"context"
	"errors"
	"log/slog"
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
	"github.com/stretchr/testify/require"
)

const (
	loopbackNamespaceTestName = "TestDimensionalMeterRegistryRollback0037Only_Integration"
	loopbackOptInEnv          = "YABANIN_CM_LOOPBACK_NAMESPACE"
	loopbackContainerIDEnv    = "YABANIN_CM_PG_CONTAINER_ID"
	loopbackPasswordFileEnv   = "YABANIN_CM_PG_PASSWORD_FILE"
	loopbackDatabase          = "yabanin"
	loopbackUsername          = "postgres"
)

var fullContainerID = regexp.MustCompile(`^[[:xdigit:]]{64}$`)

func loopbackNamespaceOptedIn(testName string) bool {
	optIn := os.Getenv(loopbackOptInEnv)
	if optIn == "" {
		return false
	}
	if optIn != "1" || testName != loopbackNamespaceTestName {
		panic("CM loopback namespace opt-in is permitted only for " + loopbackNamespaceTestName)
	}
	return true
}

func startStoreDBLoopbackNamespace(t *testing.T) (*Store, string) {
	t.Helper()
	require.Equal(t, loopbackNamespaceTestName, t.Name())
	containerID := os.Getenv(loopbackContainerIDEnv)
	require.Regexp(t, fullContainerID, containerID, "operator must provide the verified peer container ID")
	passwordFile := os.Getenv(loopbackPasswordFileEnv)
	require.NotEmpty(t, passwordFile, "job-protected PostgreSQL password file is required")
	password, err := readLoopbackPassword(passwordFile)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	connString := loopbackConnectionString(password)
	positiveConfig, err := pgx.ParseConfig(connString)
	require.NoError(t, err)
	positiveConfig.Host = "127.0.0.1"
	positiveConfig.Port = 5432
	positiveConfig.Database = loopbackDatabase
	positiveConfig.User = loopbackUsername
	positiveConfig.Password = password

	identity, err := verifyLoopbackPostgresIdentity(ctx, positiveConfig)
	require.NoError(t, err, "positive SCRAM identity check must pass before database mutation")
	require.Equal(t, loopbackDatabase, identity.database)
	require.Equal(t, loopbackUsername, identity.user)
	require.True(t, identity.scramVerifier, "target role must use a SCRAM-SHA-256 password verifier")
	requireWrongLoopbackPasswordRejected(t, ctx, positiveConfig)

	poolConfig, err := pgxpool.ParseConfig(connString)
	require.NoError(t, err)
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	waitForStoreDBReady(t, ctx, pool)

	if _, err := migrate.Run(ctx, connString, "sg"); err != nil {
		pool.Close()
		require.NoError(t, err, "real migration runner must use the fixed private-loopback target")
	}
	return New(pool, slog.Default(), nil), connString
}

type loopbackDatabaseIdentity struct {
	database      string
	user          string
	scramVerifier bool
}

func verifyLoopbackPostgresIdentity(ctx context.Context, config *pgx.ConnConfig) (loopbackDatabaseIdentity, error) {
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return loopbackDatabaseIdentity{}, err
	}
	defer conn.Close(ctx)
	var identity loopbackDatabaseIdentity
	err = conn.QueryRow(ctx, `
		SELECT current_database(), current_user,
		       coalesce((SELECT rolpassword LIKE 'SCRAM-SHA-256$%'
		                 FROM pg_authid WHERE rolname = current_user), false)`).Scan(
		&identity.database, &identity.user, &identity.scramVerifier)
	return identity, err
}

func requireWrongLoopbackPasswordRejected(t *testing.T, ctx context.Context, config *pgx.ConnConfig) {
	t.Helper()
	wrong := config.Copy()
	wrong.Password += "-deliberately-wrong"
	conn, err := pgx.ConnectConfig(ctx, wrong)
	if conn != nil {
		_ = conn.Close(ctx)
	}
	require.Error(t, err, "wrong password must not authenticate to the private target")
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "wrong-password rejection must come from PostgreSQL authentication")
	require.Equal(t, "28P01", pgErr.Code, "negative identity control must fail specifically as invalid_password")
}

func readLoopbackPassword(path string) (string, error) {
	if filepath.Clean(path) != path {
		return "", errors.New("password file path must be canonical")
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return "", errors.New("password file must be a regular file inaccessible to group and other users")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	password := strings.TrimSuffix(string(data), "\n")
	password = strings.TrimSuffix(password, "\r")
	if password == "" || strings.ContainsAny(password, "\r\n\x00") {
		return "", errors.New("password file must contain one non-empty password line")
	}
	return password, nil
}

func loopbackConnectionString(password string) string {
	uri := url.URL{Scheme: "postgres", User: url.UserPassword(loopbackUsername, password), Host: "127.0.0.1:5432", Path: loopbackDatabase}
	query := url.Values{}
	query.Set("sslmode", "disable")
	uri.RawQuery = query.Encode()
	return uri.String()
}

func TestLoopbackNamespaceOptInIsBoundToNamedRollbackTest(t *testing.T) {
	t.Setenv(loopbackOptInEnv, "")
	require.False(t, loopbackNamespaceOptedIn("TestIntegration_ListRequests_FiltersAndPagination"))
	t.Setenv(loopbackOptInEnv, "true")
	require.Panics(t, func() { loopbackNamespaceOptedIn(loopbackNamespaceTestName) })
	t.Setenv(loopbackOptInEnv, "1")
	require.Panics(t, func() { loopbackNamespaceOptedIn("TestIntegration_ListRequests_FiltersAndPagination") })
	require.True(t, loopbackNamespaceOptedIn(loopbackNamespaceTestName))
}

func TestLoopbackNamespaceConnectionIsFixedPrivateLoopback(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://attacker.invalid/other")
	config, err := pgx.ParseConfig(loopbackConnectionString("test-secret"))
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", config.Host)
	require.EqualValues(t, 5432, config.Port)
	require.Equal(t, loopbackDatabase, config.Database)
	require.Equal(t, loopbackUsername, config.User)
	require.Equal(t, "test-secret", config.Password)
	require.NotContains(t, loopbackConnectionString("test-secret"), "localhost")
	require.NotContains(t, loopbackConnectionString("test-secret"), "host=")
	require.NotContains(t, loopbackConnectionString("test-secret"), "socket")
}

func TestLoopbackNamespacePasswordFileRequiresPrivateSingleLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pg-password")
	require.NoError(t, os.WriteFile(path, []byte("synthetic-password\n"), 0600))
	password, err := readLoopbackPassword(path)
	require.NoError(t, err)
	require.Equal(t, "synthetic-password", password)

	require.NoError(t, os.Chmod(path, 0644))
	_, err = readLoopbackPassword(path)
	require.Error(t, err, "a group/other-readable password file must be rejected")
	require.NoError(t, os.Chmod(path, 0600))
	require.NoError(t, os.WriteFile(path, []byte("two\nlines\n"), 0600))
	_, err = readLoopbackPassword(path)
	require.Error(t, err, "multiple password lines must be rejected")
}
