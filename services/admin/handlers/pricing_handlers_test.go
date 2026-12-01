package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

// The import reads the first JSON document of the body and ignores what
// follows it, in both modes; a body that is not JSON is still refused. Only
// the create and update handlers require exactly one document.
func TestImportPricing_ReadsFirstDocumentOnly(t *testing.T) {
	for _, mode := range []string{"dry_run", "apply"} {
		t.Run(mode, func(t *testing.T) {
			store := newMockStore()
			var applies []bool
			store.pricingImport = func(_ pricing.PriceFile, _ []adminstore.CatalogPriceMap, _, apply bool, _ string) (adminstore.CatalogImportResult, error) {
				applies = append(applies, apply)
				return adminstore.CatalogImportResult{}, nil
			}
			h := newTestAdminH(store)
			router := chi.NewRouter()
			router.Use(adminauth.MustBeRoot())
			router.Post("/api/pricing/import", h.ImportPricingHandler())

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing/import?mode="+mode,
				[]byte(`{"catalog":{"source":"src","models":[]},"map":[]} trailing`)))

			require.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, []bool{mode == "apply"}, applies, "the first document is imported as asked")

			rec = httptest.NewRecorder()
			router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing/import?mode="+mode,
				[]byte(`{not json`)))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), "invalid request body")
			assert.Equal(t, []bool{mode == "apply"}, applies, "a malformed body imports nothing")
		})
	}
}

func rootPricingRequest(method, target string, body []byte) *http.Request {
	req := httptest.NewRequestWithContext(context.Background(), method, target, bytes.NewReader(body))
	ctx := context.WithValue(req.Context(), adminauth.ContextKeyIsRoot{}, true)
	ctx = context.WithValue(ctx, adminauth.ContextKeyEmail{}, "root@example.com")
	ctx = context.WithValue(ctx, adminauth.ContextKeyUserID{}, "root-1")
	return req.WithContext(ctx)
}

// pricingRouter mounts the pricing write routes so chi fills the {id} param.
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

	var got adminstore.PricingEntry
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.InDelta(t, 9999.999999, got.InputPerM, 0, "the limit is stored as written, not rounded down or zeroed")
	assert.Zero(t, got.OutputPerM)
	assert.Equal(t, adminstore.PricingSourceManual, got.Source)
	assert.Equal(t, adminstore.PricingOriginAdmin, got.SourceRef, "an admin-entered row carries the admin origin reference")
	assert.Equal(t, "root@example.com", got.UpdatedBy)
}

// Every rate axis is checked on the exact literal the client wrote. These
// four are outside [0, 9999.999999] although rounding to micro-units or to
// float64 would pull each of them back into the interval.
var outOfIntervalRateLiterals = []string{"-0.0000001", "9999.9999991", "-1e-400", "9999.99999900000000001"}

var pricingRateAxes = []string{"input_per_m", "output_per_m", "cache_write_per_m", "cache_read_per_m"}

// pricingBodyWith builds a request body setting one rate axis to a raw
// literal, optionally after extra JSON members.
func pricingBodyWith(axis, literal string, extra string) []byte {
	if extra == "" {
		return []byte(`{"` + axis + `":` + literal + `}`)
	}
	return []byte(`{` + extra + `,"` + axis + `":` + literal + `}`)
}

func TestCreatePricing_RejectsOutOfIntervalLiteralOnEveryAxis(t *testing.T) {
	for _, axis := range pricingRateAxes {
		for _, literal := range outOfIntervalRateLiterals {
			t.Run(axis+"="+literal, func(t *testing.T) {
				store := newMockStore()
				h := newTestAdminH(store)
				router := pricingRouter(h)

				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
					pricingBodyWith(axis, literal, `"provider":"openai","model":"gpt-4o"`)))

				require.Equal(t, http.StatusBadRequest, rec.Code, "%s is outside [0, 9999.999999] as written", literal)
				assert.Contains(t, rec.Body.String(), axis, "the error names the axis")
				assert.Empty(t, store.pricingCalls, "nothing reaches the store")
				assert.Empty(t, store.auditRecords, "nothing is journalled")
			})
		}
	}
}

