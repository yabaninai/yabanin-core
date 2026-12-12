package handlers_test

// Dimensional routes asserted through the full SetupRouter (session + CSRF
// chain) over a recording stub store. The stub keeps registry versions and
// delivery identities in memory so a call sequence reads like the real
// store's verdicts; it still proves the handler's mapping, not the store.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/reireirei/yabanin/services/admin/handlers"
)

const (
	// The two organization ids differ only in their last digit.
	dimOwnOrg      = "6baa7f5b-3e7e-4d2b-8e1a-0c9f2a4d7e11"
	dimForeignOrg  = "6baa7f5b-3e7e-4d2b-8e1a-0c9f2a4d7e12"
	dimBasePath    = "/api/admin/dimensions"
	dimObservation = `{"component_id":"comp-co2","event_id":"evt-1","request_id":"req-1",` +
		`"meter":"emissions.co2e","unit":"gCO2e","source_kind":"estimate","source_ref":"grid-mix",` +
		`"method":"factor-lookup","event_time":"2026-11-24T10:15:30.123456789Z",` +
		`"effective_time":"2026-11-24T10:15:30.123456789Z","boundary":"allocation",` +
		`"precision":"unknown","lifecycle":"provisional"}`
	dimExact = `{"component_id":"comp-usd","event_id":"evt-1","request_id":"req-1",` +
		`"meter":"usage.cost","unit":"USD","quantity":"0.02","source_kind":"gateway",` +
		`"source_ref":"resp-body","method":"provider-report","factor_version":"tariff-2026-11",` +
		`"event_time":"2026-11-24T10:15:30.123456789Z",` +
		`"effective_time":"2026-11-24T10:15:30.123456789Z","boundary":"measurement",` +
		`"precision":"exact","lifecycle":"provisional"}`
	dimMeterBody = `{"meter":"energy.grid","unit":"Wh","source_kind":"telemetry",` +
		`"source_ref":"node-meter","boundary":"measurement"}`
	dimRegisterPath = "/api/admin/meters?org_id=" + dimOwnOrg
	dimDeliverPath  = dimBasePath + "/observations?org_id=" + dimOwnOrg
	dimQueryPath    = dimBasePath + "/components?org_id=" + dimOwnOrg
)

// newDimensionsStore is a recording stub with empty in-memory registry and
// identity sets, under the caller's roles.
func newDimensionsStore(roles map[string]adminstore.OrgRole) *dimensionsStore {
	return &dimensionsStore{
		roles:    roles,
		registry: map[string][]adminstore.DimensionalMeter{},
		stored:   map[string]dimensions.Component{},
	}
}

// dimensionsStore records every call the handlers make and the org each
// one was made for. Registry versions and delivery identities are kept in
// memory; ingestVerdict and queryErr script a refusal instead.
type dimensionsStore struct {
	stubStore
	roles         map[string]adminstore.OrgRole
	ingestVerdict func([]dimensions.Component) (adminstore.DimensionalIngestResult, error)

	registry map[string][]adminstore.DimensionalMeter
	stored   map[string]dimensions.Component

	registerOrgs []string
	ingestOrgs   []string
	queryOrgs    []string
	registered   []adminstore.DimensionalMeter
	listed       []string
	deliveries   [][]dimensions.Component
	queries      []adminstore.DimensionalComponentQuery
	components   []dimensions.Component
	// queryErr scripts the scoped read's error verdict.
	queryErr error
}

func (s *dimensionsStore) GetUserOrgRoles(_ context.Context, _ string) (map[string]adminstore.OrgRole, error) {
	return s.roles, nil
}

// RegisterDimensionalMeter keeps the append-only registry per org: an exact
// repeat of the latest version replays, anything else lands as version N+1.
func (s *dimensionsStore) RegisterDimensionalMeter(_ context.Context, orgID string, m adminstore.DimensionalMeter) (adminstore.DimensionalMeter, bool, error) {
	s.registerOrgs = append(s.registerOrgs, orgID)
	s.registered = append(s.registered, m)
	versions := s.registry[orgID]
	if len(versions) > 0 && sameMeterDefinition(versions[len(versions)-1], m) {
		return versions[len(versions)-1], false, nil
	}
	m.Version = len(versions) + 1
	s.registry[orgID] = append(versions, m)
	return m, true, nil
}

func sameMeterDefinition(a, b adminstore.DimensionalMeter) bool {
	return a.Unit == b.Unit && a.Description == b.Description &&
		a.SourceKind == b.SourceKind && a.SourceRef == b.SourceRef &&
		a.Boundary == b.Boundary
}

func (s *dimensionsStore) ListDimensionalMeters(_ context.Context, orgID string) ([]adminstore.DimensionalMeter, error) {
	s.listed = append(s.listed, orgID)
	return nil, nil
}

func (s *dimensionsStore) IngestDimensionalObservations(_ context.Context, orgID string, components []dimensions.Component) (adminstore.DimensionalIngestResult, error) {
	s.ingestOrgs = append(s.ingestOrgs, orgID)
	s.deliveries = append(s.deliveries, components)
	if s.ingestVerdict != nil {
		return s.ingestVerdict(components)
	}
	return s.file(orgID, components)
}

// file classifies each component against the identities stored so far: an
// unseen identity is stored, the same payload again is deduplicated and a
// different payload on a stored identity is the typed conflict.
func (s *dimensionsStore) file(orgID string, components []dimensions.Component) (adminstore.DimensionalIngestResult, error) {
	result := adminstore.DimensionalIngestResult{Received: len(components)}
	for _, c := range components {
		key := orgID + "/" + c.TenantID + "/" + c.EventID + "/" + c.ComponentID
		stored, seen := s.stored[key]
		if !seen {
			s.stored[key] = c
			result.Stored++
			continue
		}
		if field := differingField(stored, c); field != "payload" {
			return adminstore.DimensionalIngestResult{}, &adminstore.DimensionalReplayConflictError{
				TenantID: c.TenantID, EventID: c.EventID, ComponentID: c.ComponentID, Field: field}
		}
		result.Deduplicated++
	}
	return result, nil
}

// differingField names the first field by which a replayed component
// differs from the stored one; "payload" means the two agree.
func differingField(stored, replay dimensions.Component) string {
	switch {
	case decimalText(stored.Quantity) != decimalText(replay.Quantity):
		return "quantity"
	case stored.Unit != replay.Unit:
		return "unit"
	case !stored.EventTime.Equal(replay.EventTime):
		return "event_time"
	}
	return "payload"
}

func decimalText(d *dimensions.Decimal) string {
	if d == nil {
		return ""
	}
	return d.String()
}

func (s *dimensionsStore) QueryDimensionalComponents(_ context.Context, orgID string, q adminstore.DimensionalComponentQuery) ([]dimensions.Component, int64, error) {
	s.queryOrgs = append(s.queryOrgs, orgID)
	s.queries = append(s.queries, q)
	return s.components, int64(len(s.components)), s.queryErr
}

// dimsStoreWithoutCapability predates the registry: no dimensional methods.
type dimsStoreWithoutCapability struct {
	stubStore
}

func (s *dimsStoreWithoutCapability) GetUserOrgRoles(_ context.Context, _ string) (map[string]adminstore.OrgRole, error) {
	return map[string]adminstore.OrgRole{}, nil
}

