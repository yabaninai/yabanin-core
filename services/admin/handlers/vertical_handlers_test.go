package handlers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	adminstore "github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/services/admin/handlers"
)

// TestVerticalHandlers_List_NoOrgID verifies 400 when org_id is missing.
func TestVerticalHandlers_List_NoOrgID(t *testing.T) {
	vh := handlers.NewVerticalHandlers(nil, nil)
	rw := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	req = req.WithContext(req.Context()) // chi needs route context for URLParam

	// Without URL param (empty), List returns 400.
	vh.List(rw, req)
	if rw.Code != http.StatusBadRequest {
		t.Errorf("List without org_id returned %d, want 400", rw.Code)
	}
}

// TestVerticalHandlers_List_WithOrgID verifies 200 with valid org.
func TestVerticalHandlers_List_WithOrgID(t *testing.T) {
	vh := handlers.NewVerticalHandlers(nil, nil)
	_ = vh // ensure handler is constructed

	router := chi.NewRouter()
	router.Get("/api/organizations/{orgID}/verticals", vh.List)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/organizations/org-123/verticals", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("List returned %d, want 200", w.Code)
	}

	var result map[string]any
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatalf("decode error: %v", err)
	}

	if result["org_id"] != "org-123" {
		t.Errorf("org_id = %v, want org-123", result["org_id"])
	}
	if verticals, ok := result["verticals"].([]any); !ok || len(verticals) != 0 {
		t.Error("expected empty verticals list")
	}
}

// TestVerticalHandlers_List_LegacyMount keeps the {id} spelling the handler
// read before the published routes bound {orgID}.
func TestVerticalHandlers_List_LegacyMount(t *testing.T) {
	vh := handlers.NewVerticalHandlers(nil, nil)
	router := chi.NewRouter()
	router.Get("/api/organizations/{id}/verticals", vh.List)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/organizations/org-123/verticals", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("List returned %d, want 200: %s", w.Code, w.Body.String())
	}
	assertEmptyVerticalList(t, w.Body.Bytes(), "org-123")
}

// TestVerticalHandlers_Enable_InvalidVertical verifies 400 for unknown vertical
// on either org parameter spelling: the legacy mount acknowledges allowlisted
// names only.
func TestVerticalHandlers_Enable_InvalidVertical(t *testing.T) {
	for _, param := range []string{"orgID", "id"} {
		t.Run(param, func(t *testing.T) {
			vh := handlers.NewVerticalHandlers(nil, nil)
			router := chi.NewRouter()
			router.Post("/api/organizations/{"+param+"}/verticals/{vertical}", vh.Enable)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/organizations/org-123/verticals/unknown", strings.NewReader("{}"))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != http.StatusBadRequest {
				t.Errorf("Enable invalid vertical returned %d, want 400", w.Code)
			}
			var refusal struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
				t.Fatalf("decode refusal: %v", err)
			}
			if refusal.Error != `invalid vertical "unknown"` {
				t.Errorf("refusal = %q, want the invalid-name error", refusal.Error)
			}
		})
	}
}

// TestVerticalHandlers_Enable_Valid verifies the experimental inactive
// answer for the vertical that has an activation answer.
func TestVerticalHandlers_Enable_Valid(t *testing.T) {
	vh := handlers.NewVerticalHandlers(nil, nil)
	router := chi.NewRouter()
	router.Post("/api/organizations/{orgID}/verticals/{vertical}", vh.Enable)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/organizations/org-123/verticals/carbon", strings.NewReader(`{"config":{}}`))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Enable returned %d, want 200", w.Code)
	}
	assertExperimentalInactive(t, w.Body.Bytes(), "org-123")
}

