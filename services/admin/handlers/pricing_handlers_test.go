package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminauth"
	adminstore "github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/pricing"
)

func TestCreatePricing_SnakeCaseBody(t *testing.T) {
	h := newTestAdminH(newMockStore())
	body := []byte(`{"provider":"openai","model":"gpt-4o","input_per_m":2.5,"output_per_m":10}`)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/pricing", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	h.CreatePricingHandler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code)
	var got adminstore.PricingEntry
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "openai", got.Provider)
	assert.Equal(t, "gpt-4o", got.Model)
	assert.InDelta(t, 2.5, got.InputPerM, 1e-9)
	assert.InDelta(t, 10, got.OutputPerM, 1e-9)
}

func TestImportPricing_DryRunApplyAndRoot(t *testing.T) {
	store := newMockStore()
	var applies []bool
	active := map[string]*adminstore.PricingEntry{}
	store.pricingImport = func(catalog pricing.PriceFile, mappings []adminstore.CatalogPriceMap, onlyMapped, apply bool, updatedBy string) (adminstore.CatalogImportResult, error) {
		applies = append(applies, apply)
		result, ops := adminstore.PlanCatalogImport(catalog, mappings, active, onlyMapped, updatedBy)
		if apply {
			result.Mode = "apply"
			for _, op := range ops {
				row := op.Insert
				active[row.Provider+"\x00"+row.Model] = &adminstore.PricingEntry{
					Provider: row.Provider, Model: row.Model,
					InputPerM: row.InputPerM, OutputPerM: row.OutputPerM,
					CacheWritePerM: row.CacheWritePerM, CacheReadPerM: row.CacheReadPerM,
				}
			}
		} else {
			result.Mode = "dry_run"
		}
		return result, nil
	}
	h := newTestAdminH(store)
	router := chi.NewRouter()
	router.Use(adminauth.MustBeRoot())
	router.Post("/api/pricing/import", h.ImportPricingHandler())

	payload := []byte(`{"catalog":{"source":"src","date":"2026-09-30","currency":"USD","units":"per_1m_tokens","models":[{"provider":"openai","model":"gpt-4o","input":2.5,"output":10,"cache_w":0,"cache_r":0}]},"map":[{"registry_provider":"openai","registry_model":"gpt-4o","catalog_provider":"openai","catalog_model":"gpt-4o"}],"only_mapped":true}`)

	nonRoot := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/pricing/import?mode=apply", bytes.NewReader(payload))
	nonRootRec := httptest.NewRecorder()
	router.ServeHTTP(nonRootRec, nonRoot)
	assert.Equal(t, http.StatusForbidden, nonRootRec.Code)
	assert.Empty(t, applies)

	dry := rootPricingRequest(http.MethodPost, "/api/pricing/import?mode=dry_run", payload)
	dryRec := httptest.NewRecorder()
	router.ServeHTTP(dryRec, dry)
	require.Equal(t, http.StatusOK, dryRec.Code)
	assert.Equal(t, []bool{false}, applies)
	assert.Contains(t, dryRec.Body.String(), `"mode":"dry_run"`)

	first := rootPricingRequest(http.MethodPost, "/api/pricing/import?mode=apply", payload)
	firstRec := httptest.NewRecorder()
	router.ServeHTTP(firstRec, first)
	require.Equal(t, http.StatusOK, firstRec.Code)
	assert.Contains(t, firstRec.Body.String(), `"created":1`)

	second := rootPricingRequest(http.MethodPost, "/api/pricing/import?mode=apply", payload)
	secondRec := httptest.NewRecorder()
	router.ServeHTTP(secondRec, second)
	require.Equal(t, http.StatusOK, secondRec.Code)
	assert.Contains(t, secondRec.Body.String(), `"unchanged":1`)
	assert.Equal(t, []bool{false, true, true}, applies)
}

