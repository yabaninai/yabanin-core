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

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

type mountedDimensionalSQLRow struct {
	OrgID, TenantID, EventID, ComponentID, RequestID, TaskID string
	Meter, Unit, SourceKind, SourceRef, Method, Formula      string
	FactorVersion, EventUnix, EffectiveUnix                  string
	Boundary, AllocationBasis, Precision, Lifecycle          string
	CorrectsComponentID                                      string
	CorrectsEventID, CSVExternalID                           pgtype.Text
	Quantity, BoundsLower, BoundsUpper                       pgtype.Text
	EventNanos, EffectiveNanos                               int32
	CoverageMeters                                           []string
	CreatedAt                                                time.Time
}

func mountedDimensionalRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID string) []mountedDimensionalSQLRow {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT org_id::text, tenant_id, event_id, component_id, request_id, task_id,
		meter, unit, quantity_text, bounds_lower_text, bounds_upper_text, source_kind, source_ref, method,
		formula, factor_version, event_time_unix::text, event_time_nanos, effective_time_unix::text,
		effective_time_nanos, boundary, allocation_basis, precision_kind, lifecycle, corrects_component_id,
		corrects_event_id, csv_external_id,
		coverage_meters, created_at FROM dimensional_components WHERE org_id=$1::uuid
		ORDER BY tenant_id, event_id, component_id`, orgID)
	require.NoError(t, err)
	defer rows.Close()

	var result []mountedDimensionalSQLRow
	for rows.Next() {
		var row mountedDimensionalSQLRow
		err := rows.Scan(&row.OrgID, &row.TenantID, &row.EventID, &row.ComponentID, &row.RequestID, &row.TaskID,
			&row.Meter, &row.Unit, &row.Quantity, &row.BoundsLower, &row.BoundsUpper, &row.SourceKind, &row.SourceRef,
			&row.Method, &row.Formula, &row.FactorVersion, &row.EventUnix, &row.EventNanos, &row.EffectiveUnix,
			&row.EffectiveNanos, &row.Boundary, &row.AllocationBasis, &row.Precision, &row.Lifecycle,
			&row.CorrectsComponentID, &row.CorrectsEventID, &row.CSVExternalID, &row.CoverageMeters, &row.CreatedAt)
		require.NoError(t, err)
		result = append(result, row)
	}
	require.NoError(t, rows.Err())
	return result
}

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
	baseline := mountedDimensionalRows(t, ctx, pool, org.ID)
	require.Empty(t, baseline, "the run-specific organization must have no preexisting dimensional rows")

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
	acceptedRows := mountedDimensionalRows(t, ctx, pool, org.ID)
	require.Len(t, acceptedRows, 1, "all rows for the run-specific organization must contain only the accepted observation")
	accepted := acceptedRows[0]
	createdAt := accepted.CreatedAt
	require.NotZero(t, createdAt, "the persisted row must retain its database creation time")
	require.Equal(t, mountedDimensionalSQLRow{
		OrgID: org.ID, TenantID: org.ID, EventID: "mounted-event", ComponentID: "mounted-cost",
		RequestID: "mounted-request", Meter: "usage.cost", Unit: "USD",
		Quantity:   pgtype.Text{String: "0.02", Valid: true},
		SourceKind: "gateway", SourceRef: "cm-http-real-store", Method: "provider-report",
		FactorVersion: "tariff-fixed-1", EventUnix: "1795515330", EventNanos: 123456789,
		EffectiveUnix: "1795515330", EffectiveNanos: 123456789, Boundary: "measurement",
		Precision: "exact", Lifecycle: "provisional", CorrectsEventID: pgtype.Text{},
		CoverageMeters: []string{}, CreatedAt: createdAt,
	}, accepted, "the complete persisted component row must match the independent literal oracle")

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
	var refusal struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &refusal))
	require.Contains(t, refusal.Error, `meter "unregistered.meter" (unit "USD")`)
	require.Contains(t, refusal.Error, "not registered in this organization", "422 must identify the registry refusal cause")
	afterRefusal := mountedDimensionalRows(t, ctx, pool, org.ID)
	require.Equal(t, acceptedRows, afterRefusal,
		"the rejected delivery must leave the complete organization row set and every persisted field unchanged")
}

func TestMountedDimensionalComponentsCostPagination_RealStore(t *testing.T) {
	pool := testdb.Postgres(t)
	h, store := dbRBACRouter(t, pool)
	router := h.SetupRouter()
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	org, err := store.CreateOrganization(ctx, "CM pagination "+run, "cm-pagination-"+run)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(ctx, org.ID) })
	cookie := dbSweepIdentity(t, pool, store, run, org.ID, string(adminstore.RoleOperator))
	require.Empty(t, mountedDimensionalRows(t, ctx, pool, org.ID), "the run-specific organization is the independent SQL baseline")

	do := func(method, path string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(string(body)))
		req.Host = "dbint.test"
		req.AddCookie(cookie)
		if method != http.MethodGet {
			const csrf = "cm-pagination-test-csrf"
			req.AddCookie(&http.Cookie{Name: "yabanin_csrf_token", Value: csrf, Secure: true})
			req.Header.Set("X-CSRF-Token", csrf)
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	metersPath := "/api/admin/meters?org_id=" + org.ID
	w := do(http.MethodPost, metersPath, []byte(`{"meter":"usage.cost","unit":"USD","description":"pagination fixture","source_kind":"gateway","source_ref":"cm-pagination","boundary":"measurement"}`))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	type observation struct {
		ComponentID string `json:"component_id"`
		EventID     string `json:"event_id"`
		RequestID   string `json:"request_id"`
		TenantID    string `json:"tenant_id,omitempty"`
		Meter       string `json:"meter"`
		Unit        string `json:"unit"`
		Quantity    string `json:"quantity"`
		SourceKind  string `json:"source_kind"`
		SourceRef   string `json:"source_ref"`
		Method      string `json:"method"`
		Factor      string `json:"factor_version"`
		EventTime   string `json:"event_time"`
		Effective   string `json:"effective_time"`
		Boundary    string `json:"boundary"`
		Precision   string `json:"precision"`
		Lifecycle   string `json:"lifecycle"`
	}
	postObservations := func(tenantID string, items []observation) {
		t.Helper()
		payload, err := json.Marshal(struct {
			TenantID   string        `json:"tenant_id,omitempty"`
			Components []observation `json:"components"`
		}{TenantID: tenantID, Components: items})
		require.NoError(t, err)
		w := do(http.MethodPost, "/api/admin/dimensions/observations?org_id="+org.ID, payload)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	fixture := func(componentID, eventID, requestID, tenantID string) observation {
		return observation{
			ComponentID: componentID, EventID: eventID, RequestID: requestID, TenantID: tenantID,
			Meter: "usage.cost", Unit: "USD", Quantity: "0.01", SourceKind: "gateway",
			SourceRef: "cm-pagination", Method: "provider-report", Factor: "tariff-fixed-1",
			EventTime: "2026-11-24T10:15:30.123456789Z", Effective: "2026-11-24T10:15:30.123456789Z",
			Boundary: "measurement", Precision: "exact", Lifecycle: "provisional",
		}
	}
	const requestID = "pagination-request"
	pageRows := make([]observation, 51)
	for i := range pageRows {
		pageRows[i] = fixture(fmt.Sprintf("cost-%02d", i), fmt.Sprintf("event-%02d", 50-i), requestID, "")
	}
	postObservations("", pageRows)
	postObservations("", []observation{fixture("other-request-component", "other-request-event", "other-request", "")})
	otherTenant := "pagination-canary-" + run
	postObservations(otherTenant, []observation{fixture("other-tenant-component", "other-tenant-event", requestID, "")})

	sqlRows := mountedDimensionalRows(t, ctx, pool, org.ID)
	require.Len(t, sqlRows, 53, "the independent SQL oracle sees all 51 in-scope rows plus both disjoint canaries")
	wantSQL := make(map[string][2]string, len(sqlRows))
	for _, row := range sqlRows {
		wantSQL[row.ComponentID] = [2]string{row.TenantID, row.RequestID}
	}
	require.Len(t, wantSQL, 53, "the independent SQL baseline contains 53 distinct component identities")
	for i := 0; i < 51; i++ {
		require.Equal(t, [2]string{org.ID, requestID}, wantSQL[fmt.Sprintf("cost-%02d", i)])
	}
	require.Equal(t, [2]string{org.ID, "other-request"}, wantSQL["other-request-component"])
	require.Equal(t, [2]string{otherTenant, requestID}, wantSQL["other-tenant-component"])

	type componentResult struct {
		ComponentID string `json:"component_id"`
		EventID     string `json:"event_id"`
		RequestID   string `json:"request_id"`
		TenantID    string `json:"tenant_id"`
	}
	type pageResult struct {
		OrgID      string            `json:"org_id"`
		TenantID   string            `json:"tenant_id"`
		RequestID  string            `json:"request_id"`
		Total      int               `json:"total"`
		Components []componentResult `json:"components"`
	}
	readPage := func(page int) pageResult {
		t.Helper()
		path := fmt.Sprintf("/api/admin/dimensions/components?org_id=%s&tenant_id=%s&request_id=%s&page=%d&page_size=50", org.ID, org.ID, requestID, page)
		w := do(http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var result pageResult
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.Equal(t, org.ID, result.OrgID)
		require.Equal(t, org.ID, result.TenantID)
		require.Equal(t, requestID, result.RequestID)
		return result
	}

	first := readPage(1)
	require.Equal(t, 51, first.Total)
	require.Len(t, first.Components, 50)
	for i, row := range first.Components {
		wantID := fmt.Sprintf("cost-%02d", i)
		wantEventID := fmt.Sprintf("event-%02d", 50-i)
		require.Equal(t, wantID, row.ComponentID, "equal-time rows follow SQL event_id DESC, then component_id DESC order")
		require.Equal(t, wantEventID, row.EventID)
		require.Equal(t, requestID, row.RequestID)
		require.Equal(t, org.ID, row.TenantID)
	}
	second := readPage(2)
	require.Equal(t, 51, second.Total)
	require.Equal(t, []componentResult{{ComponentID: "cost-50", EventID: "event-00", RequestID: requestID, TenantID: org.ID}}, second.Components)
	offEnd := readPage(3)
	require.Equal(t, 51, offEnd.Total, "an off-end page preserves the scoped total")
	require.Empty(t, offEnd.Components)
}

func TestMountedDimensionalComponentsHalfOpenWindow_RealStore(t *testing.T) {
	pool := testdb.Postgres(t)
	h, store := dbRBACRouter(t, pool)
	router := h.SetupRouter()
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	org, err := store.CreateOrganization(ctx, "CM window "+run, "cm-window-"+run)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(ctx, org.ID) })
	cookie := dbSweepIdentity(t, pool, store, run, org.ID, string(adminstore.RoleOperator))
	require.Empty(t, mountedDimensionalRows(t, ctx, pool, org.ID), "the run-specific organization is the independent SQL baseline")

	do := func(method, path string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(string(body)))
		req.Host = "dbint.test"
		req.AddCookie(cookie)
		if method != http.MethodGet {
			const csrf = "cm-window-test-csrf"
			req.AddCookie(&http.Cookie{Name: "yabanin_csrf_token", Value: csrf, Secure: true})
			req.Header.Set("X-CSRF-Token", csrf)
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	w := do(http.MethodPost, "/api/admin/meters?org_id="+org.ID,
		[]byte(`{"meter":"usage.cost","unit":"USD","description":"window fixture","source_kind":"gateway","source_ref":"cm-window","boundary":"measurement"}`))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	type observation struct {
		ComponentID string `json:"component_id"`
		EventID     string `json:"event_id"`
		RequestID   string `json:"request_id"`
		Meter       string `json:"meter"`
		Unit        string `json:"unit"`
		Quantity    string `json:"quantity"`
		SourceKind  string `json:"source_kind"`
		SourceRef   string `json:"source_ref"`
		Method      string `json:"method"`
		Factor      string `json:"factor_version"`
		EventTime   string `json:"event_time"`
		Effective   string `json:"effective_time"`
		Boundary    string `json:"boundary"`
		Precision   string `json:"precision"`
		Lifecycle   string `json:"lifecycle"`
	}
	tenantID, requestID := "window-tenant-"+run, "window-request-"+run
	fixture := func(componentID, eventID, request, eventTime, effectiveTime string) observation {
		return observation{
			ComponentID: componentID, EventID: eventID, RequestID: request,
			Meter: "usage.cost", Unit: "USD", Quantity: "0.01", SourceKind: "gateway",
			SourceRef: "cm-window", Method: "provider-report", Factor: "tariff-fixed-1",
			EventTime: eventTime, Effective: effectiveTime, Boundary: "measurement",
			Precision: "exact", Lifecycle: "provisional",
		}
	}
	from := "2026-11-24T10:00:00.123456789Z"
	to := "2026-11-24T10:00:02.123456789Z"
	insideEffective := "2026-11-24T10:00:01.123456789Z"
	selected := []observation{
		fixture("window-from", "window-event-from", requestID, from, from),
		fixture("window-middle", "window-event-middle", requestID, "2026-11-24T10:00:01.123456789Z", "2026-11-24T10:00:03.123456789Z"),
		fixture("window-to-minus-ns", "window-event-to-minus-ns", requestID, "2026-11-24T10:00:02.123456788Z", "2026-11-24T10:00:04.123456789Z"),
		fixture("window-to", "window-event-to", requestID, to, insideEffective),
		fixture("window-before", "window-event-before", requestID, "2026-11-24T10:00:00.123456788Z", "2026-11-24T10:00:00.123456788Z"),
		fixture("window-after", "window-event-after", requestID, "2026-11-24T10:00:02.123456790Z", "2026-11-24T10:00:02.123456790Z"),
		fixture("window-other-request", "window-event-other-request", "outside-request-"+run, from, from),
	}
	payload, err := json.Marshal(struct {
		TenantID   string        `json:"tenant_id"`
		Components []observation `json:"components"`
	}{TenantID: tenantID, Components: selected})
	require.NoError(t, err)
	w = do(http.MethodPost, "/api/admin/dimensions/observations?org_id="+org.ID, payload)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	foreignTenant := "window-foreign-tenant-" + run
	payload, err = json.Marshal(struct {
		TenantID   string        `json:"tenant_id"`
		Components []observation `json:"components"`
	}{TenantID: foreignTenant, Components: []observation{
		fixture("window-other-tenant", "window-event-other-tenant", requestID, from, from),
	}})
	require.NoError(t, err)
	w = do(http.MethodPost, "/api/admin/dimensions/observations?org_id="+org.ID, payload)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	rows := mountedDimensionalRows(t, ctx, pool, org.ID)
	require.Len(t, rows, 8, "the independent SQL oracle sees six time canaries and two scope canaries")
	got := make(map[string]mountedDimensionalSQLRow, len(rows))
	for _, row := range rows {
		got[row.ComponentID] = row
	}
	wantRows := map[string]struct {
		tenant, request, event, seconds, effectiveSeconds string
		nanos, effectiveNanos                             int32
	}{
		"window-from":          {tenantID, requestID, "window-event-from", "1795514400", "1795514400", 123456789, 123456789},
		"window-middle":        {tenantID, requestID, "window-event-middle", "1795514401", "1795514403", 123456789, 123456789},
		"window-to-minus-ns":   {tenantID, requestID, "window-event-to-minus-ns", "1795514402", "1795514404", 123456788, 123456789},
		"window-to":            {tenantID, requestID, "window-event-to", "1795514402", "1795514401", 123456789, 123456789},
		"window-before":        {tenantID, requestID, "window-event-before", "1795514400", "1795514400", 123456788, 123456788},
		"window-after":         {tenantID, requestID, "window-event-after", "1795514402", "1795514402", 123456790, 123456790},
		"window-other-request": {tenantID, "outside-request-" + run, "window-event-other-request", "1795514400", "1795514400", 123456789, 123456789},
		"window-other-tenant":  {foreignTenant, requestID, "window-event-other-tenant", "1795514400", "1795514400", 123456789, 123456789},
	}
	require.Len(t, got, len(wantRows))
	for id, want := range wantRows {
		row, ok := got[id]
		require.True(t, ok, "independent SQL oracle is missing %s", id)
		require.Equal(t, want.tenant, row.TenantID)
		require.Equal(t, want.request, row.RequestID)
		require.Equal(t, want.event, row.EventID)
		require.Equal(t, want.seconds, row.EventUnix)
		require.Equal(t, want.nanos, row.EventNanos)
		require.Equal(t, want.effectiveSeconds, row.EffectiveUnix)
		require.Equal(t, want.effectiveNanos, row.EffectiveNanos)
	}

	path := fmt.Sprintf("/api/admin/dimensions/components?org_id=%s&tenant_id=%s&request_id=%s&from=%s&to=%s",
		org.ID, tenantID, requestID, from, to)
	w = do(http.MethodGet, path, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var result struct {
		OrgID      string `json:"org_id"`
		TenantID   string `json:"tenant_id"`
		RequestID  string `json:"request_id"`
		From       string `json:"from"`
		To         string `json:"to"`
		Total      int    `json:"total"`
		Components []struct {
			ComponentID string `json:"component_id"`
			EventID     string `json:"event_id"`
			RequestID   string `json:"request_id"`
			TenantID    string `json:"tenant_id"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	require.Equal(t, org.ID, result.OrgID)
	require.Equal(t, tenantID, result.TenantID)
	require.Equal(t, requestID, result.RequestID)
	require.Equal(t, from, result.From)
	require.Equal(t, to, result.To)
	require.Equal(t, 3, result.Total)
	require.Equal(t, []struct {
		ComponentID string `json:"component_id"`
		EventID     string `json:"event_id"`
		RequestID   string `json:"request_id"`
		TenantID    string `json:"tenant_id"`
	}{
		{"window-to-minus-ns", "window-event-to-minus-ns", requestID, tenantID},
		{"window-middle", "window-event-middle", requestID, tenantID},
		{"window-from", "window-event-from", requestID, tenantID},
	}, result.Components, "from is inclusive, to is exclusive, and tenant/request canaries stay excluded")
}