func TestUpdatePricing_RejectsOutOfIntervalLiteralOnEveryAxis(t *testing.T) {
	for _, axis := range pricingRateAxes {
		for _, literal := range outOfIntervalRateLiterals {
			t.Run(axis+"="+literal, func(t *testing.T) {
				store := newMockStore()
				seedPricingRow(store, 7)
				h := newTestAdminH(store)
				router := pricingRouter(h)

				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7", pricingBodyWith(axis, literal, "")))

				require.Equal(t, http.StatusBadRequest, rec.Code, "%s is outside [0, 9999.999999] as written", literal)
				assert.Contains(t, rec.Body.String(), axis, "the error names the axis")
				assert.Empty(t, store.pricingCalls, "nothing reaches the store")
				assert.Empty(t, store.auditRecords, "nothing is journalled")
				assert.InDelta(t, 2.5, store.pricing[7].InputPerM, 0, "the row keeps its value")
			})
		}
	}
}

// Exponent notation and the limit itself stay accepted, and the limit is
// stored exactly.
func TestPricingWrites_AcceptExponentNotationAndLimit(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		store := newMockStore()
		h := newTestAdminH(store)
		router := pricingRouter(h)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
			[]byte(`{"provider":"openai","model":"gpt-4o","input_per_m":1e3,"output_per_m":2.5E+0,"cache_read_per_m":9999.999999}`)))

		require.Equal(t, http.StatusCreated, rec.Code)
		row := store.pricing[1]
		require.NotNil(t, row)
		assert.InDelta(t, 1000.0, row.InputPerM, 0)
		assert.InDelta(t, 2.5, row.OutputPerM, 0)
		assert.InDelta(t, 9999.999999, row.CacheReadPerM, 0)
	})
	t.Run("update", func(t *testing.T) {
		store := newMockStore()
		seedPricingRow(store, 7).InputPerM = 1.25
		h := newTestAdminH(store)
		router := pricingRouter(h)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7", []byte(`{"input_per_m":25e-1}`)))

		require.Equal(t, http.StatusOK, rec.Code)
		assert.InDelta(t, 2.5, store.pricing[7].InputPerM, 0, "the exponent literal is applied as 2.5")
		require.Len(t, store.auditRecords, 1)
		assert.InDelta(t, 1.25, pricingJournalAxis(t, store.auditRecords[0].Before, "input_per_m"), 0, "before: the replaced value")
		assert.InDelta(t, 2.5, pricingJournalAxis(t, store.auditRecords[0].After, "input_per_m"), 0, "after: the requested value")
	})
}

// pricingJournalAxis decodes one rate axis of a handler-side journal
// snapshot.
func pricingJournalAxis(t *testing.T, snapshot, axis string) float64 {
	t.Helper()
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(snapshot), &decoded))
	value, ok := decoded[axis].(float64)
	require.True(t, ok, "%s of %q is not a number", axis, snapshot)
	return value
}

// pricingListStore answers the pricing reads with fixed entries and
// remembers the filters each read asked for.
type pricingListStore struct {
	StoreInterface
	entries []adminstore.PricingEntry
	filters []adminstore.ListPricingOptions
}

func (s *pricingListStore) ListPricing(_ context.Context, opts adminstore.ListPricingOptions) ([]adminstore.PricingEntry, error) {
	s.filters = append(s.filters, opts)
	return s.entries, nil
}

