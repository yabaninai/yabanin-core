package handlers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	owner := testdb.Postgres(t)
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
	dsn, err := url.Parse(owner.Config().ConnString())
	require.NoError(t, err)
	require.NotEmpty(t, dsn.Host)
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
	code, body := request(org.ID, `{"threshold_usd":1.005,"webhook_url":"https://fixture.invalid/updated"}`)
	require.Equal(t, http.StatusOK, code, body)
	threshold, webhook, version := readPersisted()
	require.NotEqual(t, initialVersion, version, "successful PATCH must change the row version")
	require.Equal(t, "1.01", *threshold, "the independent PostgreSQL read must observe the half-cent rounded amount")
	require.Equal(t, "https://fixture.invalid/updated", *webhook)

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
}