func rootPricingRequest(method, target string, body []byte) *http.Request {
	req := httptest.NewRequestWithContext(context.Background(), method, target, bytes.NewReader(body))
	ctx := context.WithValue(req.Context(), adminauth.ContextKeyIsRoot{}, true)
	ctx = context.WithValue(ctx, adminauth.ContextKeyEmail{}, "root@example.com")
	ctx = context.WithValue(ctx, adminauth.ContextKeyUserID{}, "root-1")
	return req.WithContext(ctx)
}

// ---- CUI-06-03: validation, journal and provenance on the pricing CUD ----

// pricingRouter mounts the pricing CUD routes so chi fills the {id} param.
func pricingRouter(h *testAdminHandlers) *chi.Mux {
	router := chi.NewRouter()
	router.Post("/api/pricing", h.CreatePricingHandler())
	router.Put("/api/pricing/{id}", h.UpdatePricingHandler())
	router.Delete("/api/pricing/{id}", h.DeletePricingHandler())
	return router
}

// seedPricingRow stores one row the journal tests read back as their before side.
func seedPricingRow(store *mockStore, id int64) *adminstore.PricingEntry {
	entry := &adminstore.PricingEntry{
		ID: id, Provider: "openai", Model: "gpt-4o",
		InputPerM: 2.5, OutputPerM: 10, Source: "manual", UpdatedBy: "previous@example.com",
	}
	store.pricing[id] = entry
	return entry
}

func TestCreatePricing_RejectsInvalidRates(t *testing.T) {
	// Negative and column-overflowing rates are rejected with a 400 naming
	// the field, before the store is touched.
	cases := []struct {
		name  string
		body  string
		field string
	}{
		{"negative input rate", `{"provider":"openai","model":"gpt-4o","input_per_m":-1}`, "input_per_m"},
		{"overflowing input rate", `{"provider":"openai","model":"gpt-4o","input_per_m":10000}`, "input_per_m"},
		{"negative output rate", `{"provider":"openai","model":"gpt-4o","output_per_m":-0.5}`, "output_per_m"},
		{"overflowing output rate", `{"provider":"openai","model":"gpt-4o","output_per_m":10000.5}`, "output_per_m"},
		{"negative cache write rate", `{"provider":"openai","model":"gpt-4o","cache_write_per_m":-1}`, "cache_write_per_m"},
		{"overflowing cache write rate", `{"provider":"openai","model":"gpt-4o","cache_write_per_m":99999}`, "cache_write_per_m"},
		{"negative cache read rate", `{"provider":"openai","model":"gpt-4o","cache_read_per_m":-0.001}`, "cache_read_per_m"},
		{"overflowing cache read rate", `{"provider":"openai","model":"gpt-4o","cache_read_per_m":1e12}`, "cache_read_per_m"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newMockStore()
			h := newTestAdminH(store)
			router := pricingRouter(h)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing", []byte(tc.body)))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.field, "error must name the offending field")
			assert.Empty(t, store.pricingCalls, "rejected writes must not reach the store")
			assert.Empty(t, store.auditRecords, "rejected writes are not journalled")
		})
	}
}

func TestCreatePricing_ColumnLimitAccepted(t *testing.T) {
	// The per-axis upper bound is the numeric(10,6) column limit itself:
	// 9999.999999 is the largest value the column holds and must be stored.
	store := newMockStore()
	h := newTestAdminH(store)
	router := pricingRouter(h)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
		[]byte(`{"provider":"openai","model":"gpt-4o","input_per_m":9999.999999,"output_per_m":0}`)))

	require.Equal(t, http.StatusCreated, rec.Code)
	require.Equal(t, 1, store.pricingCalls["create"])
}