// The CSV export prints effective_from in UTC: the Z it appends is true for
// every row, whatever zone the store handed it.
func TestExportPricingCSV_PrintsEffectiveFromInUTC(t *testing.T) {
	est := time.FixedZone("EST", -5*3600)
	store := &pricingListStore{entries: []adminstore.PricingEntry{{
		ID: 7, Provider: "openai", Model: "gpt-4o", InputPerM: 2.5, OutputPerM: 10,
		EffectiveFrom: time.Date(2026, 11, 30, 7, 0, 0, 0, est),
	}}}
	rec := httptest.NewRecorder()

	newTestAdminHStore(store).ExportPricingCSVHandler().ServeHTTP(rec, rootPricingRequest(http.MethodGet, "/api/pricing/export.csv", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "text/csv", rec.Header().Get("Content-Type"))
	assert.Contains(t, rec.Body.String(), "7,openai,gpt-4o,2.500000,10.000000,0.000000,0.000000,2026-11-30T12:00:00Z")
	assert.NotContains(t, rec.Body.String(), "07:00:00Z", "a local wall clock is never printed as UTC")
	require.Len(t, store.filters, 1)
	assert.Equal(t, adminstore.ListPricingOptions{Active: true}, store.filters[0], "the export lists the active rows")
}

// The list passes the provider and model filters to the store and answers
// with the entries as a JSON array.
func TestListPricingHandler_EncodesActiveEntries(t *testing.T) {
	store := &pricingListStore{entries: []adminstore.PricingEntry{
		{ID: 7, Provider: "openai", Model: "gpt-4o", InputPerM: 2.5, OutputPerM: 10, Source: "manual", EffectiveFrom: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)},
	}}
	rec := httptest.NewRecorder()
	req := rootPricingRequest(http.MethodGet, "/api/pricing?provider=openai&model=gpt-4o", nil)

	newTestAdminHStore(store).ListPricingHandler().ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var got []adminstore.PricingEntry
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got), "the whole list encodes")
	require.Len(t, got, 1)
	assert.Equal(t, int64(7), got[0].ID)
	assert.Contains(t, rec.Body.String(), `"effective_from":"2026-11-30T12:00:00Z"`)
	require.Len(t, store.filters, 1)
	assert.Equal(t, adminstore.ListPricingOptions{Provider: "openai", Model: "gpt-4o", Active: true}, store.filters[0])
}

// Two spellings of the exact rate 1 whose significand and exponent offset
// each other store 1 on both verbs, and the journal says 1.
func TestPricingWrites_CompensatingLiteralStoresOne(t *testing.T) {
	one := "0." + strings.Repeat("0", 100001) + "1e+100002"
	other := "1" + strings.Repeat("0", 100001) + "e-100001"
	t.Run("create", func(t *testing.T) {
		store := newMockStore()
		h := newTestAdminH(store)

		rec := httptest.NewRecorder()
		pricingRouter(h).ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
			[]byte(`{"provider":"openai","model":"gpt-4o","input_per_m":`+one+`}`)))

		require.Equal(t, http.StatusCreated, rec.Code)
		require.NotNil(t, store.pricing[1])
		assert.Equal(t, float64(1), store.pricing[1].InputPerM, "the row holds the exact rate the literal denotes")
		require.Len(t, store.auditRecords, 1)
		assert.Equal(t, float64(1), pricingJournalAxis(t, store.auditRecords[0].After, "input_per_m"))
	})
	t.Run("update", func(t *testing.T) {
		store := newMockStore()
		seedPricingRow(store, 7)
		h := newTestAdminH(store)

		rec := httptest.NewRecorder()
		pricingRouter(h).ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7",
			[]byte(`{"input_per_m":`+other+`}`)))

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, float64(1), store.pricing[7].InputPerM, "the row holds the exact rate the literal denotes")
		require.Len(t, store.auditRecords, 1)
		assert.Equal(t, float64(1), pricingJournalAxis(t, store.auditRecords[0].After, "input_per_m"))
	})
}

// Whitespace after the document is not content: the body is still exactly
// one document.
func TestPricingWrites_AcceptTrailingWhitespace(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		store := newMockStore()
		h := newTestAdminH(store)

		rec := httptest.NewRecorder()
		pricingRouter(h).ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
			[]byte("{\"provider\":\"openai\",\"model\":\"gpt-4o\",\"input_per_m\":1}\n  \n")))

		require.Equal(t, http.StatusCreated, rec.Code)
		require.Equal(t, 1, store.pricingCalls["create"])
	})
	t.Run("update", func(t *testing.T) {
		store := newMockStore()
		seedPricingRow(store, 7)
		h := newTestAdminH(store)

		rec := httptest.NewRecorder()
		pricingRouter(h).ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7", []byte("{\"input_per_m\":3}\n")))

		require.Equal(t, http.StatusOK, rec.Code)
		assert.InDelta(t, 3, store.pricing[7].InputPerM, 0)
	})
}

