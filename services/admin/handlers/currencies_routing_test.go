package handlers_test

// Routing contract, asserted through the FULL SetupRouter
// (session auth + CSRF chain, exactly like the neighboring mounts; the
// handler-level matrices live in currencies_handlers_test.go). The gates
// live in the handlers, so the matrix runs on plain session cookies:
//
//	anon                          → 401 on every route (session boundary)
//	POST without the CSRF pair    → 403 at the middleware, root or not
//	root + CSRF pair              → the handler runs (400/422/200 by body)
//	reader + analytics.read       → 200 units spend
//	reader on budgets/ledger      → 403 (budgets.manage is not held)
//	non-member                    → 404 (the org stays invisible)
//	store without the capability  → 501 (never a silent empty payload)

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/services/admin/handlers"
	"github.com/stretchr/testify/require"
)

const currenciesRoutingOwnOrg = "org-cur"

// currenciesRoutingStore is the stubStore surface plus the membership lookup
// and the three currencies capabilities (roles key on org id, exactly like
// GetUserOrgRoles' org→role contract).
type currenciesRoutingStore struct {
	stubStore
	roles  map[string]adminstore.OrgRole
	rollup *adminstore.UnitSpendRollup
}

func (s *currenciesRoutingStore) GetUserOrgRoles(_ context.Context, _ string) (map[string]adminstore.OrgRole, error) {
	return s.roles, nil
}

func (s *currenciesRoutingStore) GetUnitSpendRollup(_ context.Context, orgID string, _, _ time.Time) (*adminstore.UnitSpendRollup, error) {
	if s.rollup != nil {
		return s.rollup, nil
	}
	return &adminstore.UnitSpendRollup{OrgID: orgID, CreditsScale: adminstore.WalletUnitScale}, nil
}

func (s *currenciesRoutingStore) GetBudgetCapsStatus(_ context.Context, orgID string, _ *float64) (*adminstore.BudgetCapsStatus, error) {
	return &adminstore.BudgetCapsStatus{OrgID: orgID, CreditsScale: adminstore.WalletUnitScale}, nil
}

func (s *currenciesRoutingStore) GetCreditsLedgerView(_ context.Context, orgID string, _ int) (*adminstore.CreditsLedgerView, error) {
	return &adminstore.CreditsLedgerView{OrgID: orgID, CreditsScale: adminstore.WalletUnitScale}, nil
}

// currenciesRoutingNoCapsStore predates the currencies program: no
// capabilities, only the membership lookup — the 501 probe identity.
type currenciesRoutingNoCapsStore struct {
	stubStore
}

func (s *currenciesRoutingNoCapsStore) GetUserOrgRoles(_ context.Context, _ string) (map[string]adminstore.OrgRole, error) {
	return map[string]adminstore.OrgRole{}, nil
}

