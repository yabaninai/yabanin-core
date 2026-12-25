package handlers

// HTTP surface for the dimensional meter registry, observation ingest and
// scoped component read over pkg/adminstore. The org is always the
// server-selected scope, reduced to the organization's UUID identity: a
// payload may repeat its tenant but never choose an org, and a caller
// without access to the org gets a bare 404 before any store call. No
// value is converted here; tenant_id defaults to the org id, and window
// bounds are echoed in UTC.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/dimensions"
)

// maxDimensionalObservations bounds one delivery.
const maxDimensionalObservations = 1000

// maxDimensionalPage bounds the page number so the OFFSET arithmetic can
// neither overflow nor skip an unbounded number of rows.
const maxDimensionalPage = 1_000_000

// The two request schemas: the member names the typed decoder binds, so
// the strict walk refuses a key that differs from one only in case. The
// components array is capped in the walk, before the typed decode
// allocates a struct per element; the coverage_meters array of a component
// shares that cap, one number for every array of a delivery.
var (
	dimensionalMeterSchema        = jsonSchemaOf(adminstore.DimensionalMeter{})
	dimensionalObservationsSchema = cappedObservationsSchema()
)

func cappedObservationsSchema() *jsonSchema {
	schema := jsonSchemaOf(dimensionalObservationsBody{})
	components := schema.members["components"]
	components.capped(maxDimensionalObservations, "components per delivery")
	components.elem.members["coverage_meters"].capped(maxDimensionalObservations, "coverage_meters per component")
	return schema
}

// DimensionalStore is the narrow capability behind the dimensional routes
// (type-asserted from StoreInterface like the currencies capabilities).
// Stores that predate the registry answer 501 instead of degrading.
type DimensionalStore interface {
	RegisterDimensionalMeter(ctx context.Context, orgID string, m adminstore.DimensionalMeter) (adminstore.DimensionalMeter, bool, error)
	ListDimensionalMeters(ctx context.Context, orgID string) ([]adminstore.DimensionalMeter, error)
	IngestDimensionalObservations(ctx context.Context, orgID string, components []dimensions.Component) (adminstore.DimensionalIngestResult, error)
	QueryDimensionalComponents(ctx context.Context, orgID string, q adminstore.DimensionalComponentQuery) ([]dimensions.Component, int64, error)
}

func (h *AdminHandlers) dimensionalStore(w http.ResponseWriter, r *http.Request) (DimensionalStore, bool) {
	if !h.requireStore(w, r) {
		return nil, false
	}
	store, ok := h.store.(DimensionalStore)
	if !ok {
		h.respondError(w, r, fmt.Errorf("dimensional store not available"), http.StatusNotImplemented)
		return nil, false
	}
	return store, true
}

// decodeDimensionalBody reads the whole body through the router's wire
// limit, walks it against schema and decodes exactly one JSON object into
// v. An unknown field, a key that differs from a field name only in case
// and an instant that would not convert exactly are refused rather than
// repaired, so a misspelled key can never silently turn a quantity into an
// absent (unknown) value.
func decodeDimensionalBody(w http.ResponseWriter, r *http.Request, v any, schema *jsonSchema) bool {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		status, message := http.StatusBadRequest, "the request body could not be read"
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status, message = http.StatusRequestEntityTooLarge, "the request body exceeds the wire limit"
		}
		writeJSON(w, status, apiError{Error: message})
		return false
	}
	if err := checkStrictJSON(raw, schema); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return false
	}
	normalized, err := normalizeDimensionalJSON(raw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "malformed JSON body: " + err.Error()})
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(normalized))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "malformed JSON body: " + err.Error()})
		return false
	}
	return true
}

func normalizeDimensionalJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

// dimensionalScope parses the query string itself, because r.URL.Query()
// drops a pair that does not percent-decode and would leave that parameter
// absent. It then reduces org_id to the organization's identity and gates
// the caller on it. The canonical id is the one value every later step
// keys on — the store scope, the default tenant and the response echo — so
// spellings of one UUID cannot split them.
func (h *AdminHandlers) dimensionalScope(w http.ResponseWriter, r *http.Request, perm adminstore.Permission) (url.Values, string, bool) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "the query string is malformed: a value does not percent-decode"})
		return nil, "", false
	}
	orgID, err := adminstore.CanonicalOrgID(values.Get("org_id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return nil, "", false
	}
	if !h.requireOrgRead(w, r, orgID, perm) {
		return nil, "", false
	}
	return values, orgID, true
}

