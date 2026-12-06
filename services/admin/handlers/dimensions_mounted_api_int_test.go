//go:build integration

package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

func TestMountedDimensionalRegistryAndObservationAPI_RealStore(t *testing.T) {
	pool := testdb.Postgres(t)
	h, store := dbRBACRouter(t, pool)
	router := h.SetupRouter()
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	org, err := store.CreateOrganization(ctx, "CM registry "+run, "cm-registry-"+run)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(ctx, org.ID) })
	cookie := dbSweepIdentity(t, pool, store, run, org.ID, string(adminstore.RoleOperator))

	do := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		req.Host = "dbint.test"
		req.AddCookie(cookie)
		if method != http.MethodGet {
			const csrf = "cm-mounted-test-csrf"
			req.AddCookie(&http.Cookie{Name: "yabanin_csrf_token", Value: csrf, Secure: true})
			req.Header.Set("X-CSRF-Token", csrf)
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	base := "/api/admin/meters?org_id=" + org.ID
	register := `{"meter":"usage.cost","unit":"USD","description":"fixed integration fixture","source_kind":"gateway","source_ref":"cm-http-real-store","boundary":"measurement"}`
	w := do(http.MethodPost, base, register)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	w = do(http.MethodGet, base, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var meters struct {
		OrgID  string `json:"org_id"`
		Meters []struct {
			Meter       string `json:"meter"`
			Version     int    `json:"version"`
			Unit        string `json:"unit"`
			Description string `json:"description"`
			SourceKind  string `json:"source_kind"`
			SourceRef   string `json:"source_ref"`
			Boundary    string `json:"boundary"`
		} `json:"meters"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &meters))
	require.Equal(t, org.ID, meters.OrgID)
	require.Equal(t, []struct {
		Meter       string `json:"meter"`
		Version     int    `json:"version"`
		Unit        string `json:"unit"`
		Description string `json:"description"`
		SourceKind  string `json:"source_kind"`
		SourceRef   string `json:"source_ref"`
		Boundary    string `json:"boundary"`
	}{{"usage.cost", 1, "USD", "fixed integration fixture", "gateway", "cm-http-real-store", "measurement"}}, meters.Meters)

	// The SQL oracle is independent of the handler's response/store reader.
	var gotOrg, meter, unit, description, sourceKind, sourceRef, boundary string
	var version int
	require.NoError(t, pool.QueryRow(ctx, `SELECT org_id::text, meter, version, unit, description, source_kind, source_ref, boundary
		FROM dimensional_meters WHERE org_id=$1::uuid AND meter='usage.cost'`, org.ID).
		Scan(&gotOrg, &meter, &version, &unit, &description, &sourceKind, &sourceRef, &boundary))
	require.Equal(t, []any{org.ID, "usage.cost", 1, "USD", "fixed integration fixture", "gateway", "cm-http-real-store", "measurement"},
		[]any{gotOrg, meter, version, unit, description, sourceKind, sourceRef, boundary})

	const observation = `{"components":[{"component_id":"mounted-cost","event_id":"mounted-event","request_id":"mounted-request","meter":"usage.cost","unit":"USD","quantity":"0.02","source_kind":"gateway","source_ref":"cm-http-real-store","method":"provider-report","factor_version":"tariff-fixed-1","event_time":"2026-11-24T10:15:30.123456789Z","effective_time":"2026-11-24T10:15:30.123456789Z","boundary":"measurement","precision":"exact","lifecycle":"provisional"}]}`
	obsPath := "/api/admin/dimensions/observations?org_id=" + org.ID
	w = do(http.MethodPost, obsPath, observation)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `{"received":1,"stored":1,"deduplicated":0}`, w.Body.String())
	var rowCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM dimensional_components
		WHERE org_id=$1::uuid AND tenant_id=$2 AND event_id='mounted-event' AND component_id='mounted-cost'`, org.ID, org.ID).Scan(&rowCount))
	require.Equal(t, 1, rowCount, "accepted HTTP delivery must persist exactly the named row")
	var persistedUnit, persistedQuantity, persistedSource, persistedMethod, persistedFactor string
	require.NoError(t, pool.QueryRow(ctx, `SELECT unit, quantity_text, source_ref, method, factor_version
		FROM dimensional_components WHERE org_id=$1::uuid AND tenant_id=$2 AND event_id='mounted-event' AND component_id='mounted-cost'`, org.ID, org.ID).
		Scan(&persistedUnit, &persistedQuantity, &persistedSource, &persistedMethod, &persistedFactor))
	require.Equal(t, []string{"USD", "0.02", "cm-http-real-store", "provider-report", "tariff-fixed-1"},
		[]string{persistedUnit, persistedQuantity, persistedSource, persistedMethod, persistedFactor})

	readPath := "/api/admin/dimensions/components?org_id=" + org.ID + "&tenant_id=" + org.ID + "&request_id=mounted-request"
	w = do(http.MethodGet, readPath, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var result struct {
		OrgID      string `json:"org_id"`
		TenantID   string `json:"tenant_id"`
		Total      int    `json:"total"`
		Components []struct {
			EventID     string `json:"event_id"`
			ComponentID string `json:"component_id"`
			Quantity    string `json:"quantity"`
			Unit        string `json:"unit"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	require.Equal(t, org.ID, result.OrgID)
	require.Equal(t, org.ID, result.TenantID)
	require.Equal(t, 1, result.Total)
	require.Equal(t, []struct {
		EventID     string `json:"event_id"`
		ComponentID string `json:"component_id"`
		Quantity    string `json:"quantity"`
		Unit        string `json:"unit"`
	}{{"mounted-event", "mounted-cost", "0.02", "USD"}}, result.Components)

	// Refusing an unregistered meter must have no database effect.
	invalid := strings.Replace(observation, `"mounted-event"`, `"unregistered-event"`, 1)
	invalid = strings.Replace(invalid, `"usage.cost"`, `"unregistered.meter"`, 1)
	w = do(http.MethodPost, obsPath, invalid)
	require.Equal(t, http.StatusUnprocessableEntity, w.Code, w.Body.String())
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM dimensional_components
		WHERE org_id=$1::uuid AND tenant_id=$2 AND event_id='unregistered-event'`, org.ID, org.ID).Scan(&rowCount))
	require.Zero(t, rowCount, "rejected unregistered-meter delivery must persist nothing")
}
