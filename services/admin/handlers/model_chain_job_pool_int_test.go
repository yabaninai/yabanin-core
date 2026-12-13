//go:build integration

package handlers_test

import (
	"context"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

const (
	modelChainJobDatabaseEnv    = "YABANIN_MODEL_CHAIN_TEST_DATABASE"
	modelChainJobUserEnv        = "YABANIN_MODEL_CHAIN_TEST_USER"
	modelChainJobPasswordEnv    = "YABANIN_MODEL_CHAIN_TEST_PASSWORD"
	modelChainJobMarkerEnv      = "YABANIN_MODEL_CHAIN_TEST_MARKER"
	modelChainJobConnectTimeout = 5 * time.Second
	modelChainJobQueryTimeout   = 5 * time.Second
)

const (
	modelChainJobStatementTimeout = "5000ms"
	modelChainJobLockTimeout      = "2000ms"
)

var modelChainJobIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_$]{0,62}$`)

type modelChainJobConfig struct {
	database string
	user     string
	password string
	marker   string
}

type modelChainJobIdentity struct {
	database         string
	user             string
	sessionUser      string
	serverVersionNum int32
	marker           string
	serverAddress    string
}

func modelChainJobConfigFromValues(values map[string]string) (modelChainJobConfig, bool, error) {
	var config modelChainJobConfig
	allowed := map[string]*string{
		modelChainJobDatabaseEnv: &config.database,
		modelChainJobUserEnv:     &config.user,
		modelChainJobPasswordEnv: &config.password,
		modelChainJobMarkerEnv:   &config.marker,
	}
	configured := false
	for name := range values {
		if _, ok := allowed[name]; !ok {
			return modelChainJobConfig{}, false, errors.New("unsupported job PostgreSQL setting")
		}
		configured = true
	}
	if !configured {
		return modelChainJobConfig{}, false, nil
	}
	for name, target := range allowed {
		value, ok := values[name]
		if !ok || value == "" {
			return modelChainJobConfig{}, false, errors.New("incomplete job PostgreSQL settings")
		}
		*target = value
	}
	if !modelChainJobIdentifier.MatchString(config.database) || !modelChainJobIdentifier.MatchString(config.user) || config.marker == "" {
		return modelChainJobConfig{}, false, errors.New("invalid job PostgreSQL identity")
	}
	return config, true, nil
}

func rejectAmbientModelChainJobPostgresSettings(environ []string) error {
	for _, entry := range environ {
		name, _, ok := strings.Cut(entry, "=")
		if ok && strings.HasPrefix(name, "PG") {
			return errors.New("ambient PostgreSQL settings are unsupported")
		}
	}
	return nil
}

func modelChainJobPoolConfig(config modelChainJobConfig, environ []string) (*pgxpool.Config, error) {
	if err := rejectAmbientModelChainJobPostgresSettings(environ); err != nil {
		return nil, err
	}
	endpoint := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(config.user, config.password),
		Host:   "127.0.0.1:5432",
		Path:   "/" + config.database,
	}
	query := endpoint.Query()
	query.Set("sslmode", "disable")
	endpoint.RawQuery = query.Encode()
	poolConfig, err := pgxpool.ParseConfig(endpoint.String())
	if err != nil {
		return nil, errors.New("invalid job PostgreSQL connection settings")
	}
	poolConfig.ConnConfig.ConnectTimeout = modelChainJobConnectTimeout
	poolConfig.ConnConfig.Fallbacks = nil
	poolConfig.ConnConfig.TLSConfig = nil
	poolConfig.ConnConfig.RuntimeParams["statement_timeout"] = modelChainJobStatementTimeout
	poolConfig.ConnConfig.RuntimeParams["lock_timeout"] = modelChainJobLockTimeout
	poolConfig.MaxConns = 2
	poolConfig.MinConns = 0
	poolConfig.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		queryCtx, cancel := context.WithTimeout(ctx, modelChainJobQueryTimeout)
		defer cancel()
		var actual modelChainJobIdentity
		err := conn.QueryRow(queryCtx, `
			SELECT current_database(), current_user, session_user,
			       current_setting('server_version_num')::int,
			       current_setting('yabanin.fixture_marker', true),
			       host(inet_server_addr())`).Scan(
			&actual.database, &actual.user, &actual.sessionUser, &actual.serverVersionNum,
			&actual.marker, &actual.serverAddress)
		if err != nil || validateModelChainJobIdentity(config.identity(), actual) != nil {
			return errors.New("job PostgreSQL fixture failed identity qualification")
		}
		return nil
	}
	return poolConfig, nil
}

func validateModelChainJobIdentity(expected, actual modelChainJobIdentity) error {
	if expected.database == "" || expected.user == "" || expected.marker == "" ||
		actual.database != expected.database || actual.user != expected.user ||
		actual.sessionUser != expected.user || actual.marker != expected.marker || !isModelChainJobServer(actual) {
		return errors.New("job PostgreSQL identity or server qualification mismatch")
	}
	return nil
}

func isModelChainJobServer(actual modelChainJobIdentity) bool {
	return actual.serverAddress == "127.0.0.1" && actual.serverVersionNum >= 160000 && actual.serverVersionNum < 170000
}

func modelChainJobPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	values := map[string]string{}
	for _, name := range []string{modelChainJobDatabaseEnv, modelChainJobUserEnv, modelChainJobPasswordEnv, modelChainJobMarkerEnv} {
		if value, ok := os.LookupEnv(name); ok {
			values[name] = value
		}
	}
	config, configured, err := modelChainJobConfigFromValues(values)
	if err != nil {
		t.Fatal("invalid job-owned PostgreSQL fixture configuration")
	}
	if !configured {
		return testdb.Postgres(t)
	}
	poolConfig, err := modelChainJobPoolConfig(config, os.Environ())
	if err != nil {
		t.Fatal("invalid job-owned PostgreSQL fixture configuration")
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), poolConfig)
	if err != nil {
		t.Fatal("job-owned PostgreSQL fixture is unavailable")
	}
	acquireCtx, cancel := context.WithTimeout(context.Background(), modelChainJobQueryTimeout)
	conn, err := pool.Acquire(acquireCtx)
	cancel()
	if err != nil {
		pool.Close()
		t.Fatal("job-owned PostgreSQL fixture failed identity qualification")
	}
	conn.Release()
	t.Cleanup(pool.Close)
	return pool
}

func (config modelChainJobConfig) identity() modelChainJobIdentity {
	return modelChainJobIdentity{database: config.database, user: config.user, marker: config.marker}
}

func TestModelChainJobPoolConfigRejectsPartialAndUnsupportedSettings(t *testing.T) {
	valid := map[string]string{
		modelChainJobDatabaseEnv: "model_chain_job",
		modelChainJobUserEnv:     "model_chain_user",
		modelChainJobPasswordEnv: "secret",
		modelChainJobMarkerEnv:   "random-marker",
	}
	for _, tc := range []struct {
		name   string
		values map[string]string
	}{
		{name: "partial", values: map[string]string{modelChainJobUserEnv: "model_chain_user"}},
		{name: "missing password", values: map[string]string{modelChainJobDatabaseEnv: valid[modelChainJobDatabaseEnv], modelChainJobUserEnv: valid[modelChainJobUserEnv], modelChainJobMarkerEnv: valid[modelChainJobMarkerEnv]}},
		{name: "empty password", values: map[string]string{modelChainJobDatabaseEnv: valid[modelChainJobDatabaseEnv], modelChainJobUserEnv: valid[modelChainJobUserEnv], modelChainJobPasswordEnv: "", modelChainJobMarkerEnv: valid[modelChainJobMarkerEnv]}},
		{name: "arbitrary DSN", values: map[string]string{"DATABASE_URL": "postgres://elsewhere/db"}},
		{name: "invalid database identifier", values: map[string]string{modelChainJobDatabaseEnv: "db/other", modelChainJobUserEnv: valid[modelChainJobUserEnv], modelChainJobPasswordEnv: valid[modelChainJobPasswordEnv], modelChainJobMarkerEnv: valid[modelChainJobMarkerEnv]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := modelChainJobConfigFromValues(tc.values)
			require.Error(t, err)
		})
	}
}

func TestModelChainJobPoolConfigUsesOnlyFixedLoopbackTCP(t *testing.T) {
	config := modelChainJobConfig{database: "model_chain_job", user: "model_chain_user", password: "secret", marker: "random-marker"}
	poolConfig, err := modelChainJobPoolConfig(config, nil)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", poolConfig.ConnConfig.Host)
	require.Equal(t, uint16(5432), poolConfig.ConnConfig.Port)
	require.Equal(t, config.database, poolConfig.ConnConfig.Database)
	require.Equal(t, config.user, poolConfig.ConnConfig.User)
	require.True(t, poolConfig.ConnConfig.Password == config.password)
	require.Nil(t, poolConfig.ConnConfig.TLSConfig)
	require.Empty(t, poolConfig.ConnConfig.Fallbacks)
	require.Equal(t, modelChainJobConnectTimeout, poolConfig.ConnConfig.ConnectTimeout)
	require.Equal(t, int32(2), poolConfig.MaxConns)
	require.Equal(t, int32(0), poolConfig.MinConns)
	require.Equal(t, modelChainJobStatementTimeout, poolConfig.ConnConfig.RuntimeParams["statement_timeout"])
	require.Equal(t, modelChainJobLockTimeout, poolConfig.ConnConfig.RuntimeParams["lock_timeout"])
}

func TestModelChainJobPoolConfigRejectsAmbientPostgresRouting(t *testing.T) {
	config := modelChainJobConfig{database: "model_chain_job", user: "model_chain_user", password: "secret", marker: "random-marker"}
	for _, ambient := range []string{
		"PGHOST=attacker.invalid",
		"PGOPTIONS=-c statement_timeout=0",
		"PGSERVICE=attacker",
		"PGSERVICEFILE=/tmp/attacker-service.conf",
	} {
		_, err := modelChainJobPoolConfig(config, []string{ambient})
		require.Error(t, err)
	}
}

func TestModelChainJobPoolConfigRejectsMissingOrWrongIdentity(t *testing.T) {
	expected := modelChainJobIdentity{database: "model_chain_job", user: "model_chain_user", marker: "random-marker"}
	valid := modelChainJobIdentity{
		database: expected.database, user: expected.user, sessionUser: expected.user,
		serverVersionNum: 160004, marker: expected.marker, serverAddress: "127.0.0.1",
	}
	for _, tc := range []struct {
		name   string
		actual modelChainJobIdentity
	}{
		{name: "valid identity", actual: valid},
		{name: "missing identity", actual: modelChainJobIdentity{}},
		{name: "wrong database", actual: func() modelChainJobIdentity { v := valid; v.database = "other"; return v }()},
		{name: "wrong login", actual: func() modelChainJobIdentity { v := valid; v.sessionUser = "other"; return v }()},
		{name: "wrong marker", actual: func() modelChainJobIdentity { v := valid; v.marker = "other"; return v }()},
		{name: "wrong server version", actual: func() modelChainJobIdentity { v := valid; v.serverVersionNum = 150000; return v }()},
		{name: "non-loopback server", actual: func() modelChainJobIdentity { v := valid; v.serverAddress = "10.0.0.2"; return v }()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateModelChainJobIdentity(expected, tc.actual)
			if tc.name == "valid identity" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
		})
	}
}