// dimsRequest runs one request; csrf=false sends the session cookie without
// the double-submit pair.
func dimsRequest(t *testing.T, router http.Handler, method, path, cookie, body string, csrf bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != "" {
		req.AddCookie(testCookie("yabanin_admin_session", cookie))
	}
	if csrf {
		req.AddCookie(testCookie("yabanin_csrf_token", orgRoutingCSRF))
		req.Header.Set("X-CSRF-Token", orgRoutingCSRF)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func dimsJSON(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return out
}

func dimsExpect(t *testing.T, w *httptest.ResponseRecorder, want int, what string) {
	t.Helper()
	if w.Code != want {
		t.Errorf("%s = %d, want %d: %s", what, w.Code, want, w.Body.String())
	}
}

func dimsExpectStatus(t *testing.T, router http.Handler, method, path, cookie, body string, csrf bool, want int, what string) {
	t.Helper()
	dimsExpect(t, dimsRequest(t, router, method, path, cookie, body, csrf), want, what)
}

func dimsExpectField(t *testing.T, got map[string]any, key string, want any) {
	t.Helper()
	if got[key] != want {
		t.Errorf("field %q = %v, want %v", key, got[key], want)
	}
}

func dimsExpectNoStoreCall(t *testing.T, store *dimensionsStore, what string) {
	t.Helper()
	if n := len(store.registered) + len(store.listed) + len(store.deliveries) + len(store.queries); n != 0 {
		t.Errorf("%s reached the store %d time(s): the denial must have zero side effects", what, n)
	}
}

func dimsExpectBareNotFound(t *testing.T, w *httptest.ResponseRecorder, what string) {
	t.Helper()
	dimsExpect(t, w, http.StatusNotFound, what)
	if dimsJSON(t, w)["error"] != "not found" {
		t.Errorf("%s must not disclose the org: %s", what, w.Body.String())
	}
}

var dimRoutes = []struct{ method, path string }{
	{http.MethodGet, "/api/admin/meters?org_id=" + dimOwnOrg},
	{http.MethodPost, "/api/admin/meters?org_id=" + dimOwnOrg},
	{http.MethodPost, dimBasePath + "/observations?org_id=" + dimOwnOrg},
	{http.MethodGet, dimBasePath + "/components?org_id=" + dimOwnOrg},
}

func dimsRouter(store handlers.StoreInterface) http.Handler {
	return handlers.New(store, orgRoutingSecret, "localhost", nil).SetupRouter()
}

func dimsOwnAdminStore() *dimensionsStore {
	return newDimensionsStore(map[string]adminstore.OrgRole{dimOwnOrg: adminstore.RoleOrgAdmin})
}

func TestDimensionsRouting_AnonIs401OnEveryRoute(t *testing.T) {
	store := dimsOwnAdminStore()
	router := dimsRouter(store)
	for _, route := range dimRoutes {
		dimsExpectStatus(t, router, route.method, route.path, "", `{}`, true, http.StatusUnauthorized, "anon "+route.path)
	}
	dimsExpectNoStoreCall(t, store, "an anonymous request")
}

func TestDimensionsRouting_PostWithoutCSRFIs403(t *testing.T) {
	store := dimsOwnAdminStore()
	router := dimsRouter(store)
	rootCookie := makeSessionCookie(t, "root@x.test", true, orgRoutingSecret)
	for _, path := range []string{"/api/admin/meters?org_id=" + dimOwnOrg, dimBasePath + "/observations?org_id=" + dimOwnOrg} {
		dimsExpectStatus(t, router, http.MethodPost, path, rootCookie, dimMeterBody, false, http.StatusForbidden, "POST "+path+" without CSRF")
	}
	if len(store.registered)+len(store.deliveries) != 0 {
		t.Error("a CSRF-less POST reached the store")
	}
}

func TestDimensionsRouting_ForeignOrgReadIs404(t *testing.T) {
	store := dimsOwnAdminStore()
	router := dimsRouter(store)
	adminCookie := makeSessionCookie(t, "admin@x.test", false, orgRoutingSecret)
	for _, path := range []string{
		"/api/admin/meters?org_id=" + dimForeignOrg,
		dimBasePath + "/components?org_id=" + dimForeignOrg + "&tenant_id=" + dimOwnOrg,
	} {
		dimsExpectBareNotFound(t, dimsRequest(t, router, http.MethodGet, path, adminCookie, "", true), "cross-tenant read "+path)
	}
	dimsExpectNoStoreCall(t, store, "a cross-tenant read")
}

func TestDimensionsRouting_ForeignOrgWriteIs404WithZeroSideEffects(t *testing.T) {
	store := dimsOwnAdminStore()
	router := dimsRouter(store)
	adminCookie := makeSessionCookie(t, "admin@x.test", false, orgRoutingSecret)
	dimsExpectBareNotFound(t, dimsRequest(t, router, http.MethodPost, "/api/admin/meters?org_id="+dimForeignOrg,
		adminCookie, dimMeterBody, true), "cross-tenant meter registration")
	dimsExpectBareNotFound(t, dimsRequest(t, router, http.MethodPost, dimBasePath+"/observations?org_id="+dimForeignOrg,
		adminCookie, `{"components":[`+dimExact+`]}`, true), "cross-tenant observation delivery")
	dimsExpectNoStoreCall(t, store, "a cross-tenant write")
}

func TestDimensionsRouting_ReaderMayReadButNeverWrites(t *testing.T) {
	store := newDimensionsStore(map[string]adminstore.OrgRole{dimOwnOrg: adminstore.RoleReader})
	router := dimsRouter(store)
	adminCookie := makeSessionCookie(t, "admin@x.test", false, orgRoutingSecret)
	for _, path := range []string{"/api/admin/meters?org_id=" + dimOwnOrg, dimBasePath + "/components?org_id=" + dimOwnOrg} {
		dimsExpectStatus(t, router, http.MethodGet, path, adminCookie, "", true, http.StatusOK, "reader GET "+path)
	}
	dimsExpectBareNotFound(t, dimsRequest(t, router, http.MethodPost, "/api/admin/meters?org_id="+dimOwnOrg,
		adminCookie, dimMeterBody, true), "reader meter registration")
	dimsExpectBareNotFound(t, dimsRequest(t, router, http.MethodPost, dimBasePath+"/observations?org_id="+dimOwnOrg,
		adminCookie, `{"components":[`+dimExact+`]}`, true), "reader observation delivery")
	if len(store.registered)+len(store.deliveries) != 0 {
		t.Error("a reader write reached the store")
	}
}

func TestDimensionsRouting_StoreWithoutCapabilityIs501(t *testing.T) {
	router := dimsRouter(&dimsStoreWithoutCapability{})
	rootCookie := makeSessionCookie(t, "root@x.test", true, orgRoutingSecret)
	for _, route := range dimRoutes {
		dimsExpectStatus(t, router, route.method, route.path, rootCookie, dimMeterBody, true, http.StatusNotImplemented, route.method+" "+route.path)
	}
}

func TestDimensionsRouting_MissingOrgTargetIs400(t *testing.T) {
	router := dimsRouter(dimsOwnAdminStore())
	adminCookie := makeSessionCookie(t, "admin@x.test", false, orgRoutingSecret)
	dimsExpectStatus(t, router, http.MethodGet, "/api/admin/meters", adminCookie, "", true, http.StatusBadRequest, "GET without org_id")
}

func TestDimensionalMeters_RegisterThenList(t *testing.T) {
	store := newDimensionsStore(nil)
	router := dimsRouter(store)
	rootCookie := makeSessionCookie(t, "root@x.test", true, orgRoutingSecret)
	path := "/api/admin/meters?org_id=" + dimOwnOrg

	w := dimsRequest(t, router, http.MethodPost, path, rootCookie, dimMeterBody, true)
	dimsExpect(t, w, http.StatusCreated, "register")
	got := dimsJSON(t, w)
	dimsExpectField(t, got, "unit", "Wh")
	dimsExpectField(t, got, "boundary", "measurement")
	dimsExpectField(t, got, "version", float64(1))

	w = dimsRequest(t, router, http.MethodGet, path, rootCookie, "", true)
	dimsExpect(t, w, http.StatusOK, "list")
	dimsExpectField(t, dimsJSON(t, w), "org_id", dimOwnOrg)
	if len(store.listed) != 1 || store.listed[0] != dimOwnOrg {
		t.Errorf("list must read exactly the authenticated org, got %v", store.listed)
	}
}

func TestDimensionalMeters_RejectsInvalidDefinitions(t *testing.T) {
	store := dimsOwnAdminStore()
	router := dimsRouter(store)
	rootCookie := makeSessionCookie(t, "root@x.test", true, orgRoutingSecret)
	path := "/api/admin/meters?org_id=" + dimOwnOrg
	for name, body := range map[string]string{
		"caller-chosen version":       `{"meter":"energy.grid","unit":"Wh","source_kind":"telemetry","source_ref":"node-meter","boundary":"measurement","version":7}`,
		"unknown field":               `{"meter":"energy.grid","unit":"Wh","source_kind":"telemetry","source_ref":"node-meter","boundary":"measurement","extra":true}`,
		"missing unit":                `{"meter":"energy.grid","source_kind":"telemetry","source_ref":"node-meter","boundary":"measurement"}`,
		"bad boundary":                `{"meter":"energy.grid","unit":"Wh","source_kind":"telemetry","source_ref":"node-meter","boundary":"guess"}`,
		"padded meter":                `{"meter":" energy.grid","unit":"Wh","source_kind":"telemetry","source_ref":"node-meter","boundary":"measurement"}`,
		"padded unit":                 `{"meter":"energy.grid","unit":"Wh ","source_kind":"telemetry","source_ref":"node-meter","boundary":"measurement"}`,
		"whitespace-only source_kind": `{"meter":"energy.grid","unit":"Wh","source_kind":"   ","source_ref":"node-meter","boundary":"measurement"}`,
	} {
		dimsExpectStatus(t, router, http.MethodPost, path, rootCookie, body, true, http.StatusBadRequest, name)
	}
	if len(store.registered) != 0 {
		t.Errorf("an invalid registration reached the store %d time(s)", len(store.registered))
	}
}

func dimsIngestRouter(verdict func([]dimensions.Component) (adminstore.DimensionalIngestResult, error)) (*dimensionsStore, http.Handler) {
	store := newDimensionsStore(nil)
	store.ingestVerdict = verdict
	return store, dimsRouter(store)
}

func dimsRootCookie(t *testing.T) string {
	t.Helper()
	return makeSessionCookie(t, "root@x.test", true, orgRoutingSecret)
}

func dimsDeliver(t *testing.T, router http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return dimsRequest(t, router, http.MethodPost, path, dimsRootCookie(t), body, true)
}

func dimsStampAll(comps []dimensions.Component) (adminstore.DimensionalIngestResult, error) {
	return adminstore.DimensionalIngestResult{Received: len(comps), Stored: len(comps)}, nil
}

func TestDimensionalObservations_ExactComponentTravelsVerbatim(t *testing.T) {
	store, router := dimsIngestRouter(dimsStampAll)
	w := dimsDeliver(t, router, dimBasePath+"/observations?org_id="+dimOwnOrg, `{"components":[`+dimExact+`]}`)
	dimsExpect(t, w, http.StatusOK, "ingest")
	got := dimsJSON(t, w)
	dimsExpectField(t, got, "received", float64(1))
	dimsExpectField(t, got, "stored", float64(1))
	dimsExpectField(t, got, "deduplicated", float64(0))

	delivery := store.deliveries[len(store.deliveries)-1]
	if len(delivery) != 1 || delivery[0].TenantID != dimOwnOrg {
		t.Fatalf("the component must be stamped with the org tenant, got %+v", delivery)
	}
	c := delivery[0]
	if c.Quantity == nil || c.Quantity.String() != "0.02" {
		t.Errorf("the decimal must travel as the exact text 0.02, got %v", c.Quantity)
	}
	dimsExpectField(t, map[string]any{"unit": c.Unit, "factor": c.FactorVersion, "boundary": string(c.Boundary)}, "unit", "USD")
	dimsExpectField(t, map[string]any{"unit": c.Unit, "factor": c.FactorVersion, "boundary": string(c.Boundary)}, "factor", "tariff-2026-11")
	dimsExpectField(t, map[string]any{"unit": c.Unit, "factor": c.FactorVersion, "boundary": string(c.Boundary)}, "boundary", "measurement")
	if !c.EventTime.Equal(time.Date(2026, 11, 24, 10, 15, 30, 123456789, time.UTC)) {
		t.Errorf("event time must keep nanosecond precision, got %s", c.EventTime)
	}
}

func TestDimensionalObservations_UnknownStaysAbsentAndStamped(t *testing.T) {
	var delivered []dimensions.Component
	_, router := dimsIngestRouter(func(c []dimensions.Component) (adminstore.DimensionalIngestResult, error) {
		delivered = c
		return dimsStampAll(c)
	})
	dimsExpect(t, dimsDeliver(t, router, dimBasePath+"/observations?org_id="+dimOwnOrg,
		`{"tenant_id":"team-a","components":[`+dimObservation+`]}`), http.StatusOK, "ingest")
	if len(delivered) != 1 || delivered[0].TenantID != "team-a" {
		t.Fatalf("an explicit tenant inside the org is stamped verbatim, got %+v", delivered)
	}
	unknown := delivered[0]
	if unknown.Quantity != nil || unknown.Precision != dimensions.PrecisionUnknown || unknown.Bounds != nil {
		t.Errorf("an unknown component must stay absent and unknown, never zero: %+v", unknown)
	}
	if unknown.Unit != "gCO2e" || string(unknown.Boundary) != "allocation" {
		t.Errorf("unit and boundary must travel verbatim: %+v", unknown)
	}
}

func TestDimensionalObservations_ExactReplayIsDeduplicated(t *testing.T) {
	store, router := dimsIngestRouter(func(c []dimensions.Component) (adminstore.DimensionalIngestResult, error) {
		return adminstore.DimensionalIngestResult{Received: len(c), Deduplicated: len(c)}, nil
	})
	path := dimBasePath + "/observations?org_id=" + dimOwnOrg
	body := `{"components":[` + dimExact + `,` + dimObservation + `]}`
	dimsExpect(t, dimsDeliver(t, router, path, body), http.StatusOK, "first delivery")
	dimsExpect(t, dimsDeliver(t, router, path, body), http.StatusOK, "exact replay")
	got := dimsJSON(t, dimsRequest(t, router, http.MethodPost, path, dimsRootCookie(t), body, true))
	dimsExpectField(t, got, "stored", float64(0))
	dimsExpectField(t, got, "deduplicated", float64(2))
	first, _ := json.Marshal(store.deliveries[0])
	replay, _ := json.Marshal(store.deliveries[1])
	if !bytes.Equal(first, replay) {
		t.Errorf("the handler must deliver the identical payload twice:\n%s\n%s", first, replay)
	}
}

func TestDimensionalObservations_ConflictingReplayIs409(t *testing.T) {
	_, router := dimsIngestRouter(func([]dimensions.Component) (adminstore.DimensionalIngestResult, error) {
		return adminstore.DimensionalIngestResult{}, &adminstore.DimensionalReplayConflictError{
			TenantID: dimOwnOrg, EventID: "evt-1", ComponentID: "comp-usd", Field: "quantity"}
	})
	w := dimsDeliver(t, router, dimBasePath+"/observations?org_id="+dimOwnOrg, `{"components":[`+dimExact+`]}`)
	dimsExpect(t, w, http.StatusConflict, "conflicting replay")
	conflict, _ := dimsJSON(t, w)["conflict"].(map[string]any)
	if conflict["field"] != "quantity" || conflict["component_id"] != "comp-usd" || conflict["event_id"] != "evt-1" {
		t.Errorf("conflict body must name the differing field and identity: %v", conflict)
	}
}

func TestDimensionalObservations_RefusalStatusMatrix(t *testing.T) {
	for _, v := range []struct {
		name string
		err  error
		want int
	}{
		{"unit mismatch", &adminstore.DimensionalMeterUnitError{Meter: "usage.cost", Unit: "EUR", RegisteredUnit: "USD"}, http.StatusUnprocessableEntity},
		{"unregistered meter", &adminstore.DimensionalMeterUnitError{Meter: "water.usage", Unit: "L"}, http.StatusUnprocessableEntity},
		{"cross-tenant correction", &adminstore.DimensionalCorrectionTargetError{Reason: adminstore.CorrectionTargetCrossTenant}, http.StatusUnprocessableEntity},
		{"contract violation", &dimensions.ValidationError{Problems: []string{"quantity is required when precision is exact"}}, http.StatusBadRequest},
	} {
		_, router := dimsIngestRouter(func([]dimensions.Component) (adminstore.DimensionalIngestResult, error) {
			return adminstore.DimensionalIngestResult{}, v.err
		})
		dimsExpectStatus(t, router, http.MethodPost, dimBasePath+"/observations?org_id="+dimOwnOrg, dimsRootCookie(t),
			`{"components":[`+dimExact+`]}`, true, v.want, v.name)
	}
}

func TestDimensionalObservations_RefusedBeforeTheStore(t *testing.T) {
	store, router := dimsIngestRouter(dimsStampAll)
	for _, tc := range []struct{ name, path, body string }{
		{"empty delivery", dimBasePath + "/observations?org_id=" + dimOwnOrg, `{"components":[]}`},
		{"unknown field", dimBasePath + "/observations?org_id=" + dimOwnOrg, `{"components":[` + dimExact + `],"note":"x"}`},
		// Only the query parameter names a tenant: the body carries none, so
		// the disagreement between the two is the sole reason to refuse.
		{"request tenant mismatch", dimBasePath + "/observations?org_id=" + dimOwnOrg + "&tenant_id=team-a", `{"components":[` + dimObservation + `]}`},
		{"foreign tenant in payload", dimBasePath + "/observations?org_id=" + dimOwnOrg,
			`{"components":[{"component_id":"c","event_id":"e","request_id":"r","tenant_id":"` + dimForeignOrg + `","meter":"usage.cost","unit":"USD","quantity":"0.02","source_kind":"gateway","source_ref":"resp-body","method":"m","factor_version":"v","event_time":"2026-11-24T10:15:30Z","effective_time":"2026-11-24T10:15:30Z","boundary":"measurement","precision":"exact","lifecycle":"provisional"}]}`},
		{"misspelled quantity", dimBasePath + "/observations?org_id=" + dimOwnOrg,
			`{"components":[{"component_id":"c","event_id":"e","request_id":"r","meter":"usage.cost","unit":"USD","quantty":"0.02","source_kind":"gateway","source_ref":"resp-body","method":"m","factor_version":"v","event_time":"2026-11-24T10:15:30Z","effective_time":"2026-11-24T10:15:30Z","boundary":"measurement","precision":"exact","lifecycle":"provisional"}]}`},
	} {
		dimsExpectStatus(t, router, http.MethodPost, tc.path, dimsRootCookie(t), tc.body, true, http.StatusBadRequest, tc.name)
	}
	if len(store.deliveries) != 0 {
		t.Errorf("a refused delivery must never reach the store, got %d deliveries", len(store.deliveries))
	}
}

func TestDimensionalObservations_TenantQueryMismatchIs400(t *testing.T) {
	store, router := dimsIngestRouter(dimsStampAll)
	for _, tc := range []struct{ name, query, body string }{
		{"query names another tenant than the body", "&tenant_id=team-b", `{"tenant_id":"team-a","components":[` + dimObservation + `]}`},
		{"empty query value", "&tenant_id=", `{"components":[` + dimObservation + `]}`},
		{"one of two query values differs", "&tenant_id=team-a&tenant_id=team-b", `{"tenant_id":"team-a","components":[` + dimObservation + `]}`},
	} {
		w := dimsDeliver(t, router, dimBasePath+"/observations?org_id="+dimOwnOrg+tc.query, tc.body)
		dimsExpect(t, w, http.StatusBadRequest, tc.name)
	}
	dimsExpectNoStoreCall(t, store, "a tenant query that disagrees with the body")
}

func TestDimensionalObservations_TenantQueryAgreesWithTheDeliveryTenant(t *testing.T) {
	for _, tc := range []struct{ name, query, bodyTenant, wantTenant string }{
		{"body default without a query", "", "", dimOwnOrg},
		{"query repeats the body tenant", "&tenant_id=team-a", "team-a", "team-a"},
		{"query repeats the org default", "&tenant_id=" + dimOwnOrg, "", dimOwnOrg},
	} {
		store, router := dimsIngestRouter(dimsStampAll)
		body := `{"components":[` + dimObservation + `]}`
		if tc.bodyTenant != "" {
			body = `{"tenant_id":"` + tc.bodyTenant + `","components":[` + dimObservation + `]}`
		}
		w := dimsDeliver(t, router, dimBasePath+"/observations?org_id="+dimOwnOrg+tc.query, body)
		dimsExpect(t, w, http.StatusOK, tc.name)
		if len(store.deliveries) != 1 || store.deliveries[0][0].TenantID != tc.wantTenant {
			t.Errorf("%s must stamp the delivery tenant %q, got %+v", tc.name, tc.wantTenant, store.deliveries)
		}
	}
}

func dimsQueryRouter(components ...dimensions.Component) (*dimensionsStore, http.Handler) {
	store := newDimensionsStore(nil)
	store.components = components
	return store, dimsRouter(store)
}

func TestDimensionalComponents_QueryPassesScopeAndWindowVerbatim(t *testing.T) {
	store, router := dimsQueryRouter()
	path := dimBasePath + "/components?org_id=" + dimOwnOrg + "&request_id=req-1" +
		"&from=2026-11-24T00:00:00.000000001Z&to=2026-11-25T00:00:00Z&page=2&page_size=10"
	dimsExpect(t, dimsRequest(t, router, http.MethodGet, path, dimsRootCookie(t), "", true), http.StatusOK, "query")
	if len(store.queries) != 1 {
		t.Fatalf("the handler must issue exactly one scoped query, got %d", len(store.queries))
	}
	q := store.queries[0]
	dimsExpectField(t, map[string]any{"tenant": q.TenantID}, "tenant", dimOwnOrg)
	if q.RequestID != "req-1" || q.Page != 2 || q.PageSize != 10 {
		t.Errorf("request and page filters must pass through, got %+v", q)
	}
	if !q.From.Equal(time.Date(2026, 11, 24, 0, 0, 0, 1, time.UTC)) || !q.To.Equal(time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("window bounds must keep nanosecond precision, got %s .. %s", q.From, q.To)
	}
}

func TestDimensionalComponents_ResponseEchoesScopeAndWindow(t *testing.T) {
	_, router := dimsQueryRouter()
	path := dimBasePath + "/components?org_id=" + dimOwnOrg + "&request_id=req-1" +
		"&from=2026-11-24T00:00:00.000000001Z&to=2026-11-25T00:00:00Z"
	got := dimsJSON(t, dimsRequest(t, router, http.MethodGet, path, dimsRootCookie(t), "", true))
	dimsExpectField(t, got, "from", "2026-11-24T00:00:00.000000001Z")
	dimsExpectField(t, got, "to", "2026-11-25T00:00:00Z")
	dimsExpectField(t, got, "org_id", dimOwnOrg)
	dimsExpectField(t, got, "tenant_id", dimOwnOrg)
	dimsExpectField(t, got, "request_id", "req-1")
	if _, present := got["components"]; !present {
		t.Errorf("response must carry the components array: %v", got)
	}

	// A literal "+" is a space in a query string, so the offset is
	// percent-encoded; the echo is the same instant in UTC.
	offset := dimBasePath + "/components?org_id=" + dimOwnOrg +
		"&from=2026-11-24T01:00:00%2B01:00&to=2026-11-24T02%3A00%3A00%2B01%3A00"
	echoed := dimsJSON(t, dimsRequest(t, router, http.MethodGet, offset, dimsRootCookie(t), "", true))
	dimsExpectField(t, echoed, "from", "2026-11-24T00:00:00Z")
	dimsExpectField(t, echoed, "to", "2026-11-24T01:00:00Z")
}

// TestDimensionalComponents_ExternalIDSelectsAndEchoes: csv_external_id
// reaches the store once, exactly as given, beside the scope; the response
// echoes the filter and gives each stored row the external ID a CSV import
// filed it under, and none to a row no import filed.
func TestDimensionalComponents_ExternalIDSelectsAndEchoes(t *testing.T) {
	filed := dimensions.Component{
		ComponentID: "comp-usd", Precision: dimensions.PrecisionExact, Meter: "usage.cost", Unit: "USD", CSVExternalID: "delivery-41"}
	plain := dimensions.Component{
		ComponentID: "comp-co2", Precision: dimensions.PrecisionUnknown, Meter: "emissions.co2e", Unit: "gCO2e"}
	store, router := dimsQueryRouter(filed, plain)

	got := dimsJSON(t, dimsRequest(t, router, http.MethodGet, dimQueryPath+"&csv_external_id=delivery-41", dimsRootCookie(t), "", true))

	if len(store.queries) != 1 || store.queries[0].CSVExternalID != "delivery-41" || store.queries[0].TenantID != dimOwnOrg {
		t.Fatalf("csv_external_id must reach the store once, exactly as given, beside the scope: %+v", store.queries)
	}
	dimsExpectField(t, got, "csv_external_id", "delivery-41")
	rows, _ := got["components"].([]any)
	if len(rows) != 2 {
		t.Fatalf("both stored rows must be answered, got %v", got["components"])
	}
	first, _ := rows[0].(map[string]any)
	second, _ := rows[1].(map[string]any)
	dimsExpectField(t, first, "csv_external_id", "delivery-41")
	dimsExpectField(t, first, "meter", "usage.cost")
	if _, present := second["csv_external_id"]; present {
		t.Errorf("a row no CSV import filed must carry no external ID: %v", second)
	}
	dimsExpectField(t, second, "meter", "emissions.co2e")

	// Omitted, the filter reads every row and the echo is absent.
	store, router = dimsQueryRouter(plain)
	got = dimsJSON(t, dimsRequest(t, router, http.MethodGet, dimQueryPath, dimsRootCookie(t), "", true))

	if _, present := got["csv_external_id"]; present {
		t.Errorf("an omitted filter must not be echoed: %v", got)
	}
	if len(store.queries) != 1 || store.queries[0].CSVExternalID != "" {
		t.Errorf("an omitted filter must read every row: %+v", store.queries)
	}
}

// TestDimensionalComponents_MalformedExternalIDIs400: the reconciliation key
// is refused before the store unless it is given once as one non-empty
// identifier, the rule the import files a row under.
func TestDimensionalComponents_MalformedExternalIDIs400(t *testing.T) {
	store, router := dimsQueryRouter()
	const once = "csv_external_id must be given once with a non-empty value (omit it to read every row)"
	for _, tc := range []struct{ name, query, wantError string }{
		{"empty", "&csv_external_id=", once},
		{"repeated", "&csv_external_id=delivery-41&csv_external_id=delivery-42", once},
		{"padded", "&csv_external_id=%20delivery-41", `csv_external_id must not begin or end with whitespace, got " delivery-41"`},
		{"over the identifier limit", "&csv_external_id=" + strings.Repeat("x", 129), "csv_external_id exceeds 128 bytes"},
	} {
		w := dimsRequest(t, router, http.MethodGet, dimQueryPath+tc.query, dimsRootCookie(t), "", true)
		dimsExpect(t, w, http.StatusBadRequest, tc.name)
		dimsExpectField(t, dimsJSON(t, w), "error", tc.wantError)
	}
	dimsExpectNoStoreCall(t, store, "a malformed csv_external_id")
}

func TestDimensionalComponents_UnknownNeverReadsAsZero(t *testing.T) {
	_, router := dimsQueryRouter(dimensions.Component{
		ComponentID: "comp-co2", Precision: dimensions.PrecisionUnknown, Meter: "emissions.co2e", Unit: "gCO2e"})
	got := dimsJSON(t, dimsRequest(t, router, http.MethodGet, dimBasePath+"/components?org_id="+dimOwnOrg, dimsRootCookie(t), "", true))
	dimsExpectField(t, got, "total", float64(1))
	rows, _ := got["components"].([]any)
	row, _ := rows[0].(map[string]any)
	if _, present := row["quantity"]; present {
		t.Errorf("an unknown component must read back without a quantity, never zero: %v", row)
	}
	dimsExpectField(t, row, "precision", "unknown")
	dimsExpectField(t, row, "unit", "gCO2e")
}

func TestDimensionalComponents_MalformedWindowIs400(t *testing.T) {
	store, router := dimsQueryRouter()
	for _, bad := range []string{"&from=not-a-time", "&to=2026-13-40T00:00:00Z"} {
		dimsExpectStatus(t, router, http.MethodGet, dimBasePath+"/components?org_id="+dimOwnOrg+bad, dimsRootCookie(t), "", true, http.StatusBadRequest, bad)
	}
	if len(store.queries) != 0 {
		t.Error("a malformed window must never reach the store")
	}
}

func TestDimensionalComponents_EmptyOrInvertedWindowIs400(t *testing.T) {
	store, router := dimsQueryRouter()
	for _, tc := range []struct{ name, window string }{
		{"inverted", "&from=2026-11-25T00:00:00Z&to=2026-11-24T00:00:00Z"},
		{"equal bounds", "&from=2026-11-24T00:00:00Z&to=2026-11-24T00:00:00Z"},
		{"equal instants spelled differently", "&from=2026-11-24T00:00:00Z&to=2026-11-24T00:00:00.000Z"},
		// 23:00-12:00 is 2026-11-25T11:00Z; 01:00+14:00 is 2026-11-24T11:00Z:
		// the text ascends while the instants descend. A literal "+" is a
		// space in a query string, so the offset is percent-encoded.
		{"inverted instants behind ascending text", "&from=2026-11-24T23:00:00-12:00&to=2026-11-25T01:00:00%2B14:00"},
	} {
		w := dimsRequest(t, router, http.MethodGet, dimBasePath+"/components?org_id="+dimOwnOrg+tc.window, dimsRootCookie(t), "", true)
		dimsExpect(t, w, http.StatusBadRequest, tc.name)
		dimsExpectField(t, dimsJSON(t, w), "error", "from must be before to: the [from, to) window would be empty")
	}
	dimsExpectNoStoreCall(t, store, "an empty or inverted window")
}

func TestDimensionalComponents_OneSidedWindowIsAccepted(t *testing.T) {
	store, router := dimsQueryRouter()
	// 0000-12-31T23:59:59Z lies before Go's zero time, the instant an absent
	// lower bound stands for: the window is still open, not inverted.
	for _, bound := range []string{"&from=2026-11-24T00:00:00Z", "&to=2026-11-24T00:00:00Z", "&to=0000-12-31T23:59:59Z"} {
		dimsExpectStatus(t, router, http.MethodGet, dimBasePath+"/components?org_id="+dimOwnOrg+bound, dimsRootCookie(t), "", true, http.StatusOK, bound)
	}
	if len(store.queries) != 3 {
		t.Fatalf("an open bound must leave the window readable, got %d queries", len(store.queries))
	}
	if store.queries[0].From.IsZero() || !store.queries[0].To.IsZero() {
		t.Errorf("a lower bound alone must be the only bound set: %+v", store.queries[0])
	}
	for _, q := range store.queries[1:] {
		if !q.From.IsZero() || q.To.IsZero() {
			t.Errorf("an upper bound alone must be the only bound set: %+v", q)
		}
	}
}

func TestDimensionalComponents_ZeroInstantBoundIs400(t *testing.T) {
	store, router := dimsQueryRouter()
	for _, tc := range []struct{ name, window, wantError string }{
		{"zero lower bound", "&from=0001-01-01T00:00:00Z", "from must not be the zero instant 0001-01-01T00:00:00Z (omit it for an open bound)"},
		{"zero upper bound", "&to=0001-01-01T00:00:00Z", "to must not be the zero instant 0001-01-01T00:00:00Z (omit it for an open bound)"},
		{"zero upper bound after a lower bound", "&from=2026-11-24T00:00:00Z&to=0001-01-01T00:00:00Z", "to must not be the zero instant 0001-01-01T00:00:00Z (omit it for an open bound)"},
	} {
		w := dimsRequest(t, router, http.MethodGet, dimBasePath+"/components?org_id="+dimOwnOrg+tc.window, dimsRootCookie(t), "", true)
		dimsExpect(t, w, http.StatusBadRequest, tc.name)
		dimsExpectField(t, dimsJSON(t, w), "error", tc.wantError)
	}
	dimsExpectNoStoreCall(t, store, "a zero-instant bound")
}

func TestDimensionalComponents_StoreRefusedWindowIs400(t *testing.T) {
	refused := &adminstore.DimensionalWindowError{
		From: time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)}
	// The store returns the typed refusal itself today; a wrapper around it
	// must answer 400 all the same.
	for name, err := range map[string]error{"typed": refused, "wrapped": fmt.Errorf("query: %w", refused)} {
		store, router := dimsQueryRouter()
		store.queryErr = err

		w := dimsRequest(t, router, http.MethodGet, dimQueryPath, dimsRootCookie(t), "", true)

		dimsExpect(t, w, http.StatusBadRequest, name+" window refusal")
		dimsExpectField(t, dimsJSON(t, w), "error", err.Error())
		if len(store.queries) != 1 {
			t.Errorf("%s: the verdict is the store's, so the store must be reached exactly once, got %d", name, len(store.queries))
		}
	}
}

func TestDimensionalComponents_PlainStoreErrorIs500(t *testing.T) {
	store, router := dimsQueryRouter()
	store.queryErr = errors.New("ERROR: relation does not exist (SQLSTATE 42P01)")

	w := dimsRequest(t, router, http.MethodGet, dimBasePath+"/components?org_id="+dimOwnOrg, dimsRootCookie(t), "", true)

	dimsExpect(t, w, http.StatusInternalServerError, "an untyped store error")
	dimsExpectField(t, dimsJSON(t, w), "error", "internal server error")
	if len(store.queries) != 1 {
		t.Errorf("the store must be reached exactly once, got %d", len(store.queries))
	}
}

func dimMeterBodyWithDescription(literal string) string {
	return `{"meter":"energy.grid","unit":"Wh","source_kind":"telemetry",` +
		`"source_ref":"node-meter","boundary":"measurement","description":` + literal + `}`
}

func TestDimensionalBody_RefusesWhatALenientDecodeWouldRepair(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	delivery := `{"components":[` + dimExact + `]}`
	for _, tc := range []struct{ name, method, path, body string }{
		{"a second document after the object", http.MethodPost, dimRegisterPath, dimMeterBody + dimMeterBody},
		{"text after the object", http.MethodPost, dimRegisterPath, dimMeterBody + " x"},
		{"a NUL byte after the object", http.MethodPost, dimDeliverPath, delivery + "\x00"},
		{"a truncated object", http.MethodPost, dimRegisterPath, `{"meter":"energy.grid"`},
		{"an array instead of an object", http.MethodPost, dimDeliverPath, `[` + delivery + `]`},
		{"null instead of an object", http.MethodPost, dimRegisterPath, `null`},
		{"an empty body", http.MethodPost, dimRegisterPath, ``},
		{"a repeated key", http.MethodPost, dimRegisterPath, `{"version":7,` + dimMeterBody[1:len(dimMeterBody)-1] + `,"version":0}`},
		{"a repeated key inside a component", http.MethodPost, dimDeliverPath, `{"components":[{"component_id":"c","unit":"USD","unit":"EUR"}]}`},
		{"a key repeated under an escaped spelling", http.MethodPost, dimDeliverPath, `{"tenant\u005fid":"team-a","tenant_id":"team-a","components":[` + dimObservation + `]}`},
		{"invalid UTF-8 in a string", http.MethodPost, dimRegisterPath, dimMeterBodyWithDescription("\"" + "\xff" + "\"")},
		{"a lone high surrogate escape", http.MethodPost, dimRegisterPath, dimMeterBodyWithDescription(`"\ud800"`)},
		{"a lone low surrogate escape", http.MethodPost, dimRegisterPath, dimMeterBodyWithDescription(`"x\udc00y"`)},
		{"a NUL in the description", http.MethodPost, dimRegisterPath, dimMeterBodyWithDescription(`"a\u0000b"`)},
	} {
		dimsExpectStatus(t, router, tc.method, tc.path, dimsRootCookie(t), tc.body, true, http.StatusBadRequest, tc.name)
	}
	dimsExpectNoStoreCall(t, store, "a body a lenient decode would repair")
}

func TestDimensionalBody_OverTheWireLimitIs413(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	for name, body := range map[string]string{
		"bytes past a complete object":   dimMeterBody + " " + strings.Repeat("x", 1<<20),
		"a string longer than the limit": dimMeterBodyWithDescription("\"" + strings.Repeat("a", 1<<20) + "\""),
	} {
		dimsExpectStatus(t, router, http.MethodPost, dimRegisterPath, dimsRootCookie(t), body, true, http.StatusRequestEntityTooLarge, name)
	}
	dimsExpectNoStoreCall(t, store, "an oversized body")
}

func TestDimensionalBody_KeepsWhitespaceAndValidUnicode(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	// A literal U+FFFD, a surrogate pair and non-ASCII text are valid input;
	// only what decoding would have to repair is refused.
	want := "Réseau électrique — 網路 \uFFFD \U0001F600"
	for _, tc := range []struct{ name, body, description string }{
		{"whitespace around and inside the object", "\n\t { \"meter\" : \"energy.grid\" , \"unit\":\"Wh\",\n\"source_kind\":\"telemetry\",\"source_ref\":\"node-meter\",\"boundary\":\"measurement\" }\r\n ", ""},
		{"valid Unicode, a literal U+FFFD and a surrogate pair", dimMeterBodyWithDescription("\"" + "Réseau électrique — 網路 \uFFFD " + `\ud83d\ude00` + "\""), want},
		{"escaped spellings of a key and a value", `{"me\u0074er":"energy.grid","unit":"Wh","source_kind":"telemetry","source_ref":"node-meter","boundary":"measurement","description":"\u00e9x"}`, "éx"},
		{"a description of exactly 1024 bytes", dimMeterBodyWithDescription(`"` + strings.Repeat("é", 512) + `"`), strings.Repeat("é", 512)},
	} {
		w := dimsRequest(t, router, http.MethodPost, dimRegisterPath, dimsRootCookie(t), tc.body, true)
		dimsExpect(t, w, http.StatusCreated, tc.name)
	}
	if len(store.registered) != 4 {
		t.Fatalf("every accepted body must reach the store once, got %d registrations", len(store.registered))
	}
	for i, want := range []string{"", want, "éx", strings.Repeat("é", 512)} {
		if got := store.registered[i].Description; got != want {
			t.Errorf("registration %d must carry its description verbatim, got %q, want %q", i, got, want)
		}
	}
}

func TestDimensionalRoutes_OrgSpellingIsOneIdentity(t *testing.T) {
	alias := strings.ToUpper(dimOwnOrg)
	store := newDimensionsStore(map[string]adminstore.OrgRole{dimOwnOrg: adminstore.RoleOrgAdmin})
	router := dimsRouter(store)
	adminCookie := makeSessionCookie(t, "admin@x.test", false, orgRoutingSecret)
	aliased := func(path string) string { return strings.Replace(path, dimOwnOrg, alias, 1) }

	dimsExpect(t, dimsRequest(t, router, http.MethodPost, aliased(dimRegisterPath), adminCookie, dimMeterBody, true), http.StatusCreated, "register under the alias spelling")
	dimsExpect(t, dimsRequest(t, router, http.MethodGet, aliased(dimRegisterPath), adminCookie, "", true), http.StatusOK, "list under the alias spelling")
	dimsExpect(t, dimsRequest(t, router, http.MethodPost, aliased(dimDeliverPath), adminCookie, `{"components":[`+dimObservation+`]}`, true), http.StatusOK, "deliver under the alias spelling")
	got := dimsJSON(t, dimsRequest(t, router, http.MethodGet, aliased(dimQueryPath), adminCookie, "", true))
	dimsExpectField(t, got, "org_id", dimOwnOrg)
	dimsExpectField(t, got, "tenant_id", dimOwnOrg)

	for _, call := range []struct {
		what string
		orgs []string
	}{
		{"registration", store.registerOrgs}, {"list", store.listed}, {"delivery", store.ingestOrgs}, {"query", store.queryOrgs},
	} {
		if len(call.orgs) != 1 || call.orgs[0] != dimOwnOrg {
			t.Errorf("%s must reach the store under the canonical org id, got %v", call.what, call.orgs)
		}
	}
	if deliveries := store.deliveries; len(deliveries) != 1 || len(deliveries[0]) != 1 || deliveries[0][0].TenantID != dimOwnOrg {
		t.Errorf("a delivery without a body tenant must default to the canonical org id, got %+v", deliveries)
	}
}

func TestDimensionalObservations_OrgSpellingDoesNotSplitTheDefaultTenant(t *testing.T) {
	alias := strings.ToUpper(dimOwnOrg)
	store, router := dimsIngestRouter(nil)
	body := `{"components":[` + dimExact + `]}`

	first := dimsJSON(t, dimsDeliver(t, router, dimDeliverPath, body))
	dimsExpectField(t, first, "stored", float64(1))
	replay := dimsJSON(t, dimsDeliver(t, router, strings.Replace(dimDeliverPath, dimOwnOrg, alias, 1), body))
	dimsExpectField(t, replay, "stored", float64(0))
	dimsExpectField(t, replay, "deduplicated", float64(1))
	if len(store.ingestOrgs) != 2 || store.ingestOrgs[0] != dimOwnOrg || store.ingestOrgs[1] != dimOwnOrg {
		t.Errorf("both deliveries must reach the store under the canonical org id, got %v", store.ingestOrgs)
	}
}

func TestDimensionalRoutes_OrgIdMustBeAUUID(t *testing.T) {
	store := newDimensionsStore(map[string]adminstore.OrgRole{dimOwnOrg: adminstore.RoleOrgAdmin})
	router := dimsRouter(store)
	for name, cookie := range map[string]string{
		"member": makeSessionCookie(t, "admin@x.test", false, orgRoutingSecret),
		"root":   makeSessionCookie(t, "root@x.test", true, orgRoutingSecret),
	} {
		// A 38-byte wrapper whose outer bytes are not braces: the UUID
		// parser would read each as the UUID inside.
		for _, orgID := range []string{"", "org-dim-own", dimOwnOrg[:len(dimOwnOrg)-1], dimOwnOrg + "x",
			"X" + dimOwnOrg + "X", "[" + dimOwnOrg + "]", "{" + dimOwnOrg + "X", "X" + dimOwnOrg + "}"} {
			for _, route := range dimRoutes {
				path := strings.Replace(route.path, dimOwnOrg, orgID, 1)
				dimsExpectStatus(t, router, route.method, path, cookie, dimMeterBody, true, http.StatusBadRequest, name+" org_id "+orgID)
			}
		}
	}
	dimsExpectNoStoreCall(t, store, "an org_id that is not a UUID")
}

func TestDimensionalRoutes_EveryStoreCallCarriesTheRequestedOrg(t *testing.T) {
	// The caller administers both organizations, so every request is
	// legitimate and the org that reaches the store is the only variable.
	// The delivery and the read name a tenant of their own, so a handler
	// that forwarded the tenant as the org would be seen.
	store := newDimensionsStore(map[string]adminstore.OrgRole{
		dimOwnOrg: adminstore.RoleOrgAdmin, dimForeignOrg: adminstore.RoleOrgAdmin})
	router := dimsRouter(store)
	adminCookie := makeSessionCookie(t, "admin@x.test", false, orgRoutingSecret)
	for _, orgID := range []string{dimOwnOrg, dimForeignOrg} {
		scope := "?org_id=" + orgID
		dimsExpect(t, dimsRequest(t, router, http.MethodPost, "/api/admin/meters"+scope, adminCookie, dimMeterBody, true), http.StatusCreated, "register "+orgID)
		dimsExpect(t, dimsRequest(t, router, http.MethodGet, "/api/admin/meters"+scope, adminCookie, "", true), http.StatusOK, "list "+orgID)
		dimsExpect(t, dimsRequest(t, router, http.MethodPost, dimBasePath+"/observations"+scope, adminCookie, `{"tenant_id":"team-a","components":[`+dimExact+`]}`, true), http.StatusOK, "deliver "+orgID)
		dimsExpect(t, dimsRequest(t, router, http.MethodGet, dimBasePath+"/components"+scope+"&tenant_id=team-a", adminCookie, "", true), http.StatusOK, "query "+orgID)
	}
	want := dimOwnOrg + "," + dimForeignOrg
	for _, call := range []struct {
		what string
		orgs []string
	}{
		{"registration", store.registerOrgs}, {"list", store.listed}, {"delivery", store.ingestOrgs}, {"query", store.queryOrgs},
	} {
		if got := strings.Join(call.orgs, ","); got != want {
			t.Errorf("%s must reach the store under the requested org each time, got %q, want %q", call.what, got, want)
		}
	}
}

func TestDimensionalMeters_RegisterAnswers201Then200ThenAppends(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	changed := strings.Replace(dimMeterBody, `"unit":"Wh"`, `"unit":"kWh"`, 1)
	for _, step := range []struct {
		name    string
		body    string
		want    int
		version float64
	}{
		{"first registration", dimMeterBody, http.StatusCreated, 1},
		{"exact repeat of the latest version", dimMeterBody, http.StatusOK, 1},
		{"a changed definition", changed, http.StatusCreated, 2},
		{"the original definition once the latest has changed", dimMeterBody, http.StatusCreated, 3},
	} {
		w := dimsRequest(t, router, http.MethodPost, dimRegisterPath, dimsRootCookie(t), step.body, true)
		dimsExpect(t, w, step.want, step.name)
		dimsExpectField(t, dimsJSON(t, w), "version", step.version)
	}
	if len(store.registerOrgs) != 4 || store.registerOrgs[0] != dimOwnOrg {
		t.Errorf("each registration must reach the store under the requested org, got %v", store.registerOrgs)
	}
}

func TestDimensionalObservations_FirstWriteReplayThenConflict(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	body := `{"components":[` + dimExact + `]}`

	first := dimsJSON(t, dimsDeliver(t, router, dimDeliverPath, body))
	dimsExpectField(t, first, "received", float64(1))
	dimsExpectField(t, first, "stored", float64(1))
	dimsExpectField(t, first, "deduplicated", float64(0))

	replay := dimsJSON(t, dimsDeliver(t, router, dimDeliverPath, body))
	dimsExpectField(t, replay, "stored", float64(0))
	dimsExpectField(t, replay, "deduplicated", float64(1))

	altered := strings.Replace(dimExact, `"quantity":"0.02"`, `"quantity":"0.03"`, 1)
	w := dimsDeliver(t, router, dimDeliverPath, `{"components":[`+altered+`]}`)
	dimsExpect(t, w, http.StatusConflict, "a changed payload on a stored identity")
	conflict, _ := dimsJSON(t, w)["conflict"].(map[string]any)
	dimsExpectField(t, conflict, "field", "quantity")
	dimsExpectField(t, conflict, "component_id", "comp-usd")
	dimsExpectField(t, conflict, "event_id", "evt-1")
	if len(store.deliveries) != 3 || store.ingestOrgs[2] != dimOwnOrg {
		t.Errorf("the handler must forward the three deliveries under the requested org, got %v", store.ingestOrgs)
	}
}

func TestDimensionalObservations_MalformedTenantQueryIs400(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	for _, tc := range []struct{ name, query, body string }{
		{"a matching value and a value that does not decode", "&tenant_id=team-a&tenant_id=%zz", `{"tenant_id":"team-a","components":[` + dimObservation + `]}`},
		{"a value that does not decode", "&tenant_id=%zz", `{"components":[` + dimObservation + `]}`},
		{"a value with a semicolon separator", "&tenant_id=team-a;x", `{"components":[` + dimObservation + `]}`},
	} {
		w := dimsDeliver(t, router, dimBasePath+"/observations?org_id="+dimOwnOrg+tc.query, tc.body)
		dimsExpect(t, w, http.StatusBadRequest, tc.name)
	}
	dimsExpectNoStoreCall(t, store, "a tenant_id query that does not decode")
}

func TestDimensionalComponents_MalformedQueryIs400BeforeTheStore(t *testing.T) {
	store, router := dimsQueryRouter()
	for _, tc := range []struct{ name, query string }{
		{"a bound that does not decode", "&from=%zz"},
		{"a valid bound and one that does not decode", "&from=2026-11-24T00:00:00Z&to=%zz"},
		{"an empty bound", "&from="},
		{"a bound given twice", "&from=2026-11-24T00:00:00Z&from=2026-11-25T00:00:00Z"},
		{"a one-digit hour", "&to=2026-11-24T1:00:00Z"},
		{"a tenth fraction digit", "&to=2026-11-24T00:00:00.1234567891Z"},
		{"a comma fraction separator", "&to=2026-11-24T00:00:00,5Z"},
		{"a lowercase t and z", "&to=2026-11-24t00:00:00z"},
		{"a page beyond the maximum", "&page=1000001"},
		{"a page number that overflows", "&page=9223372036854775807"},
	} {
		dimsExpectStatus(t, router, http.MethodGet, dimQueryPath+tc.query, dimsRootCookie(t), "", true, http.StatusBadRequest, tc.name)
	}
	dimsExpectNoStoreCall(t, store, "a malformed query")
}

func TestDimensionalComponents_BoundOutsideTheJSONYearsIs400(t *testing.T) {
	store, router := dimsQueryRouter()
	for _, tc := range []struct{ name, query, wantError string }{
		{"a lower bound in UTC year -1", "&from=0000-01-01T00:00:00%2B01:00", "from must have a UTC year between 0000 and 9999"},
		{"the second before the representable range", "&from=0000-01-01T00:59:59%2B01:00", "from must have a UTC year between 0000 and 9999"},
		{"an upper bound in UTC year 10000", "&to=9999-12-31T23:59:59-01:00", "to must have a UTC year between 0000 and 9999"},
		{"an upper bound behind an offset", "&to=9999-12-31T19:00:00-05:00", "to must have a UTC year between 0000 and 9999"},
	} {
		w := dimsRequest(t, router, http.MethodGet, dimQueryPath+tc.query, dimsRootCookie(t), "", true)
		dimsExpect(t, w, http.StatusBadRequest, tc.name)
		dimsExpectField(t, dimsJSON(t, w), "error", tc.wantError)
	}
	dimsExpectNoStoreCall(t, store, "a bound outside the JSON years")
}

func TestDimensionalComponents_YearEdgeBoundsRoundTrip(t *testing.T) {
	store, router := dimsQueryRouter()
	for _, tc := range []struct {
		name, query string
		from, to    any
	}{
		{"the first representable instant behind an offset", "&from=0000-01-01T01:00:00%2B01:00", "0000-01-01T00:00:00Z", nil},
		{"the last representable instant", "&to=9999-12-31T23:59:59.999999999Z", nil, "9999-12-31T23:59:59.999999999Z"},
	} {
		w := dimsRequest(t, router, http.MethodGet, dimQueryPath+tc.query, dimsRootCookie(t), "", true)
		dimsExpect(t, w, http.StatusOK, tc.name)
		got := dimsJSON(t, w)
		dimsExpectField(t, got, "from", tc.from)
		dimsExpectField(t, got, "to", tc.to)
	}
	if len(store.queries) != 2 {
		t.Errorf("both edge windows must reach the store, got %d queries", len(store.queries))
	}
}

func TestDimensionalComponents_UnencodableStoredRowIs500(t *testing.T) {
	// A row admitted before the read-back rule existed: its instant has
	// no JSON form in UTC, whatever offset it was delivered with.
	beforeYearZero := time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Second)
	_, router := dimsQueryRouter(dimensions.Component{
		ComponentID: "comp-legacy", EventTime: beforeYearZero, EffectiveTime: beforeYearZero,
		Precision: dimensions.PrecisionUnknown, Lifecycle: dimensions.LifecycleProvisional})

	w := dimsRequest(t, router, http.MethodGet, dimQueryPath, dimsRootCookie(t), "", true)

	dimsExpect(t, w, http.StatusInternalServerError, "a page holding a row that cannot be encoded")
	dimsExpectField(t, dimsJSON(t, w), "error", "internal server error")
}

