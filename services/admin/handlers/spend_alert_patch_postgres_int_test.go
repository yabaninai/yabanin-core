package handlers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/adminauth"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/migrate"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

func spendAlertFixtureDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	owner, baseDSN, marker := spendAlertFixtureOwner(t)
	random := make([]byte, 16)
	_, err := rand.Read(random)
	require.NoError(t, err)
	name := "spend_alert_" + hex.EncodeToString(random)
	identifier := pgx.Identifier{name}.Sanitize()
	ctx := context.Background()
	_, err = owner.Exec(ctx, "CREATE DATABASE "+identifier)
	if err != nil {
		t.Fatal("fixture database create failed")
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, cleanupErr := owner.Exec(cleanupCtx, "DROP DATABASE "+identifier)
		if cleanupErr != nil {
			t.Error("fixture database drop failed")
		}
	})
	dsn, err := url.Parse(baseDSN)
	if err != nil {
		t.Fatal("fixture database connection setup failed")
	}
	if dsn.Host == "" && dsn.Query().Get("host") == "" {
		t.Fatal("fixture database endpoint setup failed")
	}
	dsn.Path = "/" + name
	fixtureDSN := dsn.String()
	pool, err := pgxpool.New(ctx, fixtureDSN)
	if err != nil {
		t.Fatal("fixture database connect failed")
	}
	t.Cleanup(pool.Close)
	verifySpendAlertFixtureDatabase(t, pool, ctx, name, marker)
	_, err = migrate.Run(ctx, fixtureDSN, "sg")
	if err != nil {
		t.Fatal("fixture database migration failed")
	}
	return pool
}

// spendAlertFixtureOwner uses the ordinary per-binary Docker stand unless the
// operator explicitly supplies the isolated stand credentials and marker.
// This fixture intentionally never consults ambient application DSNs.
func spendAlertFixtureOwner(t *testing.T) (*pgxpool.Pool, string, string) {
	t.Helper()
	user, userSet := os.LookupEnv("YABANIN_SPEND_ALERT_TEST_USER")
	password, passwordSet := os.LookupEnv("YABANIN_SPEND_ALERT_TEST_PASSWORD")
	marker, markerSet := os.LookupEnv("YABANIN_SPEND_ALERT_TEST_MARKER")
	if !userSet && !passwordSet && !markerSet {
		owner := testdb.Postgres(t)
		return owner, owner.Config().ConnString(), ""
	}
	return spendAlertIsolatedOwner(t, user, userSet, password, passwordSet, marker, markerSet)
}

func verifySpendAlertFixtureDatabase(t *testing.T, pool *pgxpool.Pool, ctx context.Context, name, marker string) {
	t.Helper()
	if err := pool.Ping(ctx); err != nil {
		t.Fatal("fixture database connect failed")
	}
	var actual string
	if err := pool.QueryRow(ctx, "SELECT current_database()").Scan(&actual); err != nil {
		t.Fatal("fixture database identity query failed")
	}
	if actual != name {
		t.Fatal("fixture database identity verification failed")
	}
	if marker != "" {
		var actualMarker string
		if err := pool.QueryRow(ctx, "SELECT current_setting('yabanin.fixture_marker', true)").Scan(&actualMarker); err != nil {
			t.Fatal("fixture database marker query failed")
		}
		if actualMarker != marker {
			t.Fatal("fixture database marker verification failed")
		}
	}
}

func spendAlertIsolatedOwner(t *testing.T, user string, userSet bool, password string, passwordSet bool, marker string, markerSet bool) (*pgxpool.Pool, string, string) {
	t.Helper()
	baseDSN := preflightSpendAlertIsolatedOwner(t, user, userSet, password, passwordSet, marker, markerSet)
	pool := connectSpendAlertIsolatedOwner(t, user, password, marker, baseDSN)
	return pool, baseDSN, marker
}