// TestVerticalHandlers_Enable_NotAvailable verifies that a known vertical
// without an activation answer is refused as unavailable by name, an error
// distinct from the unknown-name one.
func TestVerticalHandlers_Enable_NotAvailable(t *testing.T) {
	vh := handlers.NewVerticalHandlers(nil, nil)
	router := chi.NewRouter()
	router.Post("/api/organizations/{orgID}/verticals/{vertical}", vh.Enable)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/organizations/org-123/verticals/halal", strings.NewReader(`{"config":{}}`))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("Enable halal returned %d, want 400", w.Code)
	}
	var refusal struct {
		Error   string          `json:"error"`
		Enabled json.RawMessage `json:"enabled"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("decode refusal: %v", err)
	}
	if refusal.Error != `vertical "halal" is not available for activation` {
		t.Errorf("refusal = %q, want the not-available reason", refusal.Error)
	}
	if len(refusal.Enabled) != 0 {
		t.Errorf("refusal must not carry an enabled member: %s", w.Body.String())
	}
}

// TestVerticalHandlers_Enable_LegacyMountAcknowledged keeps the {id} mount's
// acknowledgement for the non-carbon names (docs/verticals/halal.md); carbon
// answers with its experimental status on every mount.
func TestVerticalHandlers_Enable_LegacyMountAcknowledged(t *testing.T) {
	vh := handlers.NewVerticalHandlers(nil, nil)
	router := chi.NewRouter()
	router.Post("/api/organizations/{id}/verticals/{vertical}", vh.Enable)

	for _, name := range append([]string{"carbon"}, nonCarbonVerticals...) {
		t.Run(name, func(t *testing.T) {
			path := "/api/organizations/org-123/verticals/" + name
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(`{"config":{"tier":"basic"}}`))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("legacy enable of %s returned %d, want 200: %s", name, w.Code, w.Body.String())
			}
			if name == "carbon" {
				assertExperimentalInactive(t, w.Body.Bytes(), "org-123")
				return
			}
			assertAcknowledged(t, w.Body.Bytes(), name)
		})
	}
}

// TestVerticalHandlers_Disable verifies 200 with valid response.
func TestVerticalHandlers_Disable(t *testing.T) {
	vh := handlers.NewVerticalHandlers(nil, nil)
	router := chi.NewRouter()
	router.Delete("/api/organizations/{id}/verticals/{vertical}", vh.Disable)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/api/organizations/org-123/verticals/carbon", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("Disable returned %d, want 200", w.Code)
	}

	var result map[string]any
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatalf("decode error: %v", err)
	}

	if result["vertical"] != "carbon" {
		t.Errorf("vertical = %v, want carbon", result["vertical"])
	}
	if enabled, ok := result["enabled"].(bool); !ok || enabled {
		t.Error("expected enabled=false")
	}
}

const verticalOrg = "org-carbon"

var nonCarbonVerticals = []string{"halal", "healthcare", "finance", "defense", "education", "legal", "retail"}

// verticalSpyStore is the store both the admin router and the vertical
// handlers are given. Satisfying AuditJournalStore routes the audit journal
// calls (direct insert, outbox enqueue) into writes; no other store method
// is observed.
type verticalSpyStore struct {
	*stubStore
	writes []string
}

func (s *verticalSpyStore) record(kind, action, resource string) {
	s.writes = append(s.writes, kind+" "+action+" "+resource)
}

func (s *verticalSpyStore) InsertAuditLog(_ context.Context, _, action, resource, _, _, _, _ string) error {
	s.record("InsertAuditLog", action, resource)
	return nil
}

func (s *verticalSpyStore) InsertAuditLogEntry(_ context.Context, rec adminstore.AuditLogEntryRecord) error {
	s.record("InsertAuditLogEntry", rec.Action, rec.Resource)
	return nil
}

func (s *verticalSpyStore) EnqueueAuditOutbox(_ context.Context, rec adminstore.AuditLogEntryRecord) error {
	s.record("EnqueueAuditOutbox", rec.Action, rec.Resource)
	return nil
}

func (s *verticalSpyStore) ListAuditLogEntries(context.Context, adminstore.AuditLogQuery) ([]adminstore.AuditLogEntry, int64, int64, error) {
	return nil, 0, 0, nil
}

func (s *verticalSpyStore) DrainAuditOutbox(context.Context, int) (int, error) { return 0, nil }

// verticalRouter mounts the vertical handlers on the real admin router with
// the production wiring (services/run/admin.go) and returns the store both
// were given.
func verticalRouter(t *testing.T) (http.Handler, *verticalSpyStore) {
	t.Helper()
	store := &verticalSpyStore{stubStore: &stubStore{}}
	h := handlers.New(store, keyHashSecret, "localhost", nil)
	h.SetVerticalHandlers(handlers.NewVerticalHandlers(store, nil))
	t.Cleanup(h.Stop)
	return h.SetupRouter(), store
}

// verticalRequest carries the fixture session ("" = anonymous), the
// double-submit CSRF pair mutations require and the org scope header.
func verticalRequest(t *testing.T, method, path, body, session string) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if session != "" {
		req.AddCookie(testCookie("yabanin_admin_session", session))
		req.AddCookie(testCookie("yabanin_csrf_token", keyHashCSRF))
		req.Header.Set("X-CSRF-Token", keyHashCSRF)
	}
	req.Header.Set(handlers.OrgHeader, verticalOrg)
	return req
}

func verticalDo(t *testing.T, router http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// assertNoJournalWrite fails if a request reached an audit journal method
// of the store. Only journal calls are observed: not other store methods,
// and not what a real database would show.
func assertNoJournalWrite(t *testing.T, store *verticalSpyStore) {
	t.Helper()
	if len(store.writes) != 0 {
		t.Fatalf("a vertical answer reached the audit journal %v, want no journal write", store.writes)
	}
}

// assertExperimentalInactive decodes the flags as *bool so a missing or
// null member cannot pass as an explicit false.
func assertExperimentalInactive(t *testing.T, body []byte, org string) {
	t.Helper()
	var answer struct {
		OrgID     string `json:"org_id"`
		Vertical  string `json:"vertical"`
		Status    string `json:"status"`
		Enabled   *bool  `json:"enabled"`
		Persisted *bool  `json:"persisted"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		t.Fatalf("decode enable answer: %v", err)
	}
	if answer.OrgID != org || answer.Vertical != "carbon" {
		t.Errorf("enable answer addresses %q/%q, want %q/carbon", answer.OrgID, answer.Vertical, org)
	}
	if answer.Status != "experimental" {
		t.Errorf("status = %q, want experimental", answer.Status)
	}
	for name, flag := range map[string]*bool{"enabled": answer.Enabled, "persisted": answer.Persisted} {
		if flag == nil || *flag {
			t.Errorf("%s must be an explicit false (present=%v)", name, flag != nil)
		}
	}
}