func TestDimensionalObservations_QuantityAndInstantsTravelByValue(t *testing.T) {
	var delivered []dimensions.Component
	_, router := dimsIngestRouter(func(c []dimensions.Component) (adminstore.DimensionalIngestResult, error) {
		delivered = c
		return dimsStampAll(c)
	})
	offset := strings.ReplaceAll(dimExact, `T10:15:30.123456789Z`, `T11:15:30.123456789+01:00`)
	spelled := strings.Replace(offset, `"quantity":"0.02"`, `"quantity":"0.0200"`, 1)

	dimsExpect(t, dimsDeliver(t, router, dimDeliverPath, `{"components":[`+spelled+`]}`), http.StatusOK, "a delivery spelled in another offset and decimal form")

	// The store receives the value, not the wire text: the quantity in
	// canonical decimal form and each instant whatever offset spelled it.
	want := time.Date(2026, 11, 24, 10, 15, 30, 123456789, time.UTC)
	got := delivered[0]
	if got.Quantity.String() != "0.02" {
		t.Errorf("the quantity must reach the store in canonical decimal text, got %s", got.Quantity)
	}
	if !got.EventTime.Equal(want) || !got.EffectiveTime.Equal(want) {
		t.Errorf("the instants must reach the store as the same instant, got %s and %s", got.EventTime, got.EffectiveTime)
	}
}

