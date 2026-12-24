//go:build integration

package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

func TestMountedDimensionalMeterUnitFilter(t *testing.T) {
	pool := testdb.Postgres(t)
	h, store := dbRBACRouter(t, pool)
	router := h.SetupRouter()
	run := fmt.Sprintf("meter-unit-%d", time.Now().UnixNano())
	org := meterUnitFixtureOrg(t, store, run+"-a")
	foreign := meterUnitFixtureOrg(t, store, run+"-b")
	cookie := dbSweepIdentity(t, pool, store, run, org, string(adminstore.RoleOperator))
	seedMeterUnitRows(t, pool, store, org, foreign)

	query := "/api/admin/dimensions/components?tenant_id=shared-label&request_id=req-1" +
		"&meter=usage.cost&unit=USD&from=2026-11-24T00:00:00Z&to=2026-11-25T00:00:00Z&org_id="
	read := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		req.Host = "dbint.test"
		req.AddCookie(cookie)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	assertMeterUnitPage(t, read(query+org+"&page_size=1"), "unknown-usd", dimensions.PrecisionUnknown, "")
	assertMeterUnitPage(t, read(query+org+"&page_size=1&page=2"), "known-usd", dimensions.PrecisionExact, "0.02")
	thirdPage := readMeterUnitPage(t, read(query+org+"&page_size=1&page=3"))
	require.Equal(t, org, thirdPage.OrgID)
	require.Equal(t, int64(2), thirdPage.Total)
	require.Empty(t, thirdPage.Components)
	require.Equal(t, http.StatusNotFound, read(query+foreign).Code)

	padded := readMeterUnitPage(t, read("/api/admin/dimensions/components?tenant_id=shared-label&request_id=req-1&meter=usage.cost&unit=USD%20&org_id="+org))
	require.Equal(t, "USD ", padded.Unit)
	require.Equal(t, int64(1), padded.Total)
	require.Len(t, padded.Components, 1)
	require.Equal(t, "padded-unit", padded.Components[0].ComponentID)
	require.Equal(t, "USD ", padded.Components[0].Unit)
	assertMeterUnitPageNegativeControl(t, pool, org)
}

func assertMeterUnitPageNegativeControl(t *testing.T, pool *pgxpool.Pool, org string) {
	t.Helper()
	var id string
	// Omitting the meter/unit predicate from only the page would leak a third row despite total=2.
	err := pool.QueryRow(t.Context(), `SELECT component_id FROM dimensional_components
		WHERE org_id = $1 AND tenant_id = 'shared-label' AND request_id = 'req-1'
		AND event_time_unix >= 1795478400 AND event_time_unix < 1795564800
		ORDER BY event_time_unix DESC, event_time_nanos DESC, event_id DESC, component_id DESC
		LIMIT 1 OFFSET 2`, org).Scan(&id)
	require.NoError(t, err)
	require.Equal(t, "padded-unit", id)
}

func meterUnitFixtureOrg(t *testing.T, store *adminstore.Store, slug string) string {
	t.Helper()
	org, err := store.CreateOrganization(t.Context(), slug, slug)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.DeleteOrganization(context.WithoutCancel(t.Context()), org.ID)) })
	return org.ID
}

func seedMeterUnitRows(t *testing.T, pool *pgxpool.Pool, store *adminstore.Store, org, foreign string) {
	t.Helper()
	day := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	known := meterUnitFixture(t, "known-usd", "usage.cost", "USD", "0.02", day)
	unknown := meterUnitFixture(t, "unknown-usd", "usage.cost", "USD", "", day.Add(time.Hour))
	otherUnit := meterUnitFixture(t, "other-unit", "usage.cost", "EUR", "7", day)
	otherMeter := meterUnitFixture(t, "other-meter", "usage.baseline", "USD", "40", day)
	caseUnit := meterUnitFixture(t, "unit-case", "usage.cost", "usd", "30", day.Add(30*time.Minute))
	caseMeter := meterUnitFixture(t, "meter-case", "USAGE.COST", "USD", "25", day)
	paddedUnit := meterUnitFixture(t, "padded-unit", "usage.cost", "USD ", "20", day.Add(15*time.Minute))
	boundary := meterUnitFixture(t, "at-end", "usage.cost", "USD", "90", day.AddDate(0, 0, 1))
	otherTenant := meterUnitFixture(t, "other-tenant", "usage.cost", "USD", "80", day)
	otherTenant.TenantID = "different-label"
	otherRequest := meterUnitFixture(t, "other-request", "usage.cost", "USD", "60", day)
	otherRequest.RequestID = "req-2"
	foreignRow := meterUnitFixture(t, "foreign-org", "usage.cost", "USD", "70", day)
	require.NoError(t, store.StoreDimensionalComponents(t.Context(), org, []dimensions.Component{
		known, unknown, otherUnit, otherMeter, caseUnit, caseMeter, paddedUnit, boundary, otherTenant, otherRequest,
	}))
	require.NoError(t, store.StoreDimensionalComponents(t.Context(), foreign, []dimensions.Component{foreignRow}))
	require.Len(t, mountedDimensionalRows(t, t.Context(), pool, org), 10)
	require.Len(t, mountedDimensionalRows(t, t.Context(), pool, foreign), 1)
}

func meterUnitFixture(t *testing.T, id, meter, unit, amount string, at time.Time) dimensions.Component {
	t.Helper()
	c := dimensions.Component{
		ComponentID: id, EventID: id, RequestID: "req-1", TenantID: "shared-label", Meter: meter, Unit: unit,
		SourceKind: "fixture", SourceRef: "synthetic", Method: "reported", EventTime: at, EffectiveTime: at,
		Boundary: dimensions.BoundaryMeasurement, Lifecycle: dimensions.LifecycleFinal, Precision: dimensions.PrecisionUnknown,
	}
	if amount != "" {
		quantity, err := dimensions.ParseDecimal(amount)
		require.NoError(t, err)
		c.Precision, c.Quantity = dimensions.PrecisionExact, &quantity
		c.FactorVersion = "fixture-v1"
	}
	return c
}

func assertMeterUnitPage(t *testing.T, w *httptest.ResponseRecorder, id string, precision dimensions.Precision, quantity string) {
	t.Helper()
	result := readMeterUnitPage(t, w)
	require.Equal(t, int64(2), result.Total)
	require.Equal(t, "usage.cost", result.Meter)
	require.Equal(t, "USD", result.Unit)
	require.Len(t, result.Components, 1)
	row := result.Components[0]
	require.Equal(t, id, row.ComponentID)
	require.Equal(t, precision, row.Precision)
	if quantity == "" {
		require.Nil(t, row.Quantity)
		return
	}
	require.NotNil(t, row.Quantity)
	require.Equal(t, quantity, row.Quantity.String())
}

func readMeterUnitPage(t *testing.T, w *httptest.ResponseRecorder) dimensionalComponentsResponse {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var result dimensionalComponentsResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	return result
}
