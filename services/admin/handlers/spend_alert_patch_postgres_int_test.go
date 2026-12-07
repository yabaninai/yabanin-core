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
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/adminauth"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/migrate"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

func spendAlertFixtureDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	owner, baseDSN := spendAlertFixtureOwner(t)
	random := make([]byte, 16)
	_, err := rand.Read(random)
	require.NoError(t, err)
	name := "spend_alert_" + hex.EncodeToString(random)
	identifier := pgx.Identifier{name}.Sanitize()
	ctx := context.Background()
	_, err = owner.Exec(ctx, "CREATE DATABASE "+identifier)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, cleanupErr := owner.Exec(cleanupCtx, "DROP DATABASE "+identifier)
		if cleanupErr != nil {
			t.Errorf("drop fixture database %s: %v", name, cleanupErr)
		}
	})
	dsn, err := url.Parse(baseDSN)
	require.NoError(t, err)
	require.True(t, dsn.Host != "" || dsn.Query().Get("host") != "", "fixture DSN must identify its database endpoint")
	dsn.Path = "/" + name
	pool, err := pgxpool.New(ctx, dsn.String())
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var actual string
	require.NoError(t, pool.QueryRow(ctx, "SELECT current_database()").Scan(&actual))
	require.Equal(t, name, actual)
	_, err = migrate.Run(ctx, dsn.String(), "sg")
	require.NoError(t, err)
	return pool
}

// spendAlertFixtureOwner uses the ordinary per-binary Docker stand unless the
// operator explicitly supplies the three isolated sibling-stand settings.
// This fixture intentionally never consults ambient application DSNs.
func spendAlertFixtureOwner(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	socket, socketSet := os.LookupEnv("YABANIN_SPEND_ALERT_TEST_SOCKET")
	user, userSet := os.LookupEnv("YABANIN_SPEND_ALERT_TEST_USER")
	password, passwordSet := os.LookupEnv("YABANIN_SPEND_ALERT_TEST_PASSWORD")
	if !socketSet && !userSet && !passwordSet {
		owner := testdb.Postgres(t)
		return owner, owner.Config().ConnString()
	}
	if !socketSet || !userSet || !passwordSet {
		t.Fatalf("isolated spend-alert stand requires SOCKET, USER, and PASSWORD together")
	}
	// Construct only from the explicit Unix socket endpoint and credentials;
	// no PG* variables or YABANIN_PG_URI can influence this connection.
	baseDSN, err := isolatedSpendAlertDSN(socket, user, password)
	require.NoError(t, err)
	pool, err := pgxpool.New(context.Background(), baseDSN)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	var currentUser, sessionUser string
	var serverAddr *string
	require.NoError(t, pool.QueryRow(context.Background(),
		"SELECT current_user, session_user, inet_server_addr()::text").Scan(&currentUser, &sessionUser, &serverAddr))
	require.Equal(t, user, currentUser)
	require.Equal(t, user, sessionUser)
	require.Nil(t, serverAddr, "isolated stand must use its Unix socket, never TCP")
	return pool, baseDSN
}

func isolatedSpendAlertDSN(socket, user, password string) (string, error) {
	jobDir := filepath.Dir(socket)
	if !filepath.IsAbs(socket) || filepath.Clean(socket) != socket ||
		filepath.Base(socket) != "socket" || !strings.HasPrefix(filepath.Base(jobDir), "yabanin-spend-alert-") ||
		filepath.Dir(jobDir) != os.TempDir() || user == "" || password == "" {
		return "", errors.New("invalid isolated spend-alert stand configuration")
	}
	return (&url.URL{Scheme: "postgres", User: url.UserPassword(user, password),
		Path: "/postgres", RawQuery: url.Values{
			"host": []string{socket}, "port": []string{"5432"}, "sslmode": []string{"disable"},
		}.Encode()}).String(), nil
}

func TestIsolatedSpendAlertDSNRequiresAbsoluteSocketAndIdentity(t *testing.T) {
	for _, input := range [][3]string{
		{"", "job_user", "secret"},
		{"relative/socket", "job_user", "secret"},
		{"/tmp/../var/run/postgresql", "job_user", "secret"},
		{"/var/run/postgresql", "job_user", "secret"},
		{"/var/run/postgresql", "", "secret"},
		{"/tmp/yabanin-spend-alert-job/socket", "", "secret"},
		{"/tmp/yabanin-spend-alert-job/socket", "job_user", ""},
	} {
		_, err := isolatedSpendAlertDSN(input[0], input[1], input[2])
		require.Error(t, err)
	}
	dsn, err := isolatedSpendAlertDSN("/tmp/yabanin-spend-alert-job/socket", "job_user", "secret")
	require.NoError(t, err)
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	require.Equal(t, "postgres", parsed.Scheme)
	require.Equal(t, "job_user", parsed.User.Username())
	require.Equal(t, "/postgres", parsed.Path)
	query := parsed.Query()
	require.Equal(t, "/tmp/yabanin-spend-alert-job/socket", query.Get("host"))
	require.Equal(t, "5432", query.Get("port"))
	require.Equal(t, "disable", query.Get("sslmode"))
	require.Empty(t, parsed.Host, "the connection must not carry a TCP hostname")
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
		req.AddCookie(&http.Cookie{Name: "yabanin_csrf_token", Value: csrf})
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