func TestCreatePricing_JournalsWithReason(t *testing.T) {
	store := newMockStore()
	h := newTestAdminH(store)
	router := pricingRouter(h)

	rec := httptest.NewRecorder()
	req := rootPricingRequest(http.MethodPost, "/api/pricing",
		[]byte(`{"provider":"openai","model":"gpt-4o","input_per_m":0.5,"output_per_m":10}`))
	req.Header.Set(auditReasonHeader, "quarterly price refresh")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code)

	store.auditMu.Lock()
	require.Len(t, store.auditRecords, 1)
	entry := store.auditRecords[0]
	store.auditMu.Unlock()
	assert.Equal(t, "pricing_create", entry.Action)
	assert.Equal(t, "models_pricing", entry.Resource)
	assert.Equal(t, "root-1", entry.AdminID)
	assert.Equal(t, "root@example.com", entry.AdminName)
	assert.Equal(t, "quarterly price refresh", entry.Reason)
	assert.Contains(t, entry.Details, "openai")
	assert.Empty(t, entry.Before, "create has no before side")

	var after map[string]any
	require.NoError(t, json.Unmarshal([]byte(entry.After), &after))
	assert.Equal(t, "openai", after["provider"])
	assert.InDelta(t, 0.5, after["input_per_m"], 1e-9)
}

func TestCreatePricing_JournalWithoutReasonStillWritten(t *testing.T) {
	// The reason header is optional (AUX-14b): a missing reason still
	// journals the entry, with an empty reason recorded.
	store := newMockStore()
	h := newTestAdminH(store)
	router := pricingRouter(h)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
		[]byte(`{"provider":"openai","model":"gpt-4o","input_per_m":1,"output_per_m":2}`)))
	require.Equal(t, http.StatusCreated, rec.Code)

	store.auditMu.Lock()
	require.Len(t, store.auditRecords, 1)
	entry := store.auditRecords[0]
	store.auditMu.Unlock()
	assert.Empty(t, entry.Reason)
}

func TestCreatePricing_ProvenanceStampedByServer(t *testing.T) {
	// This endpoint is the manual entry path: the server stamps source and
	// operator identity; client-supplied provenance is overridden, not trusted.
	store := newMockStore()
	h := newTestAdminH(store)
	router := pricingRouter(h)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
		[]byte(`{"provider":"openai","model":"gpt-4o","input_per_m":1,"source":"catalog","updated_by":"spoof@example.com"}`)))

	require.Equal(t, http.StatusCreated, rec.Code)
	var got adminstore.PricingEntry
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "manual", got.Source, "admin-entered rows are the manual path")
	assert.Equal(t, "root@example.com", got.UpdatedBy, "the operator identity is server-derived")
}

func TestUpdatePricing_JournalsBeforeAndAfter(t *testing.T) {
	store := newMockStore()
	seedPricingRow(store, 7)
	h := newTestAdminH(store)
	router := pricingRouter(h)

	rec := httptest.NewRecorder()
	req := rootPricingRequest(http.MethodPut, "/api/pricing/7", []byte(`{"input_per_m":3.75}`))
	req.Header.Set(auditReasonHeader, "price correction")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	require.Equal(t, 1, store.pricingCalls["update"])
	assert.InDelta(t, 3.75, store.pricing[7].InputPerM, 1e-9, "the row is updated")
	assert.Equal(t, "root@example.com", store.pricing[7].UpdatedBy, "update stamps the operator")

	store.auditMu.Lock()
	require.Len(t, store.auditRecords, 1)
	entry := store.auditRecords[0]
	store.auditMu.Unlock()
	assert.Equal(t, "pricing_update", entry.Action)
	assert.Equal(t, "models_pricing", entry.Resource)
	assert.Equal(t, "price correction", entry.Reason)
	assert.Contains(t, entry.Details, "gpt-4o")

	var before, after map[string]any
	require.NoError(t, json.Unmarshal([]byte(entry.Before), &before))
	require.NoError(t, json.Unmarshal([]byte(entry.After), &after))
	assert.InDelta(t, 2.5, before["input_per_m"], 1e-9, "before: the pre-update value")
	assert.InDelta(t, 3.75, after["input_per_m"], 1e-9)
	assert.InDelta(t, 10, after["output_per_m"], 1e-9, "untouched axes carry over into the after side")
}

