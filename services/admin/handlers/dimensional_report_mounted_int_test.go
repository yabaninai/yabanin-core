//go:build integration

package handlers

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/reireirei/yabanin/pkg/regionrouter"
	"github.com/reireirei/yabanin/pkg/testdb"
)

func TestMountedDimensionalReportPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires PostgreSQL")
	}
	ctx := t.Context()
	owner, app := testdb.Postgres(t), testdb.PostgresApp(t, "eu")
	var role string
	var rls bool
	require.NoError(t, app.QueryRow(ctx, `SELECT current_user, row_security_active('dimensional_components')`).Scan(&role, &rls))
	require.Equal(t, regionrouter.AppRole, role)
	require.True(t, rls)
	seed := adminstore.New(owner, slog.New(slog.DiscardHandler), nil)
	org, reader := dimensionalMountedIdentity(t, seed)
	h, _ := dbRBACRouter(t, app)
	router := h.SetupRouter()
	cookie := sweepSessionCookie(t, "test-session-key", reader)
	window := seedMountedDimensionalReport(t, seed, org)
	schema := reportOpenAPISchema(t)
	for i, want := range []string{"0.300000000000000001", "0.02"} {
		window.Set("page", strconv.Itoa(i+1))
		w := mountedDimensionalReportGet(t, router, cookie, window, http.StatusOK)
		var body any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		require.NoError(t, schema.Validate(body))
		assertMountedDimensionalReport(t, w, want)
	}
	require.NoError(t, seed.DeleteOrgMembership(ctx, reader, org))
	w := mountedDimensionalReportGet(t, router, cookie, window, http.StatusNotFound)
	require.JSONEq(t, `{"error":"not found"}`, w.Body.String())
}

func dimensionalMountedIdentity(t *testing.T, seed *adminstore.Store) (string, string) {
	t.Helper()
	ctx := t.Context()
	run := uuid.NewString()
	org, err := seed.CreateOrganization(ctx, "Dimensional report", "report-"+run)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, seed.DeleteOrganization(context.WithoutCancel(ctx), org.ID)) })
	reader, err := seed.CreateAdminUser(ctx, "report-"+run+"@sweep.test", "Report reader", "fixture-hash", false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, seed.DeleteAdminUser(context.WithoutCancel(ctx), reader.ID)) })
	_, err = seed.CreateOrgMembership(ctx, adminstore.OrgMembership{UserID: reader.ID, OrgID: org.ID, Role: adminstore.RoleReader})
	require.NoError(t, err)
	return org.ID, reader.ID
}

func seedMountedDimensionalReport(t *testing.T, seed *adminstore.Store, org string) url.Values {
	t.Helper()
	from := time.Date(2026, 12, 21, 0, 0, 0, 1, time.UTC)
	for _, fixture := range []struct {
		key, quantity, source string
		boundary              dimensions.Boundary
	}{
		{"node", "0.300000000000000001", "pool", dimensions.BoundaryMeasurement},
		{"req-a", "0.1", "pool", dimensions.BoundaryAllocation},
		{"req-b", "0.2", "pool", dimensions.BoundaryAllocation},
		{"unrelated", "0.02", "direct", dimensions.BoundaryMeasurement},
	} {
		q, err := dimensions.ParseDecimal(fixture.quantity)
		require.NoError(t, err)
		c := dimensions.Component{TenantID: "logical-tenant", EventID: fixture.key, ComponentID: fixture.key, RequestID: fixture.key,
			Meter: "energy.grid", Unit: "Wh", Quantity: &q, SourceKind: "test", SourceRef: fixture.source,
			Method: "direct", FactorVersion: "fixture-v1", EventTime: from, EffectiveTime: from, Boundary: fixture.boundary,
			Precision: dimensions.PrecisionExact, Lifecycle: dimensions.LifecycleFinal}
		require.NoError(t, seed.StoreDimensionalComponents(t.Context(), org, []dimensions.Component{c}))
	}
	return url.Values{"org_id": {org}, "tenant_id": {"logical-tenant"}, "meter": {"energy.grid"}, "unit": {"Wh"},
		"slice": {"request"}, "pool": {"pool"}, "page_size": {"1"}, "from": {from.Format(time.RFC3339Nano)},
		"to": {from.Add(time.Hour).Format(time.RFC3339Nano)}}
}

func mountedDimensionalReportGet(t *testing.T, router http.Handler, cookie *http.Cookie, query url.Values, status int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/admin/dimensions/report?"+query.Encode(), nil)
	req.Host = "dbint.test"
	req.AddCookie(cookie)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, status, w.Code, w.Body.String())
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	return w
}

func assertMountedDimensionalReport(t *testing.T, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	var got adminstore.DimensionalReport
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Equal(t, 2, got.TotalGroups)
	require.Len(t, got.Groups, 1)
	require.Equal(t, want, got.Groups[0].Quantity.String())
	require.NotNil(t, got.Allocation)
	require.Equal(t, "0.300000000000000001", got.Allocation.Total.Quantity.String())
	require.Len(t, got.Allocation.Shares, 2)
	require.Equal(t, "0.1", got.Allocation.Shares[0].Quantity.String())
	require.Equal(t, "0.2", got.Allocation.Shares[1].Quantity.String())
	require.Equal(t, "0.000000000000000001", got.Allocation.Unallocated.Quantity.String())
}

func TestMountedDimensionalReportOverflowPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires PostgreSQL")
	}
	owner, app := testdb.Postgres(t), testdb.PostgresApp(t, "eu")
	seed := adminstore.New(owner, slog.New(slog.DiscardHandler), nil)
	org, reader := dimensionalMountedIdentity(t, seed)
	h, _ := dbRBACRouter(t, app)
	router := h.SetupRouter()
	cookie := sweepSessionCookie(t, "test-session-key", reader)
	query := seedMountedDimensionalReport(t, seed, org)
	_, err := owner.Exec(t.Context(), `UPDATE dimensional_components SET quantity_text = '99999999999999999999999999999999999999'
	 WHERE org_id = $1::uuid AND request_id = 'unrelated'`, org)
	require.NoError(t, err)
	_, err = owner.Exec(t.Context(), `INSERT INTO dimensional_components
	 (org_id, tenant_id, event_id, component_id, request_id, meter, unit, quantity_text, source_kind, source_ref, method,
	 event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos, boundary, precision_kind, lifecycle)
	 SELECT org_id, tenant_id, 'overflow', 'overflow', request_id, meter, unit, '1', source_kind, source_ref, method,
	 event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos, boundary, precision_kind, lifecycle
	 FROM dimensional_components WHERE org_id = $1::uuid AND request_id = 'unrelated'`, org)
	require.NoError(t, err)
	for _, page := range []string{"1", "2"} {
		query.Set("page", page)
		w := mountedDimensionalReportGet(t, router, cookie, query, http.StatusUnprocessableEntity)
		require.JSONEq(t, `{"error":"dimensional report cannot reconcile selected observations: report amount exceeds the decimal precision limit"}`, w.Body.String())
	}
}