// dimsDelivery builds a delivery of n distinct exact components.
func dimsDelivery(n int) string {
	parts := make([]string, 0, n)
	for i := 0; i < n; i++ {
		one := strings.Replace(dimExact, `"event_id":"evt-1"`, fmt.Sprintf(`"event_id":"evt-%d"`, i), 1)
		parts = append(parts, strings.Replace(one, `"component_id":"comp-usd"`, fmt.Sprintf(`"component_id":"comp-%d"`, i), 1))
	}
	return `{"components":[` + strings.Join(parts, ",") + `]}`
}

func TestDimensionalBody_RefusesAKeyThatIsNotTheExactFieldName(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	meter := dimMeterBody[1 : len(dimMeterBody)-1]
	for _, tc := range []struct{ name, path, body, wantError string }{
		{"a top-level alias", dimRegisterPath, `{"Meter":"energy.grid","unit":"Wh","source_kind":"telemetry","source_ref":"node-meter","boundary":"measurement"}`, `is not the exact field name "meter"`},
		{"a nonzero version followed by its alias", dimRegisterPath, `{` + meter + `,"version":7,"VERSION":0}`, `is not the exact field name "version"`},
		{"an alias of the body tenant", dimDeliverPath, `{"Tenant_Id":"team-a","components":[` + dimObservation + `]}`, `is not the exact field name "tenant_id"`},
		{"an alias inside a component", dimDeliverPath, `{"components":[{"component_id":"c","Event_Id":"e"}]}`, `is not the exact field name "event_id"`},
		{"a known instant replaced under its alias", dimDeliverPath, `{"components":[` + dimExact[:len(dimExact)-1] + `,"EVENT_TIME":"2026-12-25T00:00:00Z"}]}`, `is not the exact field name "event_time"`},
		{"an alias inside bounds", dimDeliverPath, `{"components":[{"component_id":"c","bounds":{"LOWER":"1","UPPER":"2"}}]}`, `is not the exact field name "lower"`},
		{"an unknown field", dimRegisterPath, `{"meter":"energy.grid","unit":"Wh","source_kind":"telemetry","source_ref":"node-meter","boundary":"measurement","extra":true}`, `unknown JSON field "extra"`},
		// The CSV identity belongs to the import alone: a JSON delivery that
		// names it must not file its row under an external ID of its own.
		{"the CSV identity on a JSON delivery", dimDeliverPath, `{"components":[` + dimExact[:len(dimExact)-1] + `,"csv_external_id":"delivery-41"}]}`, `unknown JSON field "csv_external_id"`},
	} {
		w := dimsRequest(t, router, http.MethodPost, tc.path, dimsRootCookie(t), tc.body, true)
		dimsExpect(t, w, http.StatusBadRequest, tc.name)
		if want := strings.ReplaceAll(tc.wantError, `"`, `\"`); !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s must name the refused key, got %s, want %q", tc.name, w.Body.String(), tc.wantError)
		}
	}
	dimsExpectNoStoreCall(t, store, "a key that is not the exact field name")
}

