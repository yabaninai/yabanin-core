package handlers

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/reireirei/yabanin/pkg/adminauth"
	adminstore "github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/clientip"
	"github.com/reireirei/yabanin/pkg/pricing"
)

// ListPricingHandler returns all pricing entries with optional provider/model filters.
func (h *AdminHandlers) ListPricingHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}

		opts := adminstore.ListPricingOptions{Active: true}

		if provider := r.URL.Query().Get("provider"); provider != "" {
			opts.Provider = provider
		}
		if model := r.URL.Query().Get("model"); model != "" {
			opts.Model = model
		}

		entries, err := h.store.ListPricing(r.Context(), opts)
		if err != nil {
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}

		writeJSON(w, http.StatusOK, entries)
	}
}

// pricingJournalStore is the capability the pricing mutations need: the
// store applies the change and its audit row in one transaction, so a
// committed price is never without its journal. Handlers type-assert for
// it, as the caps handlers do for their store; a store without it gets 501
// instead of an unjournalled write.
type pricingJournalStore interface {
	CreatePricingJournaled(ctx context.Context, p adminstore.CreatePricingParams, ev adminstore.PricingAudit) (*adminstore.PricingEntry, error)
	UpdatePricingJournaled(ctx context.Context, p adminstore.UpdatePricingParams, ev adminstore.PricingAudit) (before, after *adminstore.PricingEntry, err error)
	DeletePricingJournaled(ctx context.Context, id int64, ev adminstore.PricingAudit) (*adminstore.PricingEntry, error)
}

// pricingJournal returns the store's journaled-write capability, or nil
// after writing the 501 itself.
func (h *AdminHandlers) pricingJournal(w http.ResponseWriter, r *http.Request) pricingJournalStore {
	journal, ok := h.store.(pricingJournalStore)
	if !ok {
		h.respondError(w, r, fmt.Errorf("journaled pricing writes are not available on this store"), http.StatusNotImplemented)
		return nil
	}
	return journal
}

// pricingAudit stamps the operator behind a pricing mutation; the store
// completes the journal row from the rows the mutation touched.
func (h *AdminHandlers) pricingAudit(r *http.Request) adminstore.PricingAudit {
	return adminstore.PricingAudit{
		ID:        generateID(),
		AdminID:   adminIDFromContext(r),
		AdminName: adminNameFromContext(r),
		IPAddress: clientip.Extract(r.RemoteAddr, r.Header.Get("X-Forwarded-For"), r.Header.Get("X-Real-IP"), h.trustedProxies),
		Reason:    auditReason(r),
		CreatedAt: time.Now().UTC(),
	}
}

// clearPricingCache drops the serving pricer's in-memory prices after a
// models_pricing write so the next lookup reads the stored row.
func (h *AdminHandlers) clearPricingCache() {
	if h.dbPricer != nil {
		h.dbPricer.ClearCache()
	}
}

// pricingID parses the {id} route parameter, writing the 400 itself.
func (h *AdminHandlers) pricingID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	idStr := chi.URLParam(r, "id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		h.respondError(w, r, fmt.Errorf("invalid id: %s", idStr), http.StatusBadRequest)
		return 0, false
	}
	return id, true
}

// decodePricingBody decodes exactly one JSON object into dst, a pointer to
// a struct. A second value or any other text after the object is an error:
// a body the server read only in part must never be acknowledged as
// applied. A member dst recognizes may occur once: the decoder matches a
// name without regard to case or escaping and lets a later member overwrite
// an earlier one, so a repetition could hide an invalid occurrence behind a
// valid one. Unknown members are ignored.
func decodePricingBody(r *http.Request, dst any) error {
	members, err := readPricingMembers(json.NewDecoder(r.Body), pricingBodyNames(dst))
	if err != nil {
		return err
	}
	canonical, err := json.Marshal(members)
	if err != nil {
		return err
	}
	return json.Unmarshal(canonical, dst)
}

// pricingBodyNames lists the JSON member names the fields of dst declare.
func pricingBodyNames(dst any) []string {
	t := reflect.TypeOf(dst).Elem()
	names := make([]string, 0, t.NumField())
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			names = append(names, name)
		}
	}
	return names
}