// DimensionalMetersRegister handles POST /api/admin/meters?org_id=.
func (h *AdminHandlers) DimensionalMetersRegister() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		store, ok := h.dimensionalStore(w, r)
		if !ok {
			return
		}
		_, orgID, ok := h.dimensionalScope(w, r, adminstore.PermBudgetsManage)
		if !ok {
			return
		}
		var meter adminstore.DimensionalMeter
		if !decodeDimensionalBody(w, r, &meter, dimensionalMeterSchema) {
			return
		}
		if meter.Version != 0 {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "version is assigned by the registry and must not be supplied"})
			return
		}
		if err := meter.Validate(); err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
			return
		}
		stored, created, err := store.RegisterDimensionalMeter(r.Context(), orgID, meter)
		if err != nil {
			h.respondError(w, r, fmt.Errorf("register dimensional meter: %w", err), http.StatusInternalServerError)
			return
		}
		h.auditLogActionDiff(r, "dimensional_meter_register", "dimensions/meters",
			fmt.Sprintf("meter=%s unit=%s version=%d created=%t", stored.Meter, stored.Unit, stored.Version, created), nil, stored)
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeJSON(w, status, stored)
	}
}

// DimensionalMetersList handles GET /api/admin/meters?org_id=.
func (h *AdminHandlers) DimensionalMetersList() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		store, ok := h.dimensionalStore(w, r)
		if !ok {
			return
		}
		_, orgID, ok := h.dimensionalScope(w, r, adminstore.PermAnalyticsRead)
		if !ok {
			return
		}
		meters, err := store.ListDimensionalMeters(r.Context(), orgID)
		if err != nil {
			h.respondError(w, r, fmt.Errorf("list dimensional meters: %w", err), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, dimensionalMetersResponse{OrgID: orgID, Meters: meters})
	}
}

type dimensionalMetersResponse struct {
	OrgID  string                        `json:"org_id"`
	Meters []adminstore.DimensionalMeter `json:"meters"`
}

// dimensionalObservationsBody is the POST /api/admin/dimensions/observations
// request. tenant_id defaults to the org and is stamped on every component.
type dimensionalObservationsBody struct {
	TenantID   string                 `json:"tenant_id"`
	Components []dimensions.Component `json:"components"`
}

// DimensionalObservationsIngest handles POST
// /api/admin/dimensions/observations?org_id=.
func (h *AdminHandlers) DimensionalObservationsIngest() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		store, ok := h.dimensionalStore(w, r)
		if !ok {
			return
		}
		values, orgID, ok := h.dimensionalScope(w, r, adminstore.PermBudgetsManage)
		if !ok {
			return
		}
		body, ok := decodeDimensionalObservations(w, r)
		if !ok {
			return
		}
		tenant, err := dimensionalDeliveryTenant(values["tenant_id"], body.TenantID, orgID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
			return
		}
		if err := bindDimensionalTenant(body.Components, tenant); err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
			return
		}
		result, err := store.IngestDimensionalObservations(r.Context(), orgID, body.Components)
		if err != nil {
			h.writeDimensionalRefusal(w, r, "ingest dimensional observations", err)
			return
		}
		h.auditLogAction(r, "dimensional_observations_ingest", "dimensions/observations",
			fmt.Sprintf("received=%d stored=%d deduplicated=%d", result.Received, result.Stored, result.Deduplicated))
		writeJSON(w, http.StatusOK, result)
	}
}

func decodeDimensionalObservations(w http.ResponseWriter, r *http.Request) (dimensionalObservationsBody, bool) {
	var body dimensionalObservationsBody
	if !decodeDimensionalBody(w, r, &body, dimensionalObservationsSchema) {
		return body, false
	}
	if len(body.Components) == 0 {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "components is required"})
		return body, false
	}
	return body, true
}

// dimensionalDeliveryTenant resolves the tenant a delivery is filed under:
// the body's tenant_id, defaulting to the org id. A tenant_id query
// parameter never selects the tenant: when present, every one of its values
// must equal the delivery tenant, so no caller can believe it filed under
// another one.
func dimensionalDeliveryTenant(queryTenants []string, bodyTenant, orgID string) (string, error) {
	tenant := bodyTenant
	if tenant == "" {
		tenant = orgID
	}
	for _, value := range queryTenants {
		if value != tenant {
			return "", fmt.Errorf("tenant_id query parameter %q differs from the delivery tenant %q: send tenant_id in the body, or omit the query parameter", value, tenant)
		}
	}
	return tenant, nil
}

// bindDimensionalTenant stamps the request tenant on every component: a
// payload may repeat the tenant but never choose another one.
func bindDimensionalTenant(components []dimensions.Component, tenant string) error {
	for i := range components {
		if components[i].TenantID != "" && components[i].TenantID != tenant {
			return fmt.Errorf("component %d carries tenant %q but the delivery tenant is %q", i, components[i].TenantID, tenant)
		}
		components[i].TenantID = tenant
	}
	return nil
}