// The body must be exactly one JSON document. Content after the document
// is refused before anything is written: a body the server read only in
// part is never acknowledged as applied.
func TestPricingWrites_RejectTrailingContentAfterBody(t *testing.T) {
	verbs := []struct {
		name, method, target, document string
		seeded                         bool
	}{
		{"create", http.MethodPost, "/api/pricing", `{"provider":"openai","model":"gpt-4o","input_per_m":0.5,"output_per_m":10}`, false},
		{"update", http.MethodPut, "/api/pricing/7", `{"input_per_m":3}`, true},
	}
	tails := []struct{ name, text string }{
		{"non-JSON text", ` trailing`},
		{"a second JSON value", ` {"input_per_m":4}`},
		{"a stray closing bracket", ` ]`},
	}
	for _, verb := range verbs {
		for _, tail := range tails {
			t.Run(verb.name+" with "+tail.name, func(t *testing.T) {
				store := newMockStore()
				if verb.seeded {
					seedPricingRow(store, 7)
				}
				h := newTestAdminH(store)
				rec := httptest.NewRecorder()

				pricingRouter(h).ServeHTTP(rec, rootPricingRequest(verb.method, verb.target, []byte(verb.document+tail.text)))

				require.Equal(t, http.StatusBadRequest, rec.Code)
				assert.Contains(t, rec.Body.String(), "invalid request body")
				assert.Empty(t, store.pricingCalls, "nothing reaches the store")
				assert.Empty(t, store.auditRecords, "nothing is journalled")
				assert.NotContains(t, store.pricing, int64(1), "no row is created")
				if verb.seeded {
					require.Contains(t, store.pricing, int64(7))
					assert.InDelta(t, 2.5, store.pricing[7].InputPerM, 0, "the row keeps its value")
				}
			})
		}
	}
}

// An operator may move a row between the two operator-owned classes, with
// or without other fields: the requested class reaches the store and the
// journal records the transition.
func TestUpdatePricing_AppliesOperatorOwnedClassEdit(t *testing.T) {
	transitions := []struct{ name, from, body, want string }{
		{"manual to local_gpu with a rate", adminstore.PricingSourceManual, `{"source":"local_gpu","input_per_m":3}`, adminstore.PricingSourceLocalGPU},
		{"local_gpu to manual with a rate", adminstore.PricingSourceLocalGPU, `{"source":"manual","input_per_m":3}`, adminstore.PricingSourceManual},
		{"manual to local_gpu alone", adminstore.PricingSourceManual, `{"source":"local_gpu"}`, adminstore.PricingSourceLocalGPU},
	}
	for _, tc := range transitions {
		t.Run(tc.name, func(t *testing.T) {
			store := newMockStore()
			seedPricingRow(store, 7).Source = tc.from
			h := newTestAdminH(store)
			rec := httptest.NewRecorder()

			pricingRouter(h).ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7", []byte(tc.body)))

			require.Equal(t, http.StatusOK, rec.Code)
			require.Len(t, store.pricingUpdates, 1)
			require.NotNil(t, store.pricingUpdates[0].Source)
			assert.Equal(t, tc.want, *store.pricingUpdates[0].Source, "the requested class reaches the store")
			stored := store.pricing[7]
			assert.Equal(t, tc.want, stored.Source)
			assert.Equal(t, adminstore.PricingOriginAdmin, stored.SourceRef)
			assert.Equal(t, "root@example.com", stored.UpdatedBy)
			require.Len(t, store.auditRecords, 1)
			assert.Contains(t, store.auditRecords[0].Before, `"source":"`+tc.from+`"`)
			assert.Contains(t, store.auditRecords[0].After, `"source":"`+tc.want+`"`)
		})
	}
}