func TestDimensionalObservations_ElementCapIsEnforcedBeforeTheTypedDecode(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	dimsExpect(t, dimsDeliver(t, router, dimDeliverPath, dimsDelivery(1000)), http.StatusOK, "1000 components")
	if n := len(store.deliveries); n != 1 || len(store.deliveries[0]) != 1000 {
		t.Fatalf("the capped delivery must reach the store once with 1000 components, got %d deliveries", n)
	}

	for name, body := range map[string]string{
		"1001 components": dimsDelivery(1001),
		"numbers, which the typed decode would refuse otherwise": `{"components":[` + strings.Repeat("1,", 1200) + `1]}`,
		"1001 components before a truncated element":             `{"components":[` + strings.Repeat(`{},`, 1000) + `{"component_id":`,
	} {
		w := dimsDeliver(t, router, dimDeliverPath, body)
		dimsExpect(t, w, http.StatusBadRequest, name)
		dimsExpectField(t, dimsJSON(t, w), "error", "at most 1000 components per delivery")
	}
	if len(store.deliveries) != 1 {
		t.Errorf("a delivery over the element cap must never reach the store, got %d deliveries", len(store.deliveries))
	}
}

func TestDimensionalObservations_CoverageMeterCapIsEnforcedBeforeTheStore(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	delivery := func(count int) string {
		names := make([]string, count)
		for i := range names {
			names[i] = fmt.Sprintf(`"m%04d"`, i)
		}
		corrected := strings.Replace(dimExact, `"lifecycle":"provisional"`,
			`"lifecycle":"corrected","coverage_meters":[`+strings.Join(names, ",")+`]`, 1)
		return `{"components":[` + corrected + `]}`
	}

	dimsExpect(t, dimsDeliver(t, router, dimDeliverPath, delivery(1000)), http.StatusOK, "a component with exactly 1000 coverage meters")
	if n := len(store.deliveries); n != 1 {
		t.Fatalf("the capped coverage list must reach the store once, got %d deliveries", n)
	}
	if got := store.deliveries[0][0].CoverageMeters; len(got) != 1000 || got[0] != "m0000" || got[999] != "m0999" {
		t.Errorf("1000 coverage meters must travel completely, got %d from %q to %q", len(got), got[0], got[len(got)-1])
	}

	w := dimsDeliver(t, router, dimDeliverPath, delivery(1001))
	dimsExpect(t, w, http.StatusBadRequest, "a component with 1001 coverage meters")
	dimsExpectField(t, dimsJSON(t, w), "error", "at most 1000 coverage_meters per component")
	if n := len(store.deliveries); n != 1 {
		t.Errorf("a delivery over the coverage meter cap must never reach the store, got %d deliveries", n)
	}
}

