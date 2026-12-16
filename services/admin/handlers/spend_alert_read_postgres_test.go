package handlers

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminauth"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

func TestSpendAlertReadBackUnavailableSpend(t *testing.T) {
	pool := spendAlertFixtureDB(t)
	ctx := t.Context()
	store := adminstore.New(pool, slog.New(slog.DiscardHandler), nil)
	const orgID = "a1234567-1234-4000-8000-0123456789ab"
	_, err := pool.Exec(ctx, `INSERT INTO organizations (id, name, slug, spend_alert_threshold_usd)
		VALUES ($1, 'Threshold read-back', 'threshold-read-back', 7.77)`, orgID)
	require.NoError(t, err)
	key := make([]byte, 32)
	_, err = rand.Read(key)
	require.NoError(t, err)
	secret := hex.EncodeToString(key)
	session := func(email string, root bool) *http.Cookie {
		t.Helper()
		user, err := store.CreateAdminUser(ctx, email, "Threshold operator", "", root)
		require.NoError(t, err)
		cookie, err := adminauth.CreateAdminSessionCookie(adminauth.AdminSession{
			UserID: user.ID, Email: user.Email, IsRoot: user.IsRoot, SessionID: user.ID,
			ExpiresAt: time.Now().Add(time.Hour),
		}, secret)
		require.NoError(t, err)
		return cookie
	}
	operator := session("threshold@example.test", true)
	member := session("member@example.test", false)
	h := New(store, secret, "localhost", nil)
	t.Cleanup(h.Stop)
	router := h.SetupRouter()
	read := func(cookie *http.Cookie, id string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/organizations/"+id+"/spend-alert", nil)
		req.AddCookie(cookie)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	const zero = `{"threshold_usd":7.77,"webhook_url":null,"last_alert_at":null,"spend_today":0}`
	denied := read(member, orgID)
	require.Equal(t, http.StatusForbidden, denied.Code)
	require.Equal(t, "forbidden\n", denied.Body.String())
	before := read(operator, orgID)
	require.Equal(t, http.StatusOK, before.Code)
	require.JSONEq(t, zero, before.Body.String())
	t.Run("not-found", func(t *testing.T) {
		for _, id := range []string{"00000000-0000-4000-8000-000000000000", "invalid-org-id", "%00", "%FF"} {
			missing := read(operator, id)
			require.Equal(t, http.StatusNotFound, missing.Code)
			require.JSONEq(t, `{"error":"organization not found"}`, missing.Body.String())
		}
	})

	for _, fault := range []struct{ name, disable, restore string }{
		{"aggregate", `ALTER TABLE request_logs RENAME COLUMN cost_in_usd TO unavailable_cost`,
			`ALTER TABLE request_logs RENAME COLUMN unavailable_cost TO cost_in_usd`},
		{"settings", `ALTER TABLE organizations RENAME COLUMN spend_alert_threshold_usd TO unavailable_threshold`,
			`ALTER TABLE organizations RENAME COLUMN unavailable_threshold TO spend_alert_threshold_usd`},
		{"invalid-threshold", `UPDATE organizations SET spend_alert_threshold_usd = 'NaN' WHERE slug = 'threshold-read-back'`,
			`UPDATE organizations SET spend_alert_threshold_usd = 7.77 WHERE slug = 'threshold-read-back'`},
		{"invalid-time", `UPDATE organizations SET last_alert_at = '10000-01-01 00:00:00+00' WHERE slug = 'threshold-read-back'`,
			`UPDATE organizations SET last_alert_at = NULL WHERE slug = 'threshold-read-back'`},
	} {
		t.Run(fault.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, fault.disable)
			require.NoError(t, err)
			failed := read(operator, orgID)
			_, err = pool.Exec(ctx, fault.restore)
			require.NoError(t, err)
			require.Equal(t, http.StatusInternalServerError, failed.Code)
			require.JSONEq(t, `{"error":"internal server error"}`, failed.Body.String())
			recovered := read(operator, orgID)
			require.Equal(t, http.StatusOK, recovered.Code)
			require.JSONEq(t, zero, recovered.Body.String())
		})
	}

	other, err := store.CreateOrganization(ctx, "Other organization", "other-org")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO request_logs
		(org_id, home_region, model_requested, model_used, status_code, duration_ms, cost_status, cost_in_usd, ab_group)
		VALUES ($1, 'sg', 'm', 'm', 200, 1, 'priced', 1.25, NULL),
		       ($1, 'sg', 'm', 'm', 200, 1, 'priced', 0.50, 'control'),
		       ($1, 'sg', 'm', 'm', 200, 1, 'priced', 5.00, 'shadow'),
		       ($2, 'sg', 'm', 'm', 200, 1, 'priced', 8.00, NULL)`, orgID, other.ID)
	require.NoError(t, err)
	// Keep the fixture and the read on the same UTC day, even at midnight.
	readToday := func(t *testing.T, id string) *httptest.ResponseRecorder {
		t.Helper()
		for range 2 {
			at := time.Now().UTC()
			_, err := pool.Exec(ctx, `UPDATE request_logs SET created_at = $1 WHERE org_id IN ($2, $3)`, at, orgID, other.ID)
			require.NoError(t, err)
			result := read(operator, id)
			if at.Format(time.DateOnly) == time.Now().UTC().Format(time.DateOnly) {
				return result
			}
		}
		t.Fatal("spend read crossed UTC midnight twice")
		return nil
	}
	const priced = `{"threshold_usd":7.77,"webhook_url":null,"last_alert_at":null,"spend_today":1.75}`
	t.Run("priced", func(t *testing.T) {
		for _, id := range []string{orgID, strings.ToUpper(orgID)} {
			result := readToday(t, id)
			require.Equal(t, http.StatusOK, result.Code)
			require.JSONEq(t, priced, result.Body.String())
		}
	})
	_, err = pool.Exec(ctx, `UPDATE request_logs SET cost_in_usd = 'NaN' WHERE org_id = $1 AND ab_group = 'control'`, orgID)
	require.NoError(t, err)
	invalid := readToday(t, orgID)
	require.Equal(t, http.StatusInternalServerError, invalid.Code)
	require.JSONEq(t, `{"error":"internal server error"}`, invalid.Body.String())
}