// catalog and seed belong to the catalog machinery, and an unknown class is
// never rewritten silently: both verbs refuse such a class and write
// nothing.
func TestPricingWrites_RefuseClassOutsideOperatorOwnership(t *testing.T) {
	for _, class := range []string{"catalog", "seed", "not-a-class"} {
		t.Run("create "+class, func(t *testing.T) {
			store := newMockStore()
			h := newTestAdminH(store)
			rec := httptest.NewRecorder()

			pricingRouter(h).ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
				[]byte(`{"provider":"openai","model":"gpt-4o","input_per_m":1,"source":"`+class+`"}`)))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), "source", "the error names the field")
			assert.Empty(t, store.pricingCalls, "nothing reaches the store")
			assert.Empty(t, store.auditRecords, "nothing is journalled")
			assert.Empty(t, store.pricing, "no row is created")
		})
		t.Run("update "+class, func(t *testing.T) {
			store := newMockStore()
			seedPricingRow(store, 7)
			h := newTestAdminH(store)
			rec := httptest.NewRecorder()

			pricingRouter(h).ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7",
				[]byte(`{"input_per_m":3,"source":"`+class+`"}`)))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), "source", "the error names the field")
			assert.Empty(t, store.pricingCalls, "nothing reaches the store")
			assert.Empty(t, store.auditRecords, "nothing is journalled")
			assert.InDelta(t, 2.5, store.pricing[7].InputPerM, 0, "the row keeps its value")
			assert.Equal(t, adminstore.PricingSourceManual, store.pricing[7].Source)
		})
	}
}

// An explicitly null rate is not a number: it is refused rather than read
// as an omitted axis (create's zero) or as an untouched axis (update).
func TestPricingWrites_RejectExplicitNullRate(t *testing.T) {
	for _, axis := range pricingRateAxes {
		t.Run("create "+axis, func(t *testing.T) {
			store := newMockStore()
			h := newTestAdminH(store)
			router := pricingRouter(h)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
				pricingBodyWith(axis, "null", `"provider":"openai","model":"gpt-4o"`)))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), axis)
			assert.Empty(t, store.pricingCalls)
			assert.Empty(t, store.auditRecords)
		})
		t.Run("update "+axis, func(t *testing.T) {
			store := newMockStore()
			seedPricingRow(store, 7)
			h := newTestAdminH(store)
			router := pricingRouter(h)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7", pricingBodyWith(axis, "null", "")))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), axis)
			assert.Empty(t, store.pricingCalls)
			assert.Empty(t, store.auditRecords)
		})
	}
}

func TestPricingWrites_RejectNonNumericRate(t *testing.T) {
	for _, literal := range []string{`"1"`, `true`, `[]`, `{}`} {
		t.Run(literal, func(t *testing.T) {
			store := newMockStore()
			h := newTestAdminH(store)
			router := pricingRouter(h)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
				pricingBodyWith("output_per_m", literal, `"provider":"openai","model":"gpt-4o"`)))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), "output_per_m")
			assert.Empty(t, store.pricingCalls)
		})
	}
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
	assert.Equal(t, "id=1", entry.Details, "details name the row by its stable id only")
	assert.Empty(t, entry.Before, "create has no before side")

	var after map[string]any
	require.NoError(t, json.Unmarshal([]byte(entry.After), &after))
	assert.Equal(t, "openai", after["provider"])
	assert.InDelta(t, 0.5, after["input_per_m"], 1e-9)
}

func TestCreatePricing_JournalWithoutReasonStillWritten(t *testing.T) {
	// The reason header is optional: a missing reason still journals the
	// entry, with an empty reason recorded.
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
		[]byte(`{"provider":"openai","model":"gpt-4o","input_per_m":1,"updated_by":"spoof@example.com"}`)))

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
	assert.Equal(t, "id=7", entry.Details, "details name the row by its stable id only")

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

// noPricingReadStore strips the journaled-write capability to prove the
// pricing write handlers refuse (501) instead of writing without a journal.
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

// A create is journalled like the other writes: a store that cannot
// journal must refuse it rather than store an unjournalled price.
func TestCreatePricing_RequiresJournaledStore(t *testing.T) {
	h := New(noPricingReadStore{nil}, "", "", []string{})
	router := chi.NewRouter()
	router.Post("/api/pricing", h.CreatePricingHandler())

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
		[]byte(`{"provider":"openai","model":"gpt-4o","input_per_m":1}`)))
	assert.Equal(t, http.StatusNotImplemented, rec.Code)
}