func TestDimensionalBody_DenseInLimitDeliveryIsWalkedToItsEnd(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	// 1000 components of about 935 bytes each: under the wire limit and
	// the element cap, with the refusal in the last one.
	padded := strings.Replace(dimExact, `"factor_version":"tariff-2026-11"`, `"factor_version":"`+strings.Repeat("f", 600)+`"`, 1)
	body := `{"components":[` + strings.Repeat(padded+",", 999) + padded[:len(padded)-1] + `,"Event_Id":"x"}]}`

	w := dimsDeliver(t, router, dimDeliverPath, body)

	dimsExpect(t, w, http.StatusBadRequest, "a dense in-limit delivery whose last component carries an alias")
	dimsExpectNoStoreCall(t, store, "a dense in-limit delivery")
}

func TestDimensionalBody_ElementCapHoldsBeforeAnyStructIsAllocated(t *testing.T) {
	_, router := dimsIngestRouter(nil)
	// About 349,000 empty objects fit under the 1 MiB wire limit; decoded
	// into the component struct they would take about 120 MiB.
	body := `{"components":[` + strings.Repeat(`{},`, 349000) + `}]}`

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	w := dimsDeliver(t, router, dimDeliverPath, body)
	runtime.ReadMemStats(&after)

	dimsExpect(t, w, http.StatusBadRequest, "an array far over the element cap")
	dimsExpectField(t, dimsJSON(t, w), "error", "at most 1000 components per delivery")
	// TotalAlloc only grows, so a collection during the request cannot
	// hide what was allocated.
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 32<<20 {
		t.Errorf("the delivery allocated %d bytes: the element cap must hold before the typed decode allocates one struct per element", grew)
	}
}