// assertEmptyVerticalList compares the raw member so null or a missing
// member cannot pass as the literal empty array.
func assertEmptyVerticalList(t *testing.T, body []byte, org string) {
	t.Helper()
	var answer struct {
		OrgID     string          `json:"org_id"`
		Verticals json.RawMessage `json:"verticals"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		t.Fatalf("decode list answer: %v", err)
	}
	if answer.OrgID != org {
		t.Errorf("list answer addresses %q, want %q", answer.OrgID, org)
	}
	if got := strings.TrimSpace(string(answer.Verticals)); got != "[]" {
		t.Errorf("verticals = %s, want the literal empty array []", got)
	}
}

// assertAcknowledged decodes enabled as *bool so a missing or null member
// cannot pass as an explicit true.
func assertAcknowledged(t *testing.T, body []byte, vertical string) {
	t.Helper()
	var answer struct {
		OrgID    string         `json:"org_id"`
		Vertical string         `json:"vertical"`
		Enabled  *bool          `json:"enabled"`
		Config   map[string]any `json:"config"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		t.Fatalf("decode enable answer: %v", err)
	}
	if answer.OrgID != "org-123" || answer.Vertical != vertical {
		t.Errorf("enable answer addresses %q/%q, want org-123/%q", answer.OrgID, answer.Vertical, vertical)
	}
	if answer.Enabled == nil || !*answer.Enabled {
		t.Errorf("enabled must be an explicit true (present=%v)", answer.Enabled != nil)
	}
	if answer.Config["tier"] != "basic" {
		t.Errorf("config = %v, want the submitted config echoed", answer.Config)
	}
}

func marketplaceEntry(t *testing.T, body io.Reader, id string) map[string]any {
	t.Helper()
	var result map[string]any
	if err := json.NewDecoder(body).Decode(&result); err != nil {
		t.Fatalf("decode marketplace error: %v", err)
	}
	entries, ok := result["verticals"].([]any)
	if !ok {
		t.Fatalf("verticals list missing or wrong type: %T", result["verticals"])
	}
	for _, e := range entries {
		entry, ok := e.(map[string]any)
		if ok && entry["id"] == id {
			return entry
		}
	}
	t.Fatalf("marketplace entry %q not found", id)
	return nil
}