// readPricingMembers reads one JSON object and returns the recognized
// members, each under its declared name and as written on the wire.
func readPricingMembers(dec *json.Decoder, names []string) (map[string]json.RawMessage, error) {
	opening, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if opening != json.Delim('{') {
		return nil, errors.New("expected a JSON object")
	}
	members := make(map[string]json.RawMessage)
	for dec.More() {
		if err := readPricingMember(dec, names, members); err != nil {
			return nil, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if err := requireJSONEOF(dec); err != nil {
		return nil, err
	}
	return members, nil
}

// readPricingMember reads the next member into members under its declared
// name, or skips a name dst does not recognize. A recognized name seen for
// the second time is an error.
func readPricingMember(dec *json.Decoder, names []string, members map[string]json.RawMessage) error {
	key, err := dec.Token()
	if err != nil {
		return err
	}
	var value json.RawMessage
	if err := dec.Decode(&value); err != nil {
		return err
	}
	name, ok := pricingMemberName(key, names)
	if !ok {
		return nil
	}
	if _, repeated := members[name]; repeated {
		return fmt.Errorf("member %q occurs more than once", name)
	}
	members[name] = value
	return nil
}

// requireJSONEOF fails on anything after the document the decoder consumed.
func requireJSONEOF(dec *json.Decoder) error {
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after the JSON document")
	}
	return nil
}

// pricingMemberName maps a member name to the declared name it decodes
// into, if any. The comparison is the decoder's own case-insensitive one,
// so it finds exactly the field a repetition would overwrite.
func pricingMemberName(key any, names []string) (string, bool) {
	text, _ := key.(string)
	for _, name := range names {
		if strings.EqualFold(text, name) {
			return name, true
		}
	}
	return "", false
}

// pricingCreateBody is the create request with each rate axis kept as its
// wire literal, so the bounds check sees the exact decimal the client sent.
// Of the provenance only the operator-owned class is an input; source_ref
// and updated_by are server-owned and never read from the body.
type pricingCreateBody struct {
	Provider       string          `json:"provider"`
	Model          string          `json:"model"`
	InputPerM      json.RawMessage `json:"input_per_m"`
	OutputPerM     json.RawMessage `json:"output_per_m"`
	CacheWritePerM json.RawMessage `json:"cache_write_per_m"`
	CacheReadPerM  json.RawMessage `json:"cache_read_per_m"`
	Source         string          `json:"source"`
}

// pricingUpdateBody is the partial-update request in the same literal form.
// source moves the row between the operator-owned classes; the origin
// reference and the operator are not inputs.
type pricingUpdateBody struct {
	InputPerM      json.RawMessage `json:"input_per_m"`
	OutputPerM     json.RawMessage `json:"output_per_m"`
	CacheWritePerM json.RawMessage `json:"cache_write_per_m"`
	CacheReadPerM  json.RawMessage `json:"cache_read_per_m"`
	EffectiveTo    *time.Time      `json:"effective_to"`
	Source         *string         `json:"source"`
}

// params validates the class and the rate literals. An omitted axis keeps
// create's zero default; an explicit null is refused.
func (b pricingCreateBody) params() (adminstore.CreatePricingParams, error) {
	p := adminstore.CreatePricingParams{Provider: b.Provider, Model: b.Model, Source: b.Source}
	if err := adminstore.ValidatePricingSourceClass(b.Source); err != nil {
		return p, err
	}
	for _, a := range []struct {
		field string
		raw   json.RawMessage
		dst   *float64
	}{
		{"input_per_m", b.InputPerM, &p.InputPerM},
		{"output_per_m", b.OutputPerM, &p.OutputPerM},
		{"cache_write_per_m", b.CacheWritePerM, &p.CacheWritePerM},
		{"cache_read_per_m", b.CacheReadPerM, &p.CacheReadPerM},
	} {
		v, err := adminstore.ParsePricingRate(a.field, a.raw)
		if err != nil {
			return p, err
		}
		if v != nil {
			*a.dst = *v
		}
	}
	return p, nil
}

// params validates the class and the rate literals; an omitted axis stays
// untouched.
func (b pricingUpdateBody) params(id int64) (adminstore.UpdatePricingParams, error) {
	p := adminstore.UpdatePricingParams{ID: id, EffectiveTo: b.EffectiveTo}
	if b.Source != nil {
		if err := adminstore.ValidatePricingSourceClass(*b.Source); err != nil {
			return p, err
		}
		p.Source = b.Source
	}
	for _, a := range []struct {
		field string
		raw   json.RawMessage
		dst   **float64
	}{
		{"input_per_m", b.InputPerM, &p.InputPerM},
		{"output_per_m", b.OutputPerM, &p.OutputPerM},
		{"cache_write_per_m", b.CacheWritePerM, &p.CacheWritePerM},
		{"cache_read_per_m", b.CacheReadPerM, &p.CacheReadPerM},
	} {
		v, err := adminstore.ParsePricingRate(a.field, a.raw)
		if err != nil {
			return p, err
		}
		*a.dst = v
	}
	return p, nil
}

// CreatePricingHandler creates a new pricing entry. This is the manual
// entry path: rate axes must lie in [0, 9999.999999] as written, and the
// row is stored with server-owned provenance and journalled in the same
// transaction (X-Audit-Reason supplies the reason; a missing reason still
// journals).
func (h *AdminHandlers) CreatePricingHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}

		var body pricingCreateBody
		if err := decodePricingBody(r, &body); err != nil {
			h.respondError(w, r, fmt.Errorf("invalid request body: %w", err), http.StatusBadRequest)
			return
		}
		if body.Provider == "" || body.Model == "" {
			h.respondError(w, r, fmt.Errorf("provider and model are required"), http.StatusBadRequest)
			return
		}
		req, err := body.params()
		if err != nil {
			h.respondError(w, r, err, http.StatusBadRequest)
			return
		}
		journal := h.pricingJournal(w, r)
		if journal == nil {
			return
		}

		entry, err := journal.CreatePricingJournaled(r.Context(), req, h.pricingAudit(r))
		if err != nil {
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}

		h.clearPricingCache()
		writeJSON(w, http.StatusCreated, entry)
	}
}