func TestDimensionalObservations_InstantsOutsideTheWireProfileAre400(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	const (
		tenDigits = `T10:15:30.1234567891Z`
	)
	for name, body := range map[string]string{
		"event_time with a tenth fraction digit":     `{"components":[` + strings.Replace(dimExact, `"event_time":"2026-11-24T10:15:30.123456789Z"`, `"event_time":"2026-11-24`+tenDigits+`"`, 1) + `]}`,
		"effective_time with a tenth fraction digit": `{"components":[` + strings.Replace(dimExact, `"effective_time":"2026-11-24T10:15:30.123456789Z"`, `"effective_time":"2026-11-24`+tenDigits+`"`, 1) + `]}`,
		"event_time with an offset hour of 24":       `{"components":[` + strings.Replace(dimExact, `"event_time":"2026-11-24T10:15:30.123456789Z"`, `"event_time":"2026-11-24T11:15:30.123456789+24:00"`, 1) + `]}`,
		"effective_time with a lowercase t":          `{"components":[` + strings.Replace(dimExact, `"effective_time":"2026-11-24T10:15:30.123456789Z"`, `"effective_time":"2026-11-24t10:15:30.123456789Z"`, 1) + `]}`,
	} {
		w := dimsDeliver(t, router, dimDeliverPath, body)
		dimsExpect(t, w, http.StatusBadRequest, name)
		if !strings.Contains(w.Body.String(), "must be an RFC3339 timestamp") {
			t.Errorf("%s must name the refused instant, got %s", name, w.Body.String())
		}
	}
	// Two instants that differ only beyond the ninth digit are both
	// refused, so they can never be filed as one replay.
	if len(store.deliveries) != 0 {
		t.Errorf("a delivery outside the wire profile must never reach the store, got %d deliveries", len(store.deliveries))
	}

	nine := strings.ReplaceAll(dimExact, `.123456789Z`, `.000000001Z`)
	dimsExpect(t, dimsDeliver(t, router, dimDeliverPath, `{"components":[`+nine+`]}`), http.StatusOK, "nine fraction digits in both instants")
	if len(store.deliveries) != 1 || !store.deliveries[0][0].EventTime.Equal(time.Date(2026, 11, 24, 10, 15, 30, 1, time.UTC)) {
		t.Errorf("nine fraction digits must travel exactly, got %+v", store.deliveries)
	}
}

func TestDimensionalObservations_RejectsWrongShapesBeforeTheStore(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	for name, body := range map[string]string{
		"object instead of instant string":        `{"components":[{"event_time":{}}]}`,
		"nested array instead of coverage string": `{"components":[{"coverage_meters":[[[[[[[[[0]]]]]]]]]}]}`,
		"object instead of quantity string":       `{"components":[` + strings.Replace(dimExact, `"quantity":"0.02"`, `"quantity":{}`, 1) + `]}`,
		"array instead of bounds.lower string":    `{"components":[` + strings.Replace(dimExact, `"source_kind":"gateway"`, `"bounds":{"lower":[],"upper":"0.03"},"source_kind":"gateway"`, 1) + `]}`,
		"object instead of bounds.upper string":   `{"components":[` + strings.Replace(dimExact, `"source_kind":"gateway"`, `"bounds":{"lower":"0.01","upper":{}},"source_kind":"gateway"`, 1) + `]}`,
	} {
		dimsExpect(t, dimsDeliver(t, router, dimDeliverPath, body), http.StatusBadRequest, name)
	}
	if len(store.deliveries) != 0 {
		t.Fatalf("malformed container shapes reached the dimensional store: %d deliveries", len(store.deliveries))
	}
}