// assertHonestCopy checks the documented library wording (docs/verticals/
// carbon.md): estimates from an in-memory library, denied as a verified
// inventory, naming no compliance regime and no enforcement.
func assertHonestCopy(t *testing.T, what, copy string) {
	t.Helper()
	lower := strings.ToLower(copy)
	for _, banned := range []string{"brsr", "csrd", "enforc"} {
		if strings.Contains(lower, banned) {
			t.Errorf("%s must not mention %q: %q", what, banned, copy)
		}
	}
	if !strings.Contains(lower, "estimat") {
		t.Errorf("%s must state estimates: %q", what, copy)
	}
	if !strings.Contains(lower, "in-memory") {
		t.Errorf("%s must state the in-memory library: %q", what, copy)
	}
	if !strings.Contains(lower, "not a verified emissions inventory") {
		t.Errorf("%s must deny being a verified emissions inventory: %q", what, copy)
	}
}

// TestVerticalHandlers_Enable_CarbonExperimentalStatus drives the published
// {orgID} routes through the real router; only a root session with the CSRF
// pair obtains the carbon status (docs/verticals/carbon.md).
func TestVerticalHandlers_Enable_CarbonExperimentalStatus(t *testing.T) {
	router, store := verticalRouter(t)
	root := makeSessionCookie(t, "root@x.test", true, keyHashSecret)
	enablePath := "/api/organizations/" + verticalOrg + "/verticals/carbon"
	listPath := "/api/organizations/" + verticalOrg + "/verticals"

	w := verticalDo(t, router, verticalRequest(t, http.MethodPost, enablePath, `{"config":{}}`, root))
	if w.Code != http.StatusOK {
		t.Fatalf("mounted enable returned %d, want 200: %s", w.Code, w.Body.String())
	}
	assertExperimentalInactive(t, w.Body.Bytes(), verticalOrg)
	assertNoJournalWrite(t, store)

	w = verticalDo(t, router, verticalRequest(t, http.MethodGet, listPath, "", root))
	if w.Code != http.StatusOK {
		t.Fatalf("mounted list returned %d, want 200: %s", w.Code, w.Body.String())
	}
	assertEmptyVerticalList(t, w.Body.Bytes(), verticalOrg)
	assertNoJournalWrite(t, store)

	bare := httptest.NewRequestWithContext(t.Context(), http.MethodPost, enablePath, strings.NewReader(`{"config":{}}`))
	bare.AddCookie(testCookie("yabanin_admin_session", root))
	bare.Header.Set(handlers.OrgHeader, verticalOrg)
	refusals := []struct {
		name string
		w    *httptest.ResponseRecorder
		want int
	}{
		{"anonymous enable", verticalDo(t, router, verticalRequest(t, http.MethodPost, enablePath, `{"config":{}}`, "")), http.StatusUnauthorized},
		{"anonymous list", verticalDo(t, router, verticalRequest(t, http.MethodGet, listPath, "", "")), http.StatusUnauthorized},
		{"non-root enable", verticalDo(t, router, verticalRequest(t, http.MethodPost, enablePath, `{"config":{}}`, makeSessionCookie(t, "admin@x.test", false, keyHashSecret))), http.StatusForbidden},
		{"CSRF-less root enable", verticalDo(t, router, bare), http.StatusForbidden},
	}
	for _, refusal := range refusals {
		if refusal.w.Code != refusal.want {
			t.Errorf("%s returned %d, want %d: %s", refusal.name, refusal.w.Code, refusal.want, refusal.w.Body.String())
		}
		if strings.Contains(refusal.w.Body.String(), "experimental") {
			t.Errorf("%s reported the experimental status: %s", refusal.name, refusal.w.Body.String())
		}
	}
}

// TestVerticalHandlers_Enable_NonCarbonNotEnabledOnMountedRoutes drives every
// other allowlisted vertical name through the real router as a root session;
// each must be refused and leave the organization's list empty.
func TestVerticalHandlers_Enable_NonCarbonNotEnabledOnMountedRoutes(t *testing.T) {
	router, store := verticalRouter(t)
	root := makeSessionCookie(t, "root@x.test", true, keyHashSecret)

	for _, name := range nonCarbonVerticals {
		t.Run(name, func(t *testing.T) {
			assertRefusedOnMountedRoutes(t, router, store, root, name)
		})
	}
}