// A patch with no editable field (a rate axis, effective_to or a
// non-empty operator-owned class) must not become a provenance-only write:
// no mutation, no journal entry, no attribution change.
func TestUpdatePricing_RejectsPatchWithoutEditableField(t *testing.T) {
	cases := map[string]string{
		"empty object":                       `{}`,
		"unknown field only":                 `{"unknown":1}`,
		"null rate only":                     `{"input_per_m":null}`,
		"empty class only":                   `{"source":""}`,
		"null class only":                    `{"source":null}`,
		"reference and operator only":        `{"source_ref":"x","updated_by":"spoof@example.com"}`,
		"unknown field with a refused class": `{"note":"n/a","source":"catalog"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			store := newMockStore()
			seedPricingRow(store, 7)
			h := newTestAdminH(store)
			router := pricingRouter(h)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7", []byte(body)))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Empty(t, store.pricingCalls, "no mutation")
			assert.Empty(t, store.auditRecords, "no journal entry")
			assert.Equal(t, "previous@example.com", store.pricing[7].UpdatedBy, "attribution unchanged")
			assert.Equal(t, "manual", store.pricing[7].Source)
		})
	}
}

func TestUpdatePricing_EffectiveToAloneIsAnEdit(t *testing.T) {
	store := newMockStore()
	seedPricingRow(store, 7)
	h := newTestAdminH(store)
	router := pricingRouter(h)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7",
		[]byte(`{"effective_to":"2027-01-01T00:00:00Z"}`)))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 1, store.pricingCalls["update"])
	require.Len(t, store.auditRecords, 1)
	require.NotNil(t, store.pricing[7].EffectiveTo, "the stored row carries the end date")
	assert.True(t, store.pricing[7].EffectiveTo.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)))
	assert.Contains(t, store.auditRecords[0].After, `"effective_to":"2027-01-01T00:00:00Z"`, "the journal records the new end date")
	assert.NotContains(t, store.auditRecords[0].Before, `"effective_to"`, "the row had no end date before")
}

// Provenance is server-owned on the way in: the body may only choose the
// operator-owned class, never the origin reference or the operator.
func TestCreatePricing_ProvenanceIgnoresBodyReferenceAndOperator(t *testing.T) {
	t.Run("forged reference and operator are ignored", func(t *testing.T) {
		store := newMockStore()
		h := newTestAdminH(store)
		router := pricingRouter(h)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing", []byte(
			`{"provider":"openai","model":"gpt-4o","input_per_m":1,"source":"manual","source_ref":"litellm#openai/gpt-4o","updated_by":"spoof@example.com"}`)))

		require.Equal(t, http.StatusCreated, rec.Code)
		row := store.pricing[1]
		require.NotNil(t, row)
		assert.Equal(t, adminstore.PricingSourceManual, row.Source)
		assert.Equal(t, adminstore.PricingOriginAdmin, row.SourceRef, "a client reference is not stored as provenance")
		assert.Equal(t, "root@example.com", row.UpdatedBy)
	})
	t.Run("local_gpu class is kept", func(t *testing.T) {
		store := newMockStore()
		h := newTestAdminH(store)
		router := pricingRouter(h)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing", []byte(
			`{"provider":"acme","model":"gpu-small","input_per_m":0,"source":"local_gpu"}`)))

		require.Equal(t, http.StatusCreated, rec.Code)
		row := store.pricing[1]
		require.NotNil(t, row)
		assert.Equal(t, adminstore.PricingSourceLocalGPU, row.Source, "an operator-owned class is a legitimate input")
		assert.Equal(t, adminstore.PricingOriginAdmin, row.SourceRef)
	})
}

// An omitted, null or empty source is no class request: create stores the
// manual class. The server-owned members are ignored, repeated or not.
func TestCreatePricing_OmissionRulesForClassAndProvenance(t *testing.T) {
	bodies := map[string]string{
		"omitted":  `{"provider":"openai","model":"gpt-4o","input_per_m":1}`,
		"null":     `{"provider":"openai","model":"gpt-4o","input_per_m":1,"source":null}`,
		"empty":    `{"provider":"openai","model":"gpt-4o","input_per_m":1,"source":""}`,
		"repeated": `{"provider":"openai","model":"gpt-4o","input_per_m":1,"source_ref":"a","source_ref":"b"}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			store := newMockStore()
			h := newTestAdminH(store)
			rec := httptest.NewRecorder()

			pricingRouter(h).ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing", []byte(body)))

			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			row := store.pricing[1]
			require.NotNil(t, row)
			assert.Equal(t, adminstore.PricingSourceManual, row.Source)
			assert.Equal(t, adminstore.PricingOriginAdmin, row.SourceRef)
			assert.Equal(t, "root@example.com", row.UpdatedBy)
		})
	}
}