func TestUpdatePricing_RejectsInvalidRates(t *testing.T) {
	// Same rejection contract on the update path, per set axis.
	cases := []struct {
		name  string
		body  string
		field string
	}{
		{"negative input rate", `{"input_per_m":-1}`, "input_per_m"},
		{"overflowing input rate", `{"input_per_m":10000}`, "input_per_m"},
		{"overflowing output rate", `{"output_per_m":10000}`, "output_per_m"},
		{"overflowing cache read rate", `{"cache_read_per_m":1e9}`, "cache_read_per_m"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newMockStore()
			seedPricingRow(store, 7)
			h := newTestAdminH(store)
			router := pricingRouter(h)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7", []byte(tc.body)))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.field)
			require.Equal(t, 0, store.pricingCalls["update"], "rejected updates must not reach the store")
			assert.Empty(t, store.auditRecords)
			assert.InDelta(t, 2.5, store.pricing[7].InputPerM, 1e-9, "the row keeps its value")
		})
	}
}

func TestUpdatePricing_MissingRow(t *testing.T) {
	// An unreadable row refuses the mutation instead of journalling blind.
	store := newMockStore()
	h := newTestAdminH(store)
	router := pricingRouter(h)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/9", []byte(`{"input_per_m":1}`)))

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Equal(t, 0, store.pricingCalls["update"])
	assert.Empty(t, store.auditRecords)
}

func TestDeletePricing_JournalsBefore(t *testing.T) {
	store := newMockStore()
	seedPricingRow(store, 7)
	h := newTestAdminH(store)
	router := pricingRouter(h)

	rec := httptest.NewRecorder()
	req := rootPricingRequest(http.MethodDelete, "/api/pricing/7", nil)
	req.Header.Set(auditReasonHeader, "stale entry cleanup")
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code)

	require.Equal(t, 1, store.pricingCalls["delete"])
	assert.NotContains(t, store.pricing, int64(7), "the row is removed")

	store.auditMu.Lock()
	require.Len(t, store.auditRecords, 1)
	entry := store.auditRecords[0]
	store.auditMu.Unlock()
	assert.Equal(t, "pricing_delete", entry.Action)
	assert.Equal(t, "models_pricing", entry.Resource)
	assert.Equal(t, "stale entry cleanup", entry.Reason)

	var before map[string]any
	require.NoError(t, json.Unmarshal([]byte(entry.Before), &before))
	assert.Equal(t, "gpt-4o", before["model"])
	assert.InDelta(t, 2.5, before["input_per_m"], 1e-9)
	assert.Empty(t, entry.After, "delete has no after side")
}

// noPricingReadStore strips the by-ID read capability to prove the update and
// delete handlers refuse (501) instead of journalling a missing before side.
type noPricingReadStore struct{ StoreInterface }

func (noPricingReadStore) UpdatePricing(_ context.Context, p adminstore.UpdatePricingParams) (*adminstore.PricingEntry, error) {
	return &adminstore.PricingEntry{ID: p.ID}, nil
}
func (noPricingReadStore) DeletePricing(_ context.Context, _ int64) error { return nil }

func TestPricingCUD_RequiresReadableStore(t *testing.T) {
	h := New(noPricingReadStore{nil}, "", "", []string{})
	router := chi.NewRouter()
	router.Put("/api/pricing/{id}", h.UpdatePricingHandler())
	router.Delete("/api/pricing/{id}", h.DeletePricingHandler())

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7", []byte(`{"input_per_m":1}`)))
	assert.Equal(t, http.StatusNotImplemented, rec.Code)

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, rootPricingRequest(http.MethodDelete, "/api/pricing/7", nil))
	assert.Equal(t, http.StatusNotImplemented, rec.Code)
}