func TestMountedDimensionalCSVReconcileByExternalID_RealStore(t *testing.T) {
	pool := testdb.Postgres(t)
	h, store := dbRBACRouter(t, pool)
	router := h.SetupRouter()
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	org, err := store.CreateOrganization(ctx, "CM reconcile "+run, "cm-reconcile-"+run)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(ctx, org.ID) })
	other, err := store.CreateOrganization(ctx, "CM reconcile peer "+run, "cm-reconcile-peer-"+run)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(ctx, other.ID) })
	cookie := dbSweepIdentity(t, pool, store, run, org.ID, string(adminstore.RoleOperator))
	otherCookie := dbSweepIdentity(t, pool, store, run, other.ID, string(adminstore.RoleReader))
	require.Empty(t, mountedDimensionalRows(t, ctx, pool, org.ID), "the run-specific organization is the independent SQL baseline")
	require.Empty(t, mountedDimensionalRows(t, ctx, pool, other.ID))

	do := func(session *http.Cookie, method, path, contentType, body, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		req.Host = "dbint.test"
		req.AddCookie(session)
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		if method != http.MethodGet {
			const csrf = "cm-reconcile-test-csrf"
			req.AddCookie(&http.Cookie{Name: "yabanin_csrf_token", Value: csrf, Secure: true})
			req.Header.Set("X-CSRF-Token", csrf)
			req.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	w := do(cookie, http.MethodPost, "/api/admin/meters?org_id="+org.ID, "application/json",
		`{"meter":"usage.cost","unit":"USD","description":"reconcile fixture","source_kind":"gateway","source_ref":"cm-reconcile","boundary":"measurement"}`, "")
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	const header = "external_id,request_id,meter,unit,quantity,source_kind,source_ref,method,formula,factor_version,event_time,effective_time,boundary,allocation_basis,precision,lifecycle\n"
	const instant = "2026-11-24T10:15:30.123456789Z"
	const firstCSV = header + "reconcile-a,request-reconcile-a,usage.cost,USD,0.020000000000000001,gateway,resp-body,provider-report,,tariff-reconcile," + instant + "," + instant + ",measurement,,exact,provisional\n"
	const key = "reconcile-delivery"
	importPath := "/api/admin/dimensions/import/csv?org_id=" + org.ID
	readPath := "/api/admin/dimensions/components?org_id="
	const filter = "&csv_external_id=reconcile-a"
	w = do(cookie, http.MethodPost, importPath, "text/csv", firstCSV, key)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `{"imported":1}`, w.Body.String())
	acceptedRows := mountedDimensionalRows(t, ctx, pool, org.ID)
	require.Len(t, acceptedRows, 1)
	accepted := acceptedRows[0]
	require.Equal(t, org.ID, accepted.TenantID)
	require.Equal(t, pgtype.Text{String: "0.020000000000000001", Valid: true}, accepted.Quantity)
	require.Equal(t, pgtype.Text{String: "reconcile-a", Valid: true}, accepted.CSVExternalID)
	require.NotEmpty(t, accepted.EventID)
	require.NotEmpty(t, accepted.ComponentID)

	type component struct {
		ComponentID   string  `json:"component_id"`
		EventID       string  `json:"event_id"`
		RequestID     string  `json:"request_id"`
		TenantID      string  `json:"tenant_id"`
		Quantity      string  `json:"quantity"`
		CSVExternalID *string `json:"csv_external_id"`
	}
	read := func(query string) (echo string, total int, rows []component) {
		t.Helper()
		w := do(cookie, http.MethodGet, readPath+org.ID+query, "", "", "")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var result struct {
			CSVExternalID string      `json:"csv_external_id"`
			Total         int         `json:"total"`
			Components    []component `json:"components"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		return result.CSVExternalID, result.Total, result.Components
	}
	assertReadBack := func() {
		t.Helper()
		echo, total, rows := read(filter)
		require.Equal(t, "reconcile-a", echo)
		require.Equal(t, 1, total)
		require.Equal(t, []component{{
			ComponentID: accepted.ComponentID, EventID: accepted.EventID, RequestID: "request-reconcile-a",
			TenantID: org.ID, Quantity: "0.020000000000000001", CSVExternalID: strPtr("reconcile-a"),
		}}, rows, "the scoped API must return the exact row the SQL oracle found")
	}
	assertReadBack()

	conflictingCSV := strings.Replace(firstCSV, ",0.020000000000000001,", ",0.020000000000000002,", 1)
	require.NotEqual(t, firstCSV, conflictingCSV)
	// The PostgreSQL identity, not an HTTP idempotency key, arbitrates CSV replays.
	assertCollision := func(t *testing.T, body, key string) {
		t.Helper()
		w := do(cookie, http.MethodPost, importPath, "text/csv", body, key)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		require.JSONEq(t, `{"error":"CSV identity collision","row":1}`, w.Body.String())
		require.Equal(t, acceptedRows, mountedDimensionalRows(t, ctx, pool, org.ID), "a replay must not add or replace any row")
	}
	t.Run("identical replay with same key", func(t *testing.T) {
		assertCollision(t, firstCSV, key)
	})
	t.Run("different quantity with same key", func(t *testing.T) {
		assertCollision(t, conflictingCSV, key)
	})
	t.Run("replays on a fresh mount", func(t *testing.T) {
		initialRouter := router
		t.Cleanup(func() { router = initialRouter })
		fresh, _ := dbRBACRouter(t, pool)
		router = fresh.SetupRouter()
		assertCollision(t, firstCSV, key)
		assertCollision(t, firstCSV, "reconcile-different-key")
		assertCollision(t, conflictingCSV, "")
	})

	_, total, rows := read("&tenant_id=reconcile-sibling" + filter)
	require.Zero(t, total)
	require.Empty(t, rows, "a sibling tenant label does not select the original tenant's rows")
	w = do(otherCookie, http.MethodGet, readPath+other.ID+"&tenant_id="+org.ID+filter, "", "", "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, fmt.Sprintf(`{"org_id":%q,"tenant_id":%q,"csv_external_id":"reconcile-a","total":0,"components":[]}`, other.ID, org.ID), w.Body.String())
	w = do(otherCookie, http.MethodGet, readPath+org.ID+"&tenant_id="+org.ID+filter, "", "", "")
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	require.JSONEq(t, `{"error":"not found"}`, w.Body.String())
	require.Empty(t, mountedDimensionalRows(t, ctx, pool, other.ID))

	csvRow := func(externalID, quantity string) string {
		return externalID + ",request-" + externalID + ",usage.cost,USD," + quantity +
			",gateway,resp-body,provider-report,,tariff-reconcile," + instant + "," + instant + ",measurement,,exact,provisional\n"
	}
	w = do(cookie, http.MethodPost, importPath, "text/csv", header+csvRow("reconcile-b", "0.03"), key)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `{"imported":1}`, w.Body.String())
	w = do(cookie, http.MethodPost, importPath+"&tenant_id=reconcile-sibling", "text/csv",
		header+csvRow("reconcile-sibling-only", "0.04")+csvRow("reconcile-a", "0.06"), "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `{"imported":2}`, w.Body.String())
	w = do(cookie, http.MethodPost, "/api/admin/dimensions/observations?org_id="+org.ID, "application/json",
		`{"components":[{"component_id":"reconcile-json","event_id":"reconcile-json-event","request_id":"reconcile-json-request","meter":"usage.cost","unit":"USD","quantity":"0.05","source_kind":"gateway","source_ref":"resp-body","method":"provider-report","factor_version":"tariff-reconcile","event_time":"`+instant+`","effective_time":"`+instant+`","boundary":"measurement","precision":"exact","lifecycle":"provisional"}]}`, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	assertReadBack()
	echo, total, rows := read("&csv_external_id=reconcile-never-filed")
	require.Equal(t, "reconcile-never-filed", echo)
	require.Equal(t, 0, total, "an ID that was never filed reads as an empty page, not an error")
	require.Empty(t, rows)

	_, total, rows = read("")
	require.Equal(t, 3, total)
	require.Len(t, rows, 3)
	filed := map[string]string{}
	for _, row := range rows {
		var id string
		if row.CSVExternalID != nil {
			id = *row.CSVExternalID
		}
		filed[id] = row.RequestID
	}
	require.Equal(t, map[string]string{
		"reconcile-a": "request-reconcile-a",
		"reconcile-b": "request-reconcile-b",
		"":            "reconcile-json-request",
	}, filed, "each CSV row carries its own ID and the JSON-delivered row none")

	_, total, _ = read("&csv_external_id=reconcile-sibling-only")
	require.Equal(t, 0, total, "an ID filed under a sibling tenant is not this tenant's row")
	_, total, rows = read("&tenant_id=reconcile-sibling&csv_external_id=reconcile-sibling-only")
	require.Equal(t, 1, total)
	require.Len(t, rows, 1)
	require.Equal(t, "reconcile-sibling", rows[0].TenantID)
	_, total, rows = read("&tenant_id=reconcile-sibling" + filter)
	require.Equal(t, 1, total)
	require.Len(t, rows, 1)
	require.Equal(t, "reconcile-sibling", rows[0].TenantID)
	require.Equal(t, "0.06", rows[0].Quantity)

	w = do(cookie, http.MethodGet, readPath+org.ID+"&csv_external_id=", "", "", "")
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	require.JSONEq(t, `{"error":"csv_external_id must be given once with a non-empty value (omit it to read every row)"}`, w.Body.String())
}