// The body's source_ref and updated_by never reach the store: an edited
// row is stamped from the edited row and the authenticated operator, so a
// correction of catalog data becomes an operator-owned manual row.
func TestUpdatePricing_BodyProvenanceNeverReachesTheStore(t *testing.T) {
	store := newMockStore()
	row := seedPricingRow(store, 7)
	row.Source, row.SourceRef = adminstore.PricingSourceCatalog, "litellm#openai/gpt-4o"
	h := newTestAdminH(store)
	router := pricingRouter(h)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7", []byte(
		`{"input_per_m":3,"source_ref":"forged#x","updated_by":"spoof@example.com"}`)))

	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, store.pricingUpdates, 1)
	handed := store.pricingUpdates[0]
	assert.Nil(t, handed.SourceRef, "the body's reference is not passed on")
	assert.Nil(t, handed.UpdatedBy, "the body's operator is not passed on")
	stored := store.pricing[7]
	assert.Equal(t, adminstore.PricingSourceManual, stored.Source, "a manual correction is an operator override")
	assert.Equal(t, adminstore.PricingOriginAdmin, stored.SourceRef)
	assert.Equal(t, "root@example.com", stored.UpdatedBy)
}

// The journal and the mutation stand or fall together at the handler: when
// the store cannot journal, the write fails and nothing is reported stored.
func TestPricingCUD_JournalFailureRefusesMutation(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		store := newMockStore()
		store.insertAuditErr = errors.New("journal down")
		h := newTestAdminH(store)
		router := pricingRouter(h)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
			[]byte(`{"provider":"openai","model":"gpt-4o","input_per_m":0.5,"output_per_m":10}`)))

		require.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Empty(t, store.pricing, "the price is not stored without its journal")
		assert.Empty(t, store.auditRecords)
		assert.Empty(t, store.auditOutbox)
	})
	t.Run("update", func(t *testing.T) {
		store := newMockStore()
		store.insertAuditErr = errors.New("journal down")
		seedPricingRow(store, 7)
		h := newTestAdminH(store)
		router := pricingRouter(h)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7", []byte(`{"input_per_m":3}`)))

		require.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.InDelta(t, 2.5, store.pricing[7].InputPerM, 0, "the price keeps its value")
		assert.Equal(t, "previous@example.com", store.pricing[7].UpdatedBy)
		assert.Empty(t, store.auditRecords)
	})
	t.Run("delete", func(t *testing.T) {
		store := newMockStore()
		store.insertAuditErr = errors.New("journal down")
		seedPricingRow(store, 7)
		h := newTestAdminH(store)
		router := pricingRouter(h)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, rootPricingRequest(http.MethodDelete, "/api/pricing/7", nil))

		require.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Contains(t, store.pricing, int64(7), "the row is not deleted without its journal")
		assert.Empty(t, store.auditRecords)
	})
}