func assertRefusedOnMountedRoutes(t *testing.T, router http.Handler, store *verticalSpyStore, root, name string) {
	t.Helper()
	base := "/api/organizations/" + verticalOrg + "/verticals"

	w := verticalDo(t, router, verticalRequest(t, http.MethodPost, base+"/"+name, `{"config":{}}`, root))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("mounted enable of %s returned %d, want 400: %s", name, w.Code, w.Body.String())
	}
	var refusal struct {
		Error   string          `json:"error"`
		Enabled json.RawMessage `json:"enabled"`
		Status  json.RawMessage `json:"status"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("decode refusal of %s: %v", name, err)
	}
	if want := fmt.Sprintf("vertical %q is not available for activation", name); refusal.Error != want {
		t.Errorf("refusal of %s = %q, want the not-available reason %q", name, refusal.Error, want)
	}
	if len(refusal.Enabled) != 0 || len(refusal.Status) != 0 {
		t.Errorf("refusal of %s must not answer enabled or status members: %s", name, w.Body.String())
	}

	w = verticalDo(t, router, verticalRequest(t, http.MethodGet, base, "", root))
	if w.Code != http.StatusOK {
		t.Fatalf("mounted list after %s returned %d, want 200: %s", name, w.Code, w.Body.String())
	}
	assertEmptyVerticalList(t, w.Body.Bytes(), verticalOrg)
	assertNoJournalWrite(t, store)
}

// TestVerticalHandlers_MountedAnswersAddressPathOrg drives the published
// routes as a root session whose scope header names another organization:
// for root the header is only an audit hint (OrgScopeMiddleware), so each
// answer must address the organization the route bound.
func TestVerticalHandlers_MountedAnswersAddressPathOrg(t *testing.T) {
	router, store := verticalRouter(t)
	root := makeSessionCookie(t, "root@x.test", true, keyHashSecret)
	base := "/api/organizations/" + verticalOrg + "/verticals"
	const hint = "org-scope-hint"

	enable := verticalRequest(t, http.MethodPost, base+"/carbon", `{"config":{}}`, root)
	enable.Header.Set(handlers.OrgHeader, hint)
	w := verticalDo(t, router, enable)
	if w.Code != http.StatusOK {
		t.Fatalf("mounted enable with a distinct scope hint returned %d, want 200: %s", w.Code, w.Body.String())
	}
	assertExperimentalInactive(t, w.Body.Bytes(), verticalOrg)

	list := verticalRequest(t, http.MethodGet, base, "", root)
	list.Header.Set(handlers.OrgHeader, hint)
	w = verticalDo(t, router, list)
	if w.Code != http.StatusOK {
		t.Fatalf("mounted list with a distinct scope hint returned %d, want 200: %s", w.Code, w.Body.String())
	}
	assertEmptyVerticalList(t, w.Body.Bytes(), verticalOrg)
	assertNoJournalWrite(t, store)
}

// TestVerticalHandlers_ListMarketplace_CarbonDescriptionNoComplianceClaim
// pins the marketplace copy to the documented library status.
func TestVerticalHandlers_ListMarketplace_CarbonDescriptionNoComplianceClaim(t *testing.T) {
	vh := handlers.NewVerticalHandlers(nil, nil)
	router := chi.NewRouter()
	router.Get("/api/verticals/marketplace", vh.ListMarketplace)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/verticals/marketplace", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("ListMarketplace returned %d, want 200", w.Code)
	}

	entry := marketplaceEntry(t, w.Body, "carbon_brsr")
	desc, ok := entry["description"].(string)
	if !ok || desc == "" {
		t.Fatalf("carbon_brsr description missing: %v", entry["description"])
	}
	assertHonestCopy(t, "marketplace carbon description", desc)
}

// TestVerticalHandlers_ListMarketplace verifies 200 and pack count.
func TestVerticalHandlers_ListMarketplace(t *testing.T) {
	vh := handlers.NewVerticalHandlers(nil, nil)
	router := chi.NewRouter()
	router.Get("/api/verticals/marketplace", vh.ListMarketplace)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/verticals/marketplace", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("ListMarketplace returned %d, want 200", w.Code)
	}

	var result map[string]any
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil {
		t.Fatalf("decode error: %v", err)
	}

	verticals := result["verticals"].([]any)
	if len(verticals) != 5 {
		t.Errorf("got %d verticals, want 5", len(verticals))
	}
}