// UpdatePricingHandler partially updates a pricing entry. Set rate axes are
// bounds-checked like create, and source may move the row between the two
// operator-owned classes. A patch with no editable field is a 400: it is
// never turned into a provenance-only write. The store journals the edit
// with the before side read under the row lock.
func (h *AdminHandlers) UpdatePricingHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}

		id, ok := h.pricingID(w, r)
		if !ok {
			return
		}

		var body pricingUpdateBody
		if err := decodePricingBody(r, &body); err != nil {
			h.respondError(w, r, fmt.Errorf("invalid request body: %w", err), http.StatusBadRequest)
			return
		}
		req, err := body.params(id)
		if err != nil {
			h.respondError(w, r, err, http.StatusBadRequest)
			return
		}
		if !req.HasEditableFields() {
			h.respondError(w, r, fmt.Errorf("no fields to update"), http.StatusBadRequest)
			return
		}
		journal := h.pricingJournal(w, r)
		if journal == nil {
			return
		}

		_, entry, err := journal.UpdatePricingJournaled(r.Context(), req, h.pricingAudit(r))
		if err != nil {
			h.respondError(w, r, err, pricingWriteStatus(err))
			return
		}

		h.clearPricingCache()
		writeJSON(w, http.StatusOK, entry)
	}
}

// pricingWriteStatus is the response status of a failed pricing write: a
// stored result the API could not return is for the client to repair, so
// its message is sent with a 400; any other failure stays a 500 whose
// storage detail is not echoed.
func pricingWriteStatus(err error) int {
	if errors.Is(err, adminstore.ErrPricingUnrepresentable) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// DeletePricingHandler permanently removes a pricing entry. The removed
// revision is journalled as the before side in the same transaction; a
// delete has no after side.
func (h *AdminHandlers) DeletePricingHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}

		id, ok := h.pricingID(w, r)
		if !ok {
			return
		}
		journal := h.pricingJournal(w, r)
		if journal == nil {
			return
		}

		if _, err := journal.DeletePricingJournaled(r.Context(), id, h.pricingAudit(r)); err != nil {
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}

		h.clearPricingCache()
		w.WriteHeader(http.StatusNoContent)
	}
}

// ImportPricingHandler previews or applies a catalog import. Prices are global,
// so only a root admin may call it. The route group also requires root.
func (h *AdminHandlers) ImportPricingHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}
		isRoot, _ := r.Context().Value(adminauth.ContextKeyIsRoot{}).(bool)
		if !isRoot {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mode := r.URL.Query().Get("mode")
		if mode == "" {
			mode = "dry_run"
		}
		if mode != "dry_run" && mode != "apply" {
			h.respondError(w, r, fmt.Errorf("mode must be dry_run or apply"), http.StatusBadRequest)
			return
		}
		var body struct {
			Catalog    pricing.PriceFile            `json:"catalog"`
			Map        []adminstore.CatalogPriceMap `json:"map"`
			OnlyMapped bool                         `json:"only_mapped"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			h.respondError(w, r, fmt.Errorf("invalid request body: %w", err), http.StatusBadRequest)
			return
		}
		result, err := h.store.ImportCatalogPricing(r.Context(), body.Catalog, body.Map, body.OnlyMapped, mode == "apply", adminNameFromContext(r))
		if err != nil {
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}
		if mode == "apply" {
			h.clearPricingCache()
			h.auditLogAction(r, "pricing_import", "models_pricing", fmt.Sprintf("created=%d unchanged=%d", result.Created, result.Unchanged))
		}
		writeJSON(w, http.StatusOK, result)
	}
}

// ExportPricingCSVHandler returns pricing data as CSV for finance/audit.
func (h *AdminHandlers) ExportPricingCSVHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.requireStore(w, r) {
			return
		}

		entries, err := h.store.ListPricing(r.Context(), adminstore.ListPricingOptions{Active: true})
		if err != nil {
			h.respondError(w, r, err, http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "text/csv")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=pricing_%s.csv", time.Now().Format("2006-01-02")))

		cw := csv.NewWriter(w)
		defer cw.Flush()

		// Header row
		if err := cw.Write([]string{"id", "provider", "model", "input_per_m", "output_per_m", "cache_write_per_m", "cache_read_per_m", "effective_from"}); err != nil {
			return
		}

		for _, e := range entries {
			if err := cw.Write([]string{
				strconv.FormatInt(e.ID, 10),
				e.Provider,
				e.Model,
				fmt.Sprintf("%.6f", e.InputPerM),
				fmt.Sprintf("%.6f", e.OutputPerM),
				fmt.Sprintf("%.6f", e.CacheWritePerM),
				fmt.Sprintf("%.6f", e.CacheReadPerM),
				e.EffectiveFrom.Format("2006-01-02T15:04:05Z"),
			}); err != nil {
				return
			}
		}
	}
}