func preflightSpendAlertIsolatedOwner(t *testing.T, user string, userSet bool, password string, passwordSet bool, marker string, markerSet bool) string {
	t.Helper()
	if inheritedPostgresConfiguration() {
		t.Fatal("isolated PostgreSQL stand refuses inherited PG* or service configuration")
	}
	if !userSet || !passwordSet || !markerSet || user == "" || password == "" || marker == "" {
		t.Fatal("isolated spend-alert stand requires USER, PASSWORD, and MARKER")
	}
	// The endpoint is deliberately fixed; ambient PG*, service-file, passfile,
	// and application DSN settings cannot select a different server.
	baseDSN := isolatedSpendAlertDSN(user, password, "postgres", marker)
	wrongPasswordDSN := isolatedSpendAlertDSN(user, password+"-wrong", "postgres", marker)
	wrongPasswordConn, wrongPasswordErr := pgx.Connect(context.Background(), wrongPasswordDSN)
	if wrongPasswordErr == nil {
		_ = wrongPasswordConn.Close(context.Background())
		t.Fatal("isolated PostgreSQL stand accepted an incorrect password")
	}
	if !isPostgresInvalidPassword(wrongPasswordErr) {
		t.Fatal("isolated PostgreSQL wrong-password preflight failed for an unexpected reason")
	}
	return baseDSN
}

func connectSpendAlertIsolatedOwner(t *testing.T, user, password, marker, baseDSN string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), baseDSN)
	if err != nil {
		t.Fatal("isolated PostgreSQL stand connect failed")
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(context.Background()); err != nil {
		t.Fatal("isolated PostgreSQL stand connect failed")
	}
	var currentUser, sessionUser, actualMarker string
	var serverAddr string
	var scramVerifier bool
	if err := pool.QueryRow(context.Background(),
		"SELECT current_user, session_user, host(inet_server_addr()), current_setting('yabanin.fixture_marker', true), (SELECT rolpassword LIKE 'SCRAM-SHA-256$%' FROM pg_authid WHERE rolname = current_user)").Scan(&currentUser, &sessionUser, &serverAddr, &actualMarker, &scramVerifier); err != nil {
		t.Fatal("isolated PostgreSQL stand identity query failed")
	}
	if currentUser != user || sessionUser != user || serverAddr != "127.0.0.1" || actualMarker != marker || !scramVerifier {
		t.Fatal("isolated PostgreSQL stand identity verification failed")
	}
	return pool
}

func inheritedPostgresConfiguration() bool {
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(name, "PG") {
			return true
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return true
	}
	_, err = os.Stat(filepath.Join(home, ".pg_service.conf"))
	return err == nil || !os.IsNotExist(err)
}

func isPostgresInvalidPassword(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "28P01"
}

func isolatedSpendAlertDSN(user, password, database, marker string) string {
	return (&url.URL{Scheme: "postgres", User: url.UserPassword(user, password),
		Host: "127.0.0.1:5432", Path: "/" + database, RawQuery: url.Values{
			"sslmode": []string{"disable"}, "application_name": []string{"spend-alert-fixture-" + marker},
		}.Encode()}).String()
}

func TestIsolatedSpendAlertDSNUsesFixedTCPEndpoint(t *testing.T) {
	dsn := isolatedSpendAlertDSN("job_user", "secret", "postgres", "job-marker")
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	require.Equal(t, "postgres", parsed.Scheme)
	require.Equal(t, "job_user", parsed.User.Username())
	require.Equal(t, "/postgres", parsed.Path)
	require.Equal(t, "127.0.0.1:5432", parsed.Host)
	require.Equal(t, "disable", parsed.Query().Get("sslmode"))
	require.Equal(t, "spend-alert-fixture-job-marker", parsed.Query().Get("application_name"))
}

func TestIsPostgresInvalidPassword(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "invalid password", err: fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "28P01"}), want: true},
		{name: "other postgres error", err: &pgconn.PgError{Code: "28P02"}},
		{name: "non-postgres error", err: fmt.Errorf("connection refused")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, isPostgresInvalidPassword(tt.err))
		})
	}
}