type dimensionalConflict struct {
	TenantID    string `json:"tenant_id"`
	EventID     string `json:"event_id"`
	ComponentID string `json:"component_id"`
	Field       string `json:"field"`
}

type dimensionalConflictBody struct {
	Error    string              `json:"error"`
	Conflict dimensionalConflict `json:"conflict"`
}

// writeDimensionalRefusal maps a typed store refusal to its status: a
// replay identity stored with a different payload is 409 with the differing
// field, a contract violation is 400, a registry or lineage refusal is 422,
// and anything else stays a 500.
func (h *AdminHandlers) writeDimensionalRefusal(w http.ResponseWriter, r *http.Request, action string, err error) {
	var conflict *adminstore.DimensionalReplayConflictError
	if errors.As(err, &conflict) {
		writeJSON(w, http.StatusConflict, dimensionalConflictBody{Error: err.Error(), Conflict: dimensionalConflict{
			TenantID: conflict.TenantID, EventID: conflict.EventID, ComponentID: conflict.ComponentID, Field: conflict.Field}})
		return
	}
	status := http.StatusInternalServerError
	var invalid *dimensions.ValidationError
	var unit *adminstore.DimensionalMeterUnitError
	var target *adminstore.DimensionalCorrectionTargetError
	var bind *adminstore.DimensionalLineageBindError
	var legacy *adminstore.DimensionalLegacyCorrectionError
	switch {
	case errors.As(err, &invalid):
		status = http.StatusBadRequest
	case errors.As(err, &unit), errors.As(err, &target), errors.As(err, &bind), errors.As(err, &legacy):
		status = http.StatusUnprocessableEntity
	}
	if status == http.StatusInternalServerError {
		h.respondError(w, r, fmt.Errorf("%s: %w", action, err), status)
		return
	}
	writeJSON(w, status, apiError{Error: err.Error()})
}

// dimensionalComponentRecord is one stored component on the wire with the
// external ID a CSV import filed it under; the ID is absent on every other
// row.
type dimensionalComponentRecord struct {
	dimensions.Component
	CSVExternalID string `json:"csv_external_id,omitempty"`
}

// dimensionalComponentRecords puts the stored rows on the wire.
func dimensionalComponentRecords(components []dimensions.Component) []dimensionalComponentRecord {
	records := make([]dimensionalComponentRecord, len(components))
	for i := range components {
		records[i] = dimensionalComponentRecord{Component: components[i], CSVExternalID: components[i].CSVExternalID}
	}
	return records
}

// dimensionalComponentsResponse is the scoped read: the stored rows by
// value, the scope they were read under and the window applied.
type dimensionalComponentsResponse struct {
	OrgID         string                       `json:"org_id"`
	TenantID      string                       `json:"tenant_id"`
	RequestID     string                       `json:"request_id,omitempty"`
	CSVExternalID string                       `json:"csv_external_id,omitempty"`
	Meter         string                       `json:"meter,omitempty"`
	Unit          string                       `json:"unit,omitempty"`
	From          *time.Time                   `json:"from,omitempty"`
	To            *time.Time                   `json:"to,omitempty"`
	Total         int64                        `json:"total"`
	Components    []dimensionalComponentRecord `json:"components"`
}

// DimensionalComponentsQuery handles GET /api/admin/dimensions/components.
func (h *AdminHandlers) DimensionalComponentsQuery() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		store, ok := h.dimensionalStore(w, r)
		if !ok {
			return
		}
		values, orgID, ok := h.dimensionalScope(w, r, adminstore.PermAnalyticsRead)
		if !ok {
			return
		}
		query, err := parseDimensionalComponentQuery(values, orgID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
			return
		}
		components, total, err := store.QueryDimensionalComponents(r.Context(), orgID, query)
		if err != nil {
			h.writeDimensionalReadRefusal(w, r, err)
			return
		}
		response := dimensionalComponentsResponse{
			OrgID: orgID, TenantID: query.TenantID, RequestID: query.RequestID, CSVExternalID: query.CSVExternalID,
			Meter: query.Group.Meter, Unit: query.Group.Unit,
			From: dimensionalBound(query.From), To: dimensionalBound(query.To),
			Total: total, Components: dimensionalComponentRecords(components),
		}
		// The page is encoded before the status line goes out: a stored row
		// with an instant that has no JSON form must be a 500, never a 200
		// followed by an empty body.
		payload, err := json.Marshal(response)
		if err != nil {
			h.respondError(w, r, fmt.Errorf("encode dimensional components: %w", err), http.StatusInternalServerError)
			return
		}
		writeJSONPayload(w, http.StatusOK, payload)
	}
}

// writeJSONPayload writes an already-encoded document the way writeJSON
// does, for a response whose encoding can fail: the status is decided
// before the first byte goes out.
func writeJSONPayload(w http.ResponseWriter, status int, payload []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(payload, '\n'))
}