// A recognized member may occur once. The decoder matches a name without
// regard to case or escaping and lets a later member overwrite an earlier
// one, so a repetition could hide an invalid occurrence behind a valid one.
func TestPricingWrites_RejectRepeatedMember(t *testing.T) {
	cases := []struct {
		name, method, target, body, field string
	}{
		{"create: a folded name hides a negative rate", http.MethodPost, "/api/pricing",
			`{"provider":"openai","model":"gpt-4o","input_per_m":-1,"INPUT_PER_M":3}`, "input_per_m"},
		{"create: an escaped name hides a negative rate", http.MethodPost, "/api/pricing",
			`{"provider":"openai","model":"gpt-4o","input_per_m":-1,"\u0069nput_per_m":3}`, "input_per_m"},
		{"create: a folded name hides an imported class", http.MethodPost, "/api/pricing",
			`{"provider":"openai","model":"gpt-4o","input_per_m":1,"source":"catalog","\u017Fource":"manual"}`, "source"},
		{"create: the same name twice", http.MethodPost, "/api/pricing",
			`{"provider":"openai","model":"gpt-4o","provider":"acme","input_per_m":1}`, "provider"},
		{"update: a folded name hides a negative rate", http.MethodPut, "/api/pricing/7",
			`{"input_per_m":-1,"Input_Per_M":3}`, "input_per_m"},
		{"update: the same name twice", http.MethodPut, "/api/pricing/7",
			`{"input_per_m":3,"input_per_m":4}`, "input_per_m"},
		{"update: a folded name hides an imported class", http.MethodPut, "/api/pricing/7",
			`{"source":"catalog","\u017FOURCE":"manual"}`, "source"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newMockStore()
			if tc.method == http.MethodPut {
				seedPricingRow(store, 7)
			}
			h := newTestAdminH(store)
			rec := httptest.NewRecorder()

			pricingRouter(h).ServeHTTP(rec, rootPricingRequest(tc.method, tc.target, []byte(tc.body)))

			require.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.field, "the error names the repeated member")
			assert.Empty(t, store.pricingCalls, "nothing reaches the store")
			assert.Empty(t, store.auditRecords, "nothing is journalled")
			assert.NotContains(t, store.pricing, int64(1), "no row is created")
			if tc.method == http.MethodPut {
				row := store.pricing[7]
				require.NotNil(t, row)
				assert.InDelta(t, 2.5, row.InputPerM, 0, "the row keeps its value")
				assert.Equal(t, adminstore.PricingSourceManual, row.Source)
			}
		})
	}
}

// A member still decodes under any single spelling of its name.
func TestPricingWrites_AcceptSingleMemberInAnySpelling(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		store := newMockStore()
		h := newTestAdminH(store)
		rec := httptest.NewRecorder()

		pricingRouter(h).ServeHTTP(rec, rootPricingRequest(http.MethodPost, "/api/pricing",
			[]byte(`{"PROVIDER":"openai","Model":"gpt-4o","INPUT_PER_M":2.5,"\u006futput_per_m":10}`)))

		require.Equal(t, http.StatusCreated, rec.Code)
		row := store.pricing[1]
		require.NotNil(t, row)
		assert.Equal(t, "openai", row.Provider)
		assert.InDelta(t, 2.5, row.InputPerM, 0)
		assert.InDelta(t, 10, row.OutputPerM, 0)
	})
	t.Run("update", func(t *testing.T) {
		store := newMockStore()
		seedPricingRow(store, 7)
		h := newTestAdminH(store)
		rec := httptest.NewRecorder()

		pricingRouter(h).ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7",
			[]byte(`{"Input_Per_M":3}`)))

		require.Equal(t, http.StatusOK, rec.Code)
		assert.InDelta(t, 3, store.pricing[7].InputPerM, 0)
	})
}

// An edit that leaves a stored NaN on an untouched axis cannot be answered
// with a JSON entry. It is refused before anything is applied or
// journalled, and the error names the axis; setting it in the same request
// is the repair and returns an encodable entry.
func TestUpdatePricing_RefusesResultThatCannotBeReturned(t *testing.T) {
	store := newMockStore()
	seedPricingRow(store, 7).OutputPerM = math.NaN()
	h := newTestAdminH(store)
	router := pricingRouter(h)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7", []byte(`{"input_per_m":3}`)))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "output_per_m", "the error names the axis to set")
	assert.Contains(t, rec.Body.String(), "NaN")
	assert.Empty(t, store.auditRecords, "nothing is journalled")
	row := store.pricing[7]
	require.NotNil(t, row)
	assert.InDelta(t, 2.5, row.InputPerM, 0, "the refused edit changed nothing")
	assert.True(t, math.IsNaN(row.OutputPerM), "the stored NaN is left as it was")

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, rootPricingRequest(http.MethodPut, "/api/pricing/7", []byte(`{"input_per_m":3,"output_per_m":10}`)))

	require.Equal(t, http.StatusOK, rec.Code)
	var got adminstore.PricingEntry
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got), "the repair is answered with a JSON entry")
	assert.InDelta(t, 3, got.InputPerM, 0)
	assert.InDelta(t, 10, got.OutputPerM, 0)
	require.Len(t, store.auditRecords, 1)
	assert.Equal(t, "pricing_update", store.auditRecords[0].Action)
}