func TestSpendAlertPatchMountedPostgresAcceptance(t *testing.T) {
	pool := spendAlertFixtureDB(t)
	store := adminstore.New(pool, slog.New(slog.DiscardHandler), nil)
	ctx := context.Background()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	org, err := store.CreateOrganization(ctx, "spend alert acceptance "+suffix, "sa-accept-"+suffix)
	require.NoError(t, err)
	user, err := store.CreateAdminUser(ctx, "sa-accept-"+suffix+"@example.test", "Spend alert acceptance", "", true)
	require.NoError(t, err)

	sessionKey := make([]byte, 32)
	_, err = rand.Read(sessionKey)
	require.NoError(t, err)
	sessionSecret := hex.EncodeToString(sessionKey)
	session, err := adminauth.CreateAdminSessionCookie(adminauth.AdminSession{
		UserID: user.ID, Email: user.Email, IsRoot: true, SessionID: "spend-alert-" + suffix,
		ExpiresAt: time.Now().Add(time.Hour),
	}, sessionSecret)
	require.NoError(t, err)
	const csrf = "spend-alert-integration-csrf"

	h := New(store, sessionSecret, "localhost", nil)
	t.Cleanup(h.Stop)
	srv := httptest.NewServer(h.SetupRouter())
	t.Cleanup(srv.Close)

	_, err = pool.Exec(ctx, `UPDATE organizations SET spend_alert_threshold_usd = 7.77, spend_alert_webhook_url = $2 WHERE id = $1`, org.ID, "https://fixture.invalid/original")
	require.NoError(t, err)

	request := func(orgID, body string) (int, string) {
		t.Helper()
		req, requestErr := http.NewRequestWithContext(t.Context(), http.MethodPatch,
			srv.URL+"/api/organizations/"+orgID+"/spend-alert", strings.NewReader(body))
		require.NoError(t, requestErr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Audit-Reason", "operator maintenance")
		req.Header.Set("X-CSRF-Token", csrf)
		req.AddCookie(session)
		// Copy the cookie's name and value into the outgoing Cookie header.
		req.Header.Add("Cookie", "yabanin_csrf_token="+csrf)
		response, requestErr := http.DefaultClient.Do(req)
		if response != nil && response.Body != nil {
			defer func() {
				if closeErr := response.Body.Close(); closeErr != nil {
					t.Errorf("close spend alert response body: %v", closeErr)
				}
			}()
		}
		require.NoError(t, requestErr)
		require.NotNil(t, response)
		require.NotNil(t, response.Body)
		responseBody, requestErr := io.ReadAll(response.Body)
		require.NoError(t, requestErr)
		return response.StatusCode, string(responseBody)
	}
	readPersisted := func() (*string, *string, string) {
		t.Helper()
		var threshold, webhook *string
		var version string
		err := pool.QueryRow(ctx, `SELECT spend_alert_threshold_usd::text, spend_alert_webhook_url, xmin::text FROM organizations WHERE id = $1`, org.ID).Scan(&threshold, &webhook, &version)
		require.NoError(t, err)
		return threshold, webhook, version
	}

	_, _, initialVersion := readPersisted()
	var lastSeq int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(MAX(seq),0) FROM admin_audit_logs`).Scan(&lastSeq))
	code, body := request(org.ID, `{"threshold_usd":1.005,"webhook_url":"https://fixture.invalid/updated"}`)
	require.Equal(t, http.StatusOK, code, body)
	threshold, webhook, version := readPersisted()
	require.NotEqual(t, initialVersion, version, "successful PATCH must change the row version")
	require.Equal(t, "1.01", *threshold, "the independent PostgreSQL read must observe the half-cent rounded amount")
	require.Equal(t, "https://fixture.invalid/updated", *webhook)
	rows, err := pool.Query(ctx, `SELECT action, resource, details, admin_id, reason, before_snapshot, after_snapshot FROM admin_audit_logs WHERE seq > $1 ORDER BY seq`, lastSeq)
	require.NoError(t, err)
	defer rows.Close()
	var entries int
	for rows.Next() {
		var action, resource, details, actor, reason, before, after string
		require.NoError(t, rows.Scan(&action, &resource, &details, &actor, &reason, &before, &after))
		entries++
		require.Equal(t, "update", action)
		require.Equal(t, "org_spend_alert_settings", resource)
		require.Equal(t, user.ID, actor)
		require.Equal(t, "operator maintenance", reason)
		require.Contains(t, details, "webhook_changed=true")
		require.JSONEq(t, `{"threshold_usd":7.77,"webhook_set":true}`, before)
		require.NotContains(t, details+reason+before+after+body, "fixture.invalid")
		require.NotContains(t, details+reason+before+after+body, "sha256:")
		require.NotContains(t, details+reason+before+after+body, "fingerprint")
		require.JSONEq(t, `{"threshold_usd":1.01,"webhook_set":true}`, after)
	}
	require.NoError(t, rows.Err())
	rows.Close()
	require.Equal(t, 1, entries, "all route journal entries, not just the feature resource")

	_, err = pool.Exec(ctx, `ALTER TABLE admin_audit_logs ADD CONSTRAINT spend_alert_test_refuse CHECK (resource <> 'org_spend_alert_settings') NOT VALID`)
	require.NoError(t, err)
	code, body = request(org.ID, `{"threshold_usd":4,"webhook_url":null}`)
	require.Equal(t, http.StatusInternalServerError, code, body)
	failedThreshold, failedWebhook, failedVersion := readPersisted()
	require.Equal(t, threshold, failedThreshold)
	require.Equal(t, webhook, failedWebhook)
	require.Equal(t, version, failedVersion)
	var countAfterFailure int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM admin_audit_logs WHERE seq > $1`, lastSeq).Scan(&countAfterFailure))
	require.Equal(t, 1, countAfterFailure, "failed journal append must not add another event")
	_, err = pool.Exec(ctx, `ALTER TABLE admin_audit_logs DROP CONSTRAINT spend_alert_test_refuse`)
	require.NoError(t, err)

	for _, invalidBody := range []string{
		`{"webhook_url":null}`,
		`{"threshold_usd":2.00}`,
		`{"threshold_usd":10000000000.00,"webhook_url":null}`,
	} {
		code, body = request(org.ID, invalidBody)
		require.Equal(t, http.StatusBadRequest, code, body)
		unchangedThreshold, unchangedWebhook, unchangedVersion := readPersisted()
		require.Equal(t, threshold, unchangedThreshold, "rejected PATCH must not alter the persisted threshold")
		require.Equal(t, webhook, unchangedWebhook, "rejected PATCH must not alter the persisted webhook")
		require.Equal(t, version, unchangedVersion, "rejected PATCH must not update the row")
	}

	code, body = request(org.ID, `{"threshold_usd":null,"webhook_url":"https://fixture.invalid/updated"}`)
	require.Equal(t, http.StatusOK, code, body)
	threshold, webhook, _ = readPersisted()
	require.Nil(t, threshold, "explicit null must clear the persisted threshold")
	require.Equal(t, "https://fixture.invalid/updated", *webhook)

	code, body = request(org.ID, `{"threshold_usd":3.25,"webhook_url":null}`)
	require.Equal(t, http.StatusOK, code, body)
	threshold, webhook, _ = readPersisted()
	require.Equal(t, "3.25", *threshold)
	require.Nil(t, webhook, "explicit null must clear the persisted webhook")

	missingOrg := "00000000-0000-4000-8000-000000000000"
	var missingRows int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM organizations WHERE id = $1`, missingOrg).Scan(&missingRows))
	require.Zero(t, missingRows, "missing-organization fixture must be absent before PATCH")
	code, body = request(missingOrg, `{"threshold_usd":3.25,"webhook_url":null}`)
	require.Equal(t, http.StatusNotFound, code, body)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM organizations WHERE id = $1`, missingOrg).Scan(&missingRows))
	require.Zero(t, missingRows, "a missing organization must remain absent after the rejected PATCH")

	cases := []struct {
		name, body, before, after, changed string
	}{
		{"setup", `{"threshold_usd":3.25,"webhook_url":"https://fixture.invalid/one"}`, "false", "true", "true"},
		{"same", `{"threshold_usd":3.25,"webhook_url":"https://fixture.invalid/one"}`, "true", "true", "false"},
		{"replacement", `{"threshold_usd":3.25,"webhook_url":"https://fixture.invalid/other"}`, "true", "true", "true"},
		{"clear", `{"threshold_usd":3.25,"webhook_url":null}`, "true", "false", "true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var previous int64
			require.NoError(t, pool.QueryRow(ctx, `SELECT COALESCE(MAX(seq),0) FROM admin_audit_logs`).Scan(&previous))
			status, response := request(org.ID, tc.body)
			require.Equal(t, http.StatusOK, status, response)
			var count int
			require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM admin_audit_logs WHERE seq > $1`, previous).Scan(&count))
			require.Equal(t, 1, count)
			var details, before, after string
			require.NoError(t, pool.QueryRow(ctx, `SELECT details, before_snapshot, after_snapshot FROM admin_audit_logs WHERE seq > $1`, previous).Scan(&details, &before, &after))
			require.Equal(t, "org="+org.ID+" webhook_changed="+tc.changed, details)
			require.JSONEq(t, `{"threshold_usd":3.25,"webhook_set":`+tc.before+`}`, before)
			require.JSONEq(t, `{"threshold_usd":3.25,"webhook_set":`+tc.after+`}`, after)
			require.NotContains(t, details+before+after+response, "fixture.invalid")
			require.NotContains(t, details+before+after+response, "sha256:")
			require.NotContains(t, details+before+after+response, "fingerprint")
		})
	}
}