// currenciesRoutingRequest runs one request through the router with the
// session + CSRF double-submit pair (GETs ignore the CSRF token, like the
// middleware).
func currenciesRoutingRequest(t *testing.T, router http.Handler, method, path, cookie, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != "" {
		req.AddCookie(testCookie("yabanin_admin_session", cookie))
		req.AddCookie(testCookie("yabanin_csrf_token", orgRoutingCSRF))
		req.Header.Set("X-CSRF-Token", orgRoutingCSRF)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func currenciesRoutingRouter(t *testing.T, store handlers.StoreInterface) http.Handler {
	t.Helper()
	h := handlers.New(store, orgRoutingSecret, "localhost", nil)
	t.Cleanup(h.Stop)
	return h.SetupRouter()
}

func TestCurrenciesRouting_SpendEfficiencyResponse(t *testing.T) {
	store := &currenciesRoutingStore{
		roles:  map[string]adminstore.OrgRole{currenciesRoutingOwnOrg: adminstore.RoleReader},
		rollup: currenciesRoutingSpendFixture(),
	}
	reader := makeSessionCookie(t, "admin@x.test", false, orgRoutingSecret)
	path := "/api/units/spend?org_id=org-cur&from=2026-06-01T00:00:00Z&to=2026-06-02T00:00:00Z"
	w := currenciesRoutingRequest(t, currenciesRoutingRouter(t, store), http.MethodGet, path, reader, "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.JSONEq(t, `{
	  "org_id":"org-cur","window":{"from":"2026-06-01T00:00:00Z","to":"2026-06-02T00:00:00Z"},
	  "requests":3,"credits_scale":"1 credit = 0.01 USD (wallet cents)",
	  "unknown_usage_rows":0,"unmodeled_carbon_rows":3,"legacy_cost_rows":0,
	  "pricing":{"pricing_as_of":"fixture","coverage_status":"complete","unpriced_share":0},
	  "lines":[
	    {"amount":0.75,"unit":"USD","family":"money","fidelity":"exact","provenance":"internal:request_logs"},
	    {"amount":1.5,"unit":"USD","family":"money","fidelity":"simulated","provenance":"internal:request_logs"},
	    {"amount":75,"unit":"credits","family":"money","fidelity":"exact","provenance":"internal:credit-ledger"},
	    {"amount":1500,"unit":"tokens","family":"resource","fidelity":"estimated","provenance":"internal:request_logs"},
	    {"amount":null,"unit":"gCO2e","family":"impact","fidelity":"unknown","provenance":"db:carbon_factors","note":"3 rows without a carbon factor excluded from the sum"}
	  ],
	  "efficiency":{
	    "numerator_unit":"USD","numerator_covered_request_rows":3,"failed_request_rows":2,"retried_request_rows":1,
	    "per_request":{"amount":0.25,"fidelity":"estimated","denominator_definition":"request_log_rows","denominator_count":3,"scale":1,"denominator_covered_request_rows":3},
	    "per_1000_tokens":{"amount":0.5,"fidelity":"estimated","denominator_definition":"input_plus_output_tokens","denominator_count":1500,"scale":1000,"denominator_covered_request_rows":3},
	    "per_successful_task":{"amount":null,"fidelity":"unknown","denominator_definition":"successful_tasks","denominator_count":null,"scale":1,"denominator_covered_request_rows":0}
	  }
	}`, w.Body.String())
}

func currenciesRoutingSpendFixture() *adminstore.UnitSpendRollup {
	actual, counterfactual, credits, tokens := 0.75, 1.5, 75.0, 1500.0
	perRequest, perTokens, unpricedShare := 0.25, 0.5, 0.0
	requests, tokenCount := int64(3), int64(1500)
	return &adminstore.UnitSpendRollup{
		OrgID: currenciesRoutingOwnOrg, Window: adminstore.SpendWindow{From: "2026-06-01T00:00:00Z", To: "2026-06-02T00:00:00Z"},
		Requests: requests, CreditsScale: adminstore.WalletUnitScale, UnmodeledCarbonRows: 3,
		Pricing: adminstore.PricingMetadata{PricingAsOf: "fixture", CoverageStatus: adminstore.CoverageComplete, UnpricedShare: &unpricedShare},
		Lines: []adminstore.UnitSpendLine{
			{Measure: adminstore.Measure{Amount: &actual, Unit: "USD", Family: "money", Fidelity: "exact", Provenance: "internal:request_logs"}},
			{Measure: adminstore.Measure{Amount: &counterfactual, Unit: "USD", Family: "money", Fidelity: "simulated", Provenance: "internal:request_logs"}},
			{Measure: adminstore.Measure{Amount: &credits, Unit: "credits", Family: "money", Fidelity: "exact", Provenance: adminstore.ProvenanceCreditsLedger}},
			{Measure: adminstore.Measure{Amount: &tokens, Unit: "tokens", Family: "resource", Fidelity: "estimated", Provenance: "internal:request_logs"}},
			{Measure: adminstore.UnknownMeasure(adminstore.UnitGCO2e, adminstore.ProvenanceCarbonFactors), Note: "3 rows without a carbon factor excluded from the sum"},
		},
		Efficiency: adminstore.SpendEfficiency{
			NumeratorUnit: "USD", NumeratorCoveredRequestRows: 3, FailedRequestRows: 2, RetriedRequestRows: 1,
			PerRequest: adminstore.SpendRate{Amount: &perRequest, Fidelity: "estimated", DenominatorDefinition: "request_log_rows",
				DenominatorCount: &requests, Scale: 1, DenominatorCoveredRequestRows: 3},
			PerThousandTokens: adminstore.SpendRate{Amount: &perTokens, Fidelity: "estimated", DenominatorDefinition: "input_plus_output_tokens",
				DenominatorCount: &tokenCount, Scale: 1000, DenominatorCoveredRequestRows: 3},
			PerSuccessfulTask: adminstore.SpendRate{Fidelity: "unknown", DenominatorDefinition: "successful_tasks", Scale: 1},
		},
	}
}

func TestCurrenciesRouting_SessionAndCSRFContract(t *testing.T) {
	anonCookie := ""
	adminCookie := makeSessionCookie(t, "admin@x.test", false, orgRoutingSecret)
	rootCookie := makeSessionCookie(t, "root@x.test", true, orgRoutingSecret)

	newStore := func() *currenciesRoutingStore {
		return &currenciesRoutingStore{
			roles: map[string]adminstore.OrgRole{
				currenciesRoutingOwnOrg: adminstore.RoleReader,
			},
		}
	}

	t.Run("anon is 401 on every route (session boundary)", func(t *testing.T) {
		router := currenciesRoutingRouter(t, newStore())
		targets := []struct{ method, path string }{
			{http.MethodGet, "/api/units/spend?org_id=" + currenciesRoutingOwnOrg},
			{http.MethodGet, "/api/budgets?org_id=" + currenciesRoutingOwnOrg},
			{http.MethodGet, "/api/credits/ledger?org_id=" + currenciesRoutingOwnOrg},
			{http.MethodGet, "/api/rates/catalog"},
			{http.MethodPost, "/api/rates/diff"},
			{http.MethodPost, "/api/rates/promote"},
		}
		for _, tt := range targets {
			if w := currenciesRoutingRequest(t, router, tt.method, tt.path, anonCookie, `{}`); w.Code != http.StatusUnauthorized {
				t.Errorf("anon %s %s = %d, want 401", tt.method, tt.path, w.Code)
			}
		}
	})

	t.Run("POST is CSRF-guarded even for root; with the pair the handler runs", func(t *testing.T) {
		router := currenciesRoutingRouter(t, newStore())

		// Root session, but no CSRF header: the middleware rejects before
		// the handler is reached.
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/rates/diff", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(testCookie("yabanin_admin_session", rootCookie))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusForbidden {
			t.Errorf("root POST diff without CSRF = %d, want 403 at the middleware", w.Code)
		}

		// With the pair the handler runs and answers on the merits (an
		// empty pack object is a 400, not an auth failure).
		w = currenciesRoutingRequest(t, router, http.MethodPost, "/api/rates/diff", rootCookie, `{"pack":"{}"}`)
		if w.Code != http.StatusBadRequest {
			t.Errorf("root POST diff with CSRF pair = %d (%s), want 400 from the handler", w.Code, w.Body.String())
		}
	})

	t.Run("session reads: analytics.read on spend, rates catalog for any session", func(t *testing.T) {
		router := currenciesRoutingRouter(t, newStore())

		w := currenciesRoutingRequest(t, router, http.MethodGet, "/api/units/spend?org_id="+currenciesRoutingOwnOrg, adminCookie, "")
		if w.Code != http.StatusOK {
			t.Fatalf("reader GET units spend = %d (%s), want 200", w.Code, w.Body.String())
		}
		var rollup adminstore.UnitSpendRollup
		if err := json.Unmarshal(w.Body.Bytes(), &rollup); err != nil {
			t.Fatalf("decode rollup: %v", err)
		}
		if rollup.OrgID != currenciesRoutingOwnOrg || rollup.CreditsScale != adminstore.WalletUnitScale {
			t.Errorf("unexpected rollup payload: %+v", rollup)
		}

		w = currenciesRoutingRequest(t, router, http.MethodGet, "/api/rates/catalog", adminCookie, "")
		if w.Code != http.StatusOK {
			t.Fatalf("session GET rates catalog = %d, want 200 (public pricing data)", w.Code)
		}
		var cat struct {
			Ref adminstore.RatesCatalogRef `json:"ref"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &cat); err != nil {
			t.Fatalf("decode rates catalog: %v", err)
		}
		if cat.Ref.Version == "" || cat.Ref.Digest == "" {
			t.Errorf("rates catalog citation incomplete: %+v", cat.Ref)
		}
	})

	t.Run("budgets and ledger are budgets.manage-gated for sessions", func(t *testing.T) {
		router := currenciesRoutingRouter(t, newStore())

		// The session identity is a reader: analytics.read without
		// budgets.manage → 403 on both money views.
		if w := currenciesRoutingRequest(t, router, http.MethodGet, "/api/budgets?org_id="+currenciesRoutingOwnOrg, adminCookie, ""); w.Code != http.StatusForbidden {
			t.Errorf("reader GET budgets = %d (%s), want 403", w.Code, w.Body.String())
		}
		if w := currenciesRoutingRequest(t, router, http.MethodGet, "/api/credits/ledger?org_id="+currenciesRoutingOwnOrg, adminCookie, ""); w.Code != http.StatusForbidden {
			t.Errorf("reader GET credits ledger = %d (%s), want 403", w.Code, w.Body.String())
		}

		// Root passes the gate and reaches the capability.
		if w := currenciesRoutingRequest(t, router, http.MethodGet, "/api/budgets?org_id="+currenciesRoutingOwnOrg, rootCookie, ""); w.Code != http.StatusOK {
			t.Errorf("root GET budgets = %d (%s), want 200", w.Code, w.Body.String())
		}

		// A non-member session finds nothing (the routing store's role map
		// keys on test-admin; a foreign org id is invisible either way).
		w := currenciesRoutingRequest(t, router, http.MethodGet, "/api/units/spend?org_id=org-foreign", adminCookie, "")
		if w.Code != http.StatusNotFound {
			t.Errorf("reader GET foreign org spend = %d, want 404", w.Code)
		}
	})

	t.Run("a store without the currencies capabilities answers 501", func(t *testing.T) {
		router := currenciesRoutingRouter(t, &currenciesRoutingNoCapsStore{})
		for _, path := range []string{
			"/api/units/spend?org_id=" + currenciesRoutingOwnOrg,
			"/api/budgets?org_id=" + currenciesRoutingOwnOrg,
			"/api/credits/ledger?org_id=" + currenciesRoutingOwnOrg,
		} {
			w := currenciesRoutingRequest(t, router, http.MethodGet, path, rootCookie, "")
			if w.Code != http.StatusNotImplemented {
				t.Errorf("root GET %s on a capability-less store = %d (%s), want 501", path, w.Code, w.Body.String())
			}
		}
	})
}