func dimsValidatingIngestRouter() (*dimensionsStore, http.Handler) {
	store, router := dimsIngestRouter(nil)
	store.ingestVerdict = func(components []dimensions.Component) (adminstore.DimensionalIngestResult, error) {
		for i := range components {
			if err := components[i].Validate(); err != nil {
				return adminstore.DimensionalIngestResult{}, err
			}
		}
		return adminstore.DimensionalIngestResult{Received: len(components), Stored: len(components)}, nil
	}
	return store, router
}

func TestDimensionalObservations_NullOptionalDecimalsAreAbsent(t *testing.T) {
	store, router := dimsValidatingIngestRouter()
	nullAbsent := strings.Replace(dimObservation, `"precision":"unknown"`, `"precision":"unknown","quantity":null,"bounds":null`, 1)
	dimsExpect(t, dimsDeliver(t, router, dimDeliverPath, `{"components":[`+nullAbsent+`]}`), http.StatusOK, "null optional decimal fields are absent")
	if len(store.deliveries) != 1 || len(store.deliveries[0]) != 1 {
		t.Fatalf("null optional decimal values must reach the store once, got %+v", store.deliveries)
	}
	if got := store.deliveries[0][0]; got.Quantity != nil || got.Bounds != nil {
		t.Errorf("null quantity/bounds must decode as absence, got quantity=%v bounds=%+v", got.Quantity, got.Bounds)
	}
}

func TestDimensionalObservations_QuotedZeroDecimalIsPresent(t *testing.T) {
	store, router := dimsValidatingIngestRouter()
	zeroQuantity := strings.Replace(dimExact, `"quantity":"0.02"`, `"quantity":"0"`, 1)
	zeroQuantity = strings.Replace(zeroQuantity, `"event_id":"evt-1"`, `"event_id":"evt-zero"`, 1)
	dimsExpect(t, dimsDeliver(t, router, dimDeliverPath, `{"components":[`+zeroQuantity+`]}`), http.StatusOK, "quoted zero quantity is valid")
	if len(store.deliveries) != 1 || len(store.deliveries[0]) != 1 {
		t.Fatalf("quoted zero quantity must reach the validator once, got %+v", store.deliveries)
	}
	if got := store.deliveries[0][0].Quantity; got == nil || got.String() != "0" {
		t.Errorf("quoted zero is a present exact decimal, got %v", got)
	}
	zeroBound := strings.Replace(dimExact,
		`"precision":"exact"`, `"precision":"estimated"`, 1)
	zeroBound = strings.Replace(zeroBound, `"source_kind":"gateway"`,
		`"bounds":{"lower":"0","upper":"1"},"source_kind":"gateway"`, 1)
	zeroBound = strings.Replace(zeroBound, `"event_id":"evt-1"`, `"event_id":"evt-bound-zero"`, 1)
	dimsExpect(t, dimsDeliver(t, router, dimDeliverPath, `{"components":[`+zeroBound+`]}`), http.StatusOK, "quoted zero lower bound is present")
	if len(store.deliveries) != 2 || len(store.deliveries[1]) != 1 {
		t.Fatalf("quoted zero bound must reach the validator, got %+v", store.deliveries)
	}
	if got := store.deliveries[1][0].Bounds; got == nil || got.Lower == nil || got.Lower.String() != "0" {
		t.Errorf("quoted zero lower bound must stay distinct from null, got %+v", got)
	}
}

func TestDimensionalObservations_NullBoundMeansAbsentAndIncomplete(t *testing.T) {
	store, router := dimsValidatingIngestRouter()
	for i, tc := range []struct{ name, bounds string }{
		{"lower", `{"lower":null,"upper":"1"}`},
		{"upper", `{"lower":"0","upper":null}`},
	} {
		body := strings.Replace(dimExact,
			`"precision":"exact"`,
			`"precision":"estimated","bounds":`+tc.bounds, 1)
		body = strings.Replace(body, `"event_id":"evt-1"`, `"event_id":"evt-bound-`+tc.name+`-null"`, 1)
		response := dimsDeliver(t, router, dimDeliverPath, `{"components":[`+body+`]}`)
		expectNullBoundRefusal(t, response, tc.name)
		if len(store.deliveries) <= i || len(store.deliveries[i]) != 1 {
			t.Fatalf("validation store did not record null bounds.%s", tc.name)
		}
		got := store.deliveries[i][0].Bounds
		if got == nil || (tc.name == "lower" && got.Lower != nil) || (tc.name == "upper" && got.Upper != nil) {
			t.Errorf("null bounds.%s must decode as an absent endpoint, got %+v", tc.name, got)
		}
	}
	if len(store.deliveries) != 2 {
		t.Errorf("validation store calls = %d, want two rejected bound deliveries", len(store.deliveries))
	}
}

func expectNullBoundRefusal(t *testing.T, response *httptest.ResponseRecorder, name string) {
	t.Helper()
	dimsExpect(t, response, http.StatusBadRequest, "null bounds."+name+" is absent, not decimal zero")
	if !strings.Contains(response.Body.String(), "bounds require both lower and upper") {
		t.Errorf("null bounds.%s must be refused as an incomplete pair, got %s", name, response.Body.String())
	}
}

func TestDimensionalObservations_DecodesEscapedInstantsAndRefusesZero(t *testing.T) {
	store, router := dimsIngestRouter(nil)
	for _, field := range []string{"event_time", "effective_time"} {
		body := strings.Replace(dimExact,
			`"`+field+`":"2026-11-24T10:15:30.123456789Z"`,
			`"`+field+`":"2026-11-24\u005410:15:30.123456789Z"`, 1)
		dimsExpect(t, dimsDeliver(t, router, dimDeliverPath, `{"components":[`+body+`]}`), http.StatusOK, "escaped equivalent "+field)
	}
	want := time.Date(2026, 11, 24, 10, 15, 30, 123456789, time.UTC)
	if len(store.deliveries) != 2 {
		t.Fatalf("both escaped timestamp spellings must reach the store, got %d deliveries", len(store.deliveries))
	}
	for i, delivery := range store.deliveries {
		if len(delivery) != 1 || !delivery[0].EventTime.Equal(want) || !delivery[0].EffectiveTime.Equal(want) {
			t.Errorf("escaped timestamp delivery %d was not decoded to the original instant: %+v", i, delivery)
		}
	}

	for _, field := range []string{"event_time", "effective_time"} {
		body := strings.Replace(dimExact,
			`"`+field+`":"2026-11-24T10:15:30.123456789Z"`,
			`"`+field+`":"0001-01-01T00:00:00Z"`, 1)
		response := dimsDeliver(t, router, dimDeliverPath, `{"components":[`+body+`]}`)
		dimsExpect(t, response, http.StatusBadRequest, "zero "+field)
		if !strings.Contains(response.Body.String(), "must not be 0001-01-01T00:00:00Z: Go's zero time means unset") {
			t.Errorf("zero %s refusal must name the unset Go zero time, got %s", field, response.Body.String())
		}
	}
	if len(store.deliveries) != 2 {
		t.Errorf("zero event_time/effective_time must not reach the store, got %d deliveries", len(store.deliveries))
	}
}

func TestDimensionalComponents_OutOfRangeOffsetIs400(t *testing.T) {
	store, router := dimsQueryRouter()
	for _, bad := range []string{"&from=2026-11-24T00:00:00%2B24:00", "&to=2026-11-24T00:00:00-24:00", "&from=2026-11-24T00:00:00%2B01:60", "&to=2026-11-24T00:00:00-23:60"} {
		dimsExpectStatus(t, router, http.MethodGet, dimQueryPath+bad, dimsRootCookie(t), "", true, http.StatusBadRequest, bad)
	}
	dimsExpectNoStoreCall(t, store, "an out-of-range offset")

	// The widest valid offsets reach the store as their instants.
	dimsExpect(t, dimsRequest(t, router, http.MethodGet, dimQueryPath+"&from=2026-11-24T00:00:00%2B14:00&to=2026-11-24T00:00:00-12:00",
		dimsRootCookie(t), "", true), http.StatusOK, "the widest valid offsets")
	if len(store.queries) != 1 {
		t.Fatalf("a valid offset must reach the store once, got %d queries", len(store.queries))
	}
	q := store.queries[0]
	if !q.From.Equal(time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)) || !q.To.Equal(time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("valid offsets must reach the store as their instants, got %s .. %s", q.From, q.To)
	}
}

func TestDimensionalRoutes_EveryAcceptedOrgSpellingIsOneIdentity(t *testing.T) {
	store := newDimensionsStore(map[string]adminstore.OrgRole{dimOwnOrg: adminstore.RoleOrgAdmin})
	router := dimsRouter(store)
	adminCookie := makeSessionCookie(t, "admin@x.test", false, orgRoutingSecret)
	bare := strings.ToUpper(strings.ReplaceAll(dimOwnOrg, "-", ""))
	for i, spelling := range []string{dimOwnOrg, strings.ToUpper(dimOwnOrg), "{" + dimOwnOrg + "}", "urn:uuid:" + dimOwnOrg, bare} {
		path := "/api/admin/meters?org_id=" + spelling
		// The first registration stores version 1; every later spelling
		// repeats the same definition and replays it.
		want := http.StatusOK
		if i == 0 {
			want = http.StatusCreated
		}
		dimsExpect(t, dimsRequest(t, router, http.MethodPost, path, adminCookie, dimMeterBody, true), want, "register "+spelling)
		dimsExpect(t, dimsRequest(t, router, http.MethodGet, path, adminCookie, "", true), http.StatusOK, "list "+spelling)
	}
	for _, call := range []struct {
		what string
		orgs []string
	}{{"registration", store.registerOrgs}, {"list", store.listed}} {
		for _, org := range call.orgs {
			if org != dimOwnOrg {
				t.Errorf("%s must reach the store under the canonical org id, got %q in %v", call.what, org, call.orgs)
			}
		}
		if len(call.orgs) != 5 {
			t.Errorf("%s must reach the store once per spelling, got %d", call.what, len(call.orgs))
		}
	}
}