// writeDimensionalReadRefusal answers the typed empty-window refusal with
// the store's message; every other store error stays a generic 500.
func (h *AdminHandlers) writeDimensionalReadRefusal(w http.ResponseWriter, r *http.Request, err error) {
	var window *adminstore.DimensionalWindowError
	if errors.As(err, &window) {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	h.respondError(w, r, fmt.Errorf("query dimensional components: %w", err), http.StatusInternalServerError)
}

func parseDimensionalComponentQuery(values url.Values, orgID string) (adminstore.DimensionalComponentQuery, error) {
	page, err := parseDimensionalPage(values)
	if err != nil {
		return adminstore.DimensionalComponentQuery{}, err
	}
	externalID, err := parseDimensionalExternalID(values)
	if err != nil {
		return adminstore.DimensionalComponentQuery{}, err
	}
	group, err := parseDimensionalMeterUnitFilter(values)
	if err != nil {
		return adminstore.DimensionalComponentQuery{}, err
	}
	query := adminstore.DimensionalComponentQuery{
		TenantID: values.Get("tenant_id"), RequestID: values.Get("request_id"), CSVExternalID: externalID, Group: group, PageFilter: page,
	}
	if query.TenantID == "" {
		query.TenantID = orgID
	}
	for _, bound := range []struct {
		name string
		dst  *time.Time
	}{{"from", &query.From}, {"to", &query.To}} {
		parsed, err := parseDimensionalBound(values, bound.name)
		if err != nil {
			return query, err
		}
		*bound.dst = parsed
	}
	// [from, to) is empty once from reaches to; an open bound never takes
	// part, and the bounds compare as parsed instants, never as text.
	if !query.From.IsZero() && !query.To.IsZero() && !query.From.Before(query.To) {
		return query, fmt.Errorf("from must be before to: the [from, to) window would be empty")
	}
	return query, nil
}

// parseDimensionalExternalID converts the CSV external ID filter: an
// absent parameter reads every row, while a present one must be a single
// non-empty identifier, the rule the import files a row under.
func parseDimensionalExternalID(values url.Values) (string, error) {
	given, present := values["csv_external_id"]
	if !present {
		return "", nil
	}
	if len(given) != 1 || given[0] == "" {
		return "", fmt.Errorf("csv_external_id must be given once with a non-empty value (omit it to read every row)")
	}
	return given[0], dimensions.ValidateIdentifier("csv_external_id", given[0])
}

// parseDimensionalPage keeps the package default and clamp for page_size
// and refuses a page number beyond the documented maximum.
func parseDimensionalPage(values url.Values) (adminstore.PageFilter, error) {
	page, _ := strconv.Atoi(values.Get("page"))
	if page > maxDimensionalPage {
		return adminstore.PageFilter{}, fmt.Errorf("page must be at most %d", maxDimensionalPage)
	}
	pageSize, _ := strconv.Atoi(values.Get("page_size"))
	return adminstore.NewPageFilter(page, pageSize), nil
}

// parseDimensionalBound converts one window bound: an absent parameter
// leaves the bound open, while a present one must be a single non-empty
// instant of the lossless wire profile. The text is checked before
// time.Parse because Go also reads looser spellings: a one-digit hour, a
// comma fraction, an offset hour of 24, a tenth fraction digit.
func parseDimensionalBound(values url.Values, name string) (time.Time, error) {
	given, present := values[name]
	if !present {
		return time.Time{}, nil
	}
	if len(given) != 1 || given[0] == "" {
		return time.Time{}, fmt.Errorf("%s must be given once with a non-empty value (omit it for an open bound)", name)
	}
	if err := dimensions.ValidateWireInstant(name, given[0]); err != nil {
		return time.Time{}, err
	}
	parsed, err := time.Parse(time.RFC3339Nano, given[0])
	if err != nil {
		return time.Time{}, fmt.Errorf("%s is not a valid RFC3339 timestamp", name)
	}
	// A zero time means "open bound" downstream, so the one instant that
	// parses to it cannot be sent as a bound.
	if parsed.IsZero() {
		return time.Time{}, fmt.Errorf("%s must not be the zero instant 0001-01-01T00:00:00Z (omit it for an open bound)", name)
	}
	// The bound is echoed in UTC, and the JSON form carries a four-digit
	// year only.
	if utc := parsed.UTC(); !dimensions.JSONRepresentableInstant(utc) {
		return time.Time{}, fmt.Errorf("%s must have a UTC year between 0000 and 9999", name)
	}
	return parsed.UTC(), nil
}

// dimensionalBound exports a set window bound; an open bound stays absent
// in the response rather than reading as the zero time.
func dimensionalBound(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
