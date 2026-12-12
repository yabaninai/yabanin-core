package adminstore

// CM-00-02 + CM-00-03 persistence leaf: additive per-request dimensional
// cost-component storage with exact replay dedup, classified replay
// conflicts and append-only correction lineage, over the validated
// pkg/dimensions contract
// (plans/ui-delivery-20261110/MULTIDIMENSIONAL-ACCOUNTING.md). Analytics,
// API wiring and UI are later packets, so this store has no production
// caller yet by design.
//
// Scope policy (IP-SCOPE): the org is server-selected storage scope — the
// caller passes the authenticated org id and every statement runs inside
// withPolicyTx (org GUC + explicit WHERE org_id, the policydecisions.go
// contract; migration 0035 RLS org_isolation is the fail-closed safety
// net). Components carry no org field, so a payload can never choose its
// own storage scope, and no caller input can widen a read: the tenant id is
// a required filter, never an optional one, and reads return only that
// tenant's rows within the org scope.
//
// Decimal carrier policy (IP-METER): quantities and bounds travel as
// canonical decimal text (dimensions.Decimal.String ⇄ ParseDecimal, the
// documented lossless roundtrip). NULL means absent/unknown and can never
// read as zero; an explicit zero is stored as '0'. No float ever touches
// the path.
//
// Instant carrier policy: every instant splits into its true mathematical
// Unix second plus a nanosecond fraction, both of which carry exactly:
// timestamptz would truncate at microseconds; an int64-nanosecond column
// wraps for instants past ~year 2262; and even a bigint seconds column
// aliases mod 2^64 — time.Time can represent seconds below the int64
// seconds floor, where time.Time.Unix silently wraps (one second before
// time.Unix(math.MinInt64, 0) reads back as math.MaxInt64), so the stored
// second is corrected to the true value and kept as arbitrary-precision
// numeric to stay chronologically monotonic. The fraction never wraps.
// Reading back wraps the second into its int64 congruence class and
// time.Unix(sec, frac) reconstructs the exact instant; the composite
// (seconds DESC, fraction DESC) page ordering is the exact instant order.
//
// Replay policy (CM-00-03): the (org_id, tenant_id, event_id, component_id)
// primary key is the delivery identity, and the INSERT itself carries
// "ON CONFLICT ON CONSTRAINT dimensional_components_pkey DO NOTHING". A
// duplicate identity never errors the statement — a plain INSERT that hit
// the unique key would leave the transaction aborted (SQLSTATE 25P02) and
// make any same-transaction classification read impossible. ON CONFLICT
// keeps the transaction usable: concurrent duplicates serialize on the key
// (the loser waits for the winner's commit), the skip fires, and
// RowsAffected reports 0. The loser then reads the committed winner in the
// same transaction and classifies: an identical replay — every immutable
// field equal in its canonical carrier — deduplicates (no error, no second
// row, no doubled quantity); any differing field is a typed conflict
// (DimensionalReplayConflictError) and never stores as an update. Stored
// rows are immutable; corrections are explicit new components. One
// admission always wins, the losers deduplicate or conflict, and a quantity
// is never double-counted.
//
// Correction lineage policy (CM-00-03): a corrected component must reference
// a predecessor that resolves to exactly one stored row in its own tenant
// inside the org scope, and the pair must be compatible (the correction's
// event_id differs from the predecessor's; meter and unit match, the
// value-binding contract of dimensions.BindCorrection). Missing, ambiguous
// (the referenced component_id matches several same-tenant rows),
// cross-tenant and pair-incompatible references are typed rejections
// (DimensionalCorrectionTargetError); a rejected lineage fails inside the
// insert's transaction, so the whole batch rolls back. An accepted
// correction permanently records the resolved predecessor's event_id in
// corrects_event_id (migration 0036), so the binding survives later
// same-tenant admissions that make the bare component_id ambiguous —
// repeated component_ids stay legal, and the stored binding, not a
// re-resolution, defines what a correction corrects. Rows admitted before
// that column existed whose reference cannot be resolved to exactly one
// candidate are replayed fail-closed (DimensionalLegacyCorrectionError):
// lineage is never guessed. Predecessor rows are never updated or deleted —
// lineage is append-only.

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

// DimensionalComponentFilters narrows the org+tenant read. Empty strings
// mean "no filter"; values are bound placeholders, never interpolated.
// CSVExternalID selects the rows the CSV import filed under that external
// ID, so a delivery of unknown outcome can be reconciled through the read.
type DimensionalComponentFilters struct {
	EventID       string
	RequestID     string
	ComponentID   string
	Meter         string
	CSVExternalID string

	PageFilter
}

// withDefaultPage normalizes the page the same way PolicyDecisionFilters
// does, so an unset page cannot turn into a zero LIMIT.
func (f DimensionalComponentFilters) withDefaultPage() DimensionalComponentFilters {
	if f.PageSize > 0 {
		return f
	}
	f.PageFilter = NewPageFilter(f.Page, f.PageSize)
	return f
}

// dimensionalComponentColumns is the canonical explicit SELECT list (the
// explicit-column compatibility pattern: a later migration can never rewrite
// these readers' positional contract). created_at is storage metadata the
// component contract does not carry, so it stays out of the list.
// csv_external_id is the identity a CSV import filed the row under, NULL on
// every other row; it is read back so the API can tell two otherwise equal
// deliveries apart and answer for one external ID.
const dimensionalComponentColumns = `tenant_id, event_id, component_id, request_id, task_id,
	meter, unit, quantity_text, bounds_lower_text, bounds_upper_text,
	source_kind, source_ref, method, formula, factor_version,
	event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos,
	boundary, allocation_basis,
	precision_kind, lifecycle, corrects_component_id, coverage_meters, csv_external_id`

// dimensionalInsertSQL binds one validated component row, org scope first.
// The DO NOTHING clause is the replay protocol's arbiter, not an error
// path: targeting the delivery-identity primary key by CONSTRAINT name, a
// duplicate identity is a no-op that leaves the transaction usable (a
// plain failed INSERT would abort it with SQLSTATE 25P02), while every
// other unique violation — a different constraint, a different SQLSTATE —
// still surfaces as a loud statement error. Concurrent duplicates
// serialize on the key: the loser waits for the winner's commit before the
// skip fires, so the subsequent classification read sees the committed row.
const dimensionalInsertSQL = `INSERT INTO dimensional_components (
	org_id, tenant_id, event_id, component_id, request_id, task_id,
	meter, unit, quantity_text, bounds_lower_text, bounds_upper_text,
	source_kind, source_ref, method, formula, factor_version,
	event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos,
	boundary, allocation_basis,
	precision_kind, lifecycle, corrects_component_id, coverage_meters
) VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14,
	$15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26)
ON CONFLICT ON CONSTRAINT dimensional_components_pkey DO NOTHING`

// decimalToText maps a component decimal to its stored canonical text; nil
// stays nil (absent/unknown), an explicit zero becomes '0'.
func decimalToText(d *dimensions.Decimal) *string {
	if d == nil {
		return nil
	}
	s := d.String()
	return &s
}

// decimalFromText parses stored canonical text back into an exact Decimal.
// The bool reports presence: a nil column is absent/unknown — (nil, false,
// nil), never an error and never a silent zero; a stored value that no
// longer parses is a corrupted-row error.
func decimalFromText(s *string) (*dimensions.Decimal, bool, error) {
	if s == nil {
		return nil, false, nil
	}
	d, err := dimensions.ParseDecimal(*s)
	if err != nil {
		return nil, false, fmt.Errorf("stored decimal %q: %w", *s, err)
	}
	return &d, true, nil
}

// dimensionalBoundText extracts one side of the validated bounds; nil bounds
// stay nil on both sides.
func dimensionalBoundText(b *dimensions.Bounds, lower bool) *string {
	if b == nil {
		return nil
	}
	if lower {
		return decimalToText(b.Lower)
	}
	return decimalToText(b.Upper)
}

// dimensionalBounds maps the stored bound texts back, reporting presence the
// same way as decimalFromText. Validated rows always
// carry both sides, so a one-sided stored row surfaces as a one-sided bounds
// value that the component contract's Validate rejects at the end of the
// scan, instead of reading as a silent range.
func dimensionalBounds(lo, hi *string) (*dimensions.Bounds, bool, error) {
	if lo == nil && hi == nil {
		return nil, false, nil
	}
	lower, _, err := decimalFromText(lo)
	if err != nil {
		return nil, false, fmt.Errorf("bounds lower: %w", err)
	}
	upper, _, err := decimalFromText(hi)
	if err != nil {
		return nil, false, fmt.Errorf("bounds upper: %w", err)
	}
	return &dimensions.Bounds{Lower: lower, Upper: upper}, true, nil
}

// coverageOrEmpty maps nil/empty coverage onto the empty-array carrier so a
// non-coverage row never trips the NOT NULL coverage column.
func coverageOrEmpty(m []string) []string {
	if len(m) == 0 {
		return []string{}
	}
	return m
}

// dimensionalSecondsPerWrap is 2^64: time.Time.Unix silently wraps by this
// period for instants whose true second falls below the int64 seconds floor
// (the internal second counter reaches further down than Unix seconds).
var dimensionalSecondsPerWrap = new(big.Int).Lsh(big.NewInt(1), 64)

// dimensionalSecondFloor is the oldest instant whose Unix second still fits
// int64 exactly; anything Before it aliases mod 2^64 in time.Time.Unix.
var dimensionalSecondFloor = time.Unix(math.MinInt64, 0).UTC()

// dimensionalFractionNanos narrows the time package's nanosecond fraction
// onto the stored int32 carrier. Nanosecond() is documented to return the
// sub-second fraction in [0, 999999999] — inside int32 for every instant —
// so the conversion is exact and never changes precision; the guard is
// unreachable defense that refuses to truncate if the documented range
// were ever violated.
func dimensionalFractionNanos(t time.Time) int32 {
	n := t.Nanosecond()
	if n < 0 || n > math.MaxInt32 {
		panic(fmt.Sprintf("time fraction %d is outside the documented [0,999999999] range", n))
	}
	return int32(n)
}

// dimensionalInstantArgs splits one instant into its (true second as
// numeric text, nanosecond fraction) carrier. The fraction is exact for
// every time.Time (Go normalizes pre-epoch instants onto a floored second
// with a non-negative fraction) and never wraps; the second is corrected
// by -2^64 exactly when Unix wrapped, so the stored key is the true
// mathematical second and numeric ordering stays chronological.
func dimensionalInstantArgs(t time.Time) (string, int32) {
	sec := t.Unix()
	if t.Before(dimensionalSecondFloor) {
		corrected := new(big.Int).Sub(big.NewInt(sec), dimensionalSecondsPerWrap)
		return corrected.String(), dimensionalFractionNanos(t)
	}
	return strconv.FormatInt(sec, 10), dimensionalFractionNanos(t)
}

// dimensionalInstantFromCarrier rebuilds the instant from its stored
// (numeric seconds text, integer fraction). Seconds beyond int64 wrap back
// into their int64 congruence class: time.Unix reconstructs the exact
// original instant from the wrapped second (the split is exact mod 2^64),
// while the numeric key kept the chronological order. A stored value that
// no longer parses is a corrupted-row error, never a silent zero.
func dimensionalInstantFromCarrier(secText string, frac int32) (time.Time, error) {
	sec, ok := new(big.Int).SetString(secText, 10)
	if !ok {
		return time.Time{}, fmt.Errorf("stored second %q is not a numeric instant key", secText)
	}
	wrapped := new(big.Int).Mod(sec, dimensionalSecondsPerWrap)
	if wrapped.Bit(63) == 1 {
		wrapped.Sub(wrapped, dimensionalSecondsPerWrap)
	}
	return time.Unix(wrapped.Int64(), int64(frac)).UTC(), nil
}

// dimensionalComponentCarrier is the byte-exact comparison form of one
// stored-or-incoming component: every immutable field in its canonical
// stored shape (canonical decimal text, (true second text, nanosecond
// fraction) instant pairs, normalized coverage array). Replay
// classification compares THIS carrier, never reconstructed structs, so a
// canonical-text difference is a conflict even where a float carrier or a
// re-parse would call the values equal.
type dimensionalComponentCarrier struct {
	tenantID            string
	eventID             string
	componentID         string
	requestID           string
	taskID              string
	meter               string
	unit                string
	quantity            *string
	boundsLower         *string
	boundsUpper         *string
	sourceKind          string
	sourceRef           string
	method              string
	formula             string
	factorVersion       string
	eventSec            string
	eventNanos          int32
	effectiveSec        string
	effectiveNanos      int32
	boundary            dimensions.Boundary
	allocationBasis     string
	precision           dimensions.Precision
	lifecycle           dimensions.Lifecycle
	correctsComponentID string
	// correctsEventID is resolved storage provenance, not declared payload:
	// an incoming carrier never carries it (nil), and the replay comparison
	// deliberately skips it — a deduplicated correction keeps the binding
	// its original admission stored, no matter how the lineage tree grew
	// since. NULL means the row's correction reference has no recorded
	// resolution (legacy rows; replay of such rows fails closed).
	correctsEventID *string
	coverage        []string
}

// dimensionalCarrierFromComponent maps a validated component onto its
// canonical comparison carrier — the single mapping a component takes into
// storage, shared verbatim by the INSERT binder below so the write path and
// the replay comparison can never drift apart.
func dimensionalCarrierFromComponent(c dimensions.Component) dimensionalComponentCarrier {
	eventSec, eventNanos := dimensionalInstantArgs(c.EventTime)
	effectiveSec, effectiveNanos := dimensionalInstantArgs(c.EffectiveTime)
	return dimensionalComponentCarrier{
		tenantID:            c.TenantID,
		eventID:             c.EventID,
		componentID:         c.ComponentID,
		requestID:           c.RequestID,
		taskID:              c.TaskID,
		meter:               c.Meter,
		unit:                c.Unit,
		quantity:            decimalToText(c.Quantity),
		boundsLower:         dimensionalBoundText(c.Bounds, true),
		boundsUpper:         dimensionalBoundText(c.Bounds, false),
		sourceKind:          c.SourceKind,
		sourceRef:           c.SourceRef,
		method:              c.Method,
		formula:             c.Formula,
		factorVersion:       c.FactorVersion,
		eventSec:            eventSec,
		eventNanos:          eventNanos,
		effectiveSec:        effectiveSec,
		effectiveNanos:      effectiveNanos,
		boundary:            c.Boundary,
		allocationBasis:     c.AllocationBasis,
		precision:           c.Precision,
		lifecycle:           c.Lifecycle,
		correctsComponentID: c.CorrectsComponentID,
		coverage:            coverageOrEmpty(c.CoverageMeters),
	}
}

// dimensionalInsertArgs binds the org scope followed by the carrier fields,
// in the INSERT statement's column order.
func dimensionalInsertArgs(orgID string, k dimensionalComponentCarrier) []any {
	return []any{
		orgID, k.tenantID, k.eventID, k.componentID, k.requestID, k.taskID,
		k.meter, k.unit, k.quantity,
		k.boundsLower, k.boundsUpper,
		k.sourceKind, k.sourceRef, k.method, k.formula, k.factorVersion,
		k.eventSec, k.eventNanos, k.effectiveSec, k.effectiveNanos,
		k.boundary, k.allocationBasis,
		k.precision, k.lifecycle, k.correctsComponentID, k.coverage,
	}
}

// DimensionalReplayConflictError reports a delivery-identity collision
// whose payload differs from the stored component: the identity
// (org, tenant, event, component) already exists with a different immutable
// field. An identical replay deduplicates (no error, no second row); a
// differing payload is a conflict and never stores as an update —
// corrections are explicit new components instead.
type DimensionalReplayConflictError struct {
	TenantID    string
	EventID     string
	ComponentID string
	// Field names the first differing immutable field in the fixed
	// comparison order: the scalar table (tenant_id, event_id, component_id,
	// request_id, task_id, meter, unit, source_kind, source_ref, method,
	// formula, factor_version, boundary, allocation_basis, precision,
	// lifecycle, corrects_component_id), then the nullable texts (quantity,
	// bounds_lower, bounds_upper), then the instants (event_time,
	// effective_time), then coverage_meters.
	Field string
}

func (e *DimensionalReplayConflictError) Error() string {
	return fmt.Sprintf("dimensional replay conflict: component %q (tenant %q, event %q) is already stored with a different %s; an identical delivery deduplicates, a changed payload is a conflict and is never applied as an update",
		e.ComponentID, e.TenantID, e.EventID, e.Field)
}

// DimensionalCorrectionTargetReason classifies why a correction's
// predecessor reference does not resolve.
type DimensionalCorrectionTargetReason string

const (
	// CorrectionTargetMissing means no stored component carries the
	// referenced component_id anywhere in the org scope.
	CorrectionTargetMissing DimensionalCorrectionTargetReason = "missing"
	// CorrectionTargetAmbiguous means the referenced component_id matches
	// more than one stored component in the correction's own tenant.
	CorrectionTargetAmbiguous DimensionalCorrectionTargetReason = "ambiguous"
	// CorrectionTargetCrossTenant means the referenced component_id exists
	// in the org scope but only under another tenant; corrections never
	// cross tenants.
	CorrectionTargetCrossTenant DimensionalCorrectionTargetReason = "cross-tenant"
	// CorrectionTargetInvalidPair means exactly one same-tenant predecessor
	// exists, but the correction pair violates the value-binding contract
	// (dimensions.BindCorrection): the event_id must differ and meter and
	// unit must match.
	CorrectionTargetInvalidPair DimensionalCorrectionTargetReason = "invalid-pair"
)

// DimensionalCorrectionTargetError rejects a correction whose predecessor
// reference does not resolve to exactly one stored component in the same
// tenant: lineage is explicit, append-only and never guessed.
type DimensionalCorrectionTargetError struct {
	TenantID            string
	EventID             string
	ComponentID         string
	CorrectsComponentID string
	Reason              DimensionalCorrectionTargetReason
	// Matches is the same-tenant candidate count for ambiguous. For
	// cross-tenant it is only the EXISTS bit (1): other tenants' row
	// cardinality is not this tenant's data and is never disclosed. Missing
	// and invalid-pair carry 0 and 1 respectively.
	Matches int64
}

func (e *DimensionalCorrectionTargetError) Error() string {
	switch e.Reason {
	case CorrectionTargetAmbiguous:
		return fmt.Sprintf("dimensional correction rejected: component %q (tenant %q, event %q) corrects %q, which matches %d stored components in the tenant; the reference is ambiguous and nothing is stored",
			e.ComponentID, e.TenantID, e.EventID, e.CorrectsComponentID, e.Matches)
	case CorrectionTargetCrossTenant:
		return fmt.Sprintf("dimensional correction rejected: component %q (tenant %q, event %q) corrects %q, which exists only under another tenant of this organization; corrections never cross tenants and nothing is stored",
			e.ComponentID, e.TenantID, e.EventID, e.CorrectsComponentID)
	case CorrectionTargetInvalidPair:
		return fmt.Sprintf("dimensional correction rejected: component %q (tenant %q, event %q) corrects %q, but the pair is incompatible: a correction must carry a different event_id and the predecessor's meter and unit; nothing is stored",
			e.ComponentID, e.TenantID, e.EventID, e.CorrectsComponentID)
	default:
		return fmt.Sprintf("dimensional correction rejected: component %q (tenant %q, event %q) corrects %q, but no stored component with that component_id exists in the organization scope; corrections append lineage and never invent predecessors",
			e.ComponentID, e.TenantID, e.EventID, e.CorrectsComponentID)
	}
}

// dimensionalIdentitySelectSQL fetches one stored component by its full
// delivery identity, in the carrier's field order (the explicit-column
// compatibility pattern; the org scope is a bound argument, never caller
// data in the payload).
// The list ends with corrects_event_id: the replay classifier reads the
// stored lineage binding (NULL until 0036-style admission bound it) so an
// unresolvable legacy correction replays fail-closed instead of deduping on
// an unverifiable reference.
const dimensionalIdentitySelectSQL = `SELECT tenant_id, event_id, component_id, request_id, task_id,
	meter, unit, quantity_text, bounds_lower_text, bounds_upper_text,
	source_kind, source_ref, method, formula, factor_version,
	event_time_unix, event_time_nanos, effective_time_unix, effective_time_nanos,
	boundary, allocation_basis,
	precision_kind, lifecycle, corrects_component_id, corrects_event_id, coverage_meters
FROM dimensional_components
WHERE org_id = $1 AND tenant_id = $2 AND event_id = $3 AND component_id = $4`

// dimensionalLineageCandidateSQL reads the candidate set a correction
// reference names inside the correction's own tenant, org-scoped, in ONE
// statement: the candidate count plus min() of the predecessor fields.
// min() of a single-row set is that row's value, so with count = 1 the pair
// gate and the stored binding key provably exactly one row — count and
// fields share one snapshot, and a concurrent admission landing between
// two separate reads (READ COMMITTED) can never make the store bind a row
// that was never the unique candidate.
const dimensionalLineageCandidateSQL = `SELECT count(*), min(event_id), min(meter), min(unit)
FROM dimensional_components
WHERE org_id = $1 AND tenant_id = $2 AND component_id = $3`

// dimensionalLineageBindSQL records the resolved predecessor's event_id on
// the just-inserted correction row, same transaction: the stored binding —
// not a live re-resolution — is what the lineage says from now on.
const dimensionalLineageBindSQL = `UPDATE dimensional_components
SET corrects_event_id = $5
WHERE org_id = $1 AND tenant_id = $2 AND event_id = $3 AND component_id = $4`

// dimensionalLineageOtherTenantSQL asks whether the same component_id exists
// under other tenants of the org scope. It is a plain EXISTS on purpose:
// the cross-tenant verdict needs existence, and other tenants' row
// cardinality must never reach this tenant's error.
const dimensionalLineageOtherTenantSQL = `SELECT EXISTS (
	SELECT 1 FROM dimensional_components
	WHERE org_id = $1 AND tenant_id <> $2 AND component_id = $3
)`

// scanDimensionalCarrier reads one stored row into the comparison carrier;
// the scan destinations mirror the carrier field order exactly.
func scanDimensionalCarrier(row pgx.Row) (dimensionalComponentCarrier, error) {
	var k dimensionalComponentCarrier
	err := row.Scan(&k.tenantID, &k.eventID, &k.componentID, &k.requestID, &k.taskID,
		&k.meter, &k.unit, &k.quantity, &k.boundsLower, &k.boundsUpper,
		&k.sourceKind, &k.sourceRef, &k.method, &k.formula, &k.factorVersion,
		&k.eventSec, &k.eventNanos, &k.effectiveSec, &k.effectiveNanos,
		&k.boundary, &k.allocationBasis,
		&k.precision, &k.lifecycle, &k.correctsComponentID, &k.correctsEventID, &k.coverage)
	if err != nil {
		return dimensionalComponentCarrier{}, err
	}
	return k, nil
}

// dimensionalCarrierDifference returns the name of the first immutable
// field whose canonical carrier differs, or "" when the payloads are
// byte-identical. The comparison order is the fixed table order named in
// the DimensionalReplayConflictError.Field contract: scalar fields first
// (through corrects_component_id), then the nullable texts (quantity,
// bounds), then the instants, then coverage — source_kind IS compared
// before quantity. corrects_event_id is resolved provenance and is never
// compared. Coverage compares order-sensitively: the stored text[]
// keeps delivery order, and a reordered coverage list is a different
// payload. Absent (NULL) quantity/bounds carriers only equal absence — nil
// is unknown, never zero.
//
// The comparison is table-driven: the tables keep the field order explicit
// (the first drift in this order names the conflict) while the function
// itself stays a flat loop that cannot grow complexity as fields are added.
func dimensionalCarrierDifference(incoming, stored *dimensionalComponentCarrier) string {
	scalars := []struct {
		field          string
		got, committed string
	}{
		{"tenant_id", incoming.tenantID, stored.tenantID},
		{"event_id", incoming.eventID, stored.eventID},
		{"component_id", incoming.componentID, stored.componentID},
		{"request_id", incoming.requestID, stored.requestID},
		{"task_id", incoming.taskID, stored.taskID},
		{"meter", incoming.meter, stored.meter},
		{"unit", incoming.unit, stored.unit},
		{"source_kind", string(incoming.sourceKind), string(stored.sourceKind)},
		{"source_ref", incoming.sourceRef, stored.sourceRef},
		{"method", string(incoming.method), string(stored.method)},
		{"formula", incoming.formula, stored.formula},
		{"factor_version", incoming.factorVersion, stored.factorVersion},
		{"boundary", string(incoming.boundary), string(stored.boundary)},
		{"allocation_basis", string(incoming.allocationBasis), string(stored.allocationBasis)},
		{"precision", string(incoming.precision), string(stored.precision)},
		{"lifecycle", string(incoming.lifecycle), string(stored.lifecycle)},
		{"corrects_component_id", incoming.correctsComponentID, stored.correctsComponentID},
	}
	for _, s := range scalars {
		if s.got != s.committed {
			return s.field
		}
	}

	texts := []struct {
		field          string
		got, committed *string
	}{
		{"quantity", incoming.quantity, stored.quantity},
		{"bounds_lower", incoming.boundsLower, stored.boundsLower},
		{"bounds_upper", incoming.boundsUpper, stored.boundsUpper},
	}
	for _, t := range texts {
		if !dimensionalTextEqual(t.got, t.committed) {
			return t.field
		}
	}

	instants := []struct {
		field    string
		gotSec   string
		gotNanos int32
		comSec   string
		comNanos int32
	}{
		{"event_time", incoming.eventSec, incoming.eventNanos, stored.eventSec, stored.eventNanos},
		{"effective_time", incoming.effectiveSec, incoming.effectiveNanos, stored.effectiveSec, stored.effectiveNanos},
	}
	for _, i := range instants {
		if i.gotSec != i.comSec || i.gotNanos != i.comNanos {
			return i.field
		}
	}

	if !slices.Equal(incoming.coverage, stored.coverage) {
		return "coverage_meters"
	}
	return ""
}

// dimensionalTextEqual compares nullable canonical texts: two absences are
// equal; an absence never equals a value.
func dimensionalTextEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// dimensionalWhere renders the always org+tenant-scoped filter clause with
// bound placeholders. The tenant predicate is not optional: a read without
// it is a contract violation, so the builder takes the tenant as a required
// argument rather than as a filter.
func dimensionalWhere(orgID, tenantID string, filters DimensionalComponentFilters) (string, []any) {
	args := []any{orgID, tenantID}
	conditions := []string{"org_id = $1", "tenant_id = $2"}
	add := func(column, value string) {
		args = append(args, value)
		conditions = append(conditions, fmt.Sprintf("%s = $%d", column, len(args)))
	}
	for _, f := range []struct{ column, value string }{
		{"event_id", filters.EventID},
		{"request_id", filters.RequestID},
		{"component_id", filters.ComponentID},
		{"meter", filters.Meter},
		{"csv_external_id", filters.CSVExternalID},
	} {
		if f.value != "" {
			add(f.column, f.value)
		}
	}
	clause := " WHERE org_id = $1 AND tenant_id = $2"
	for _, c := range conditions[2:] {
		clause += " AND " + c
	}
	return clause, args
}

// StoreDimensionalComponents persists every component in one org-scoped
// transaction. Validation happens before any statement: a malformed
// component refuses the whole batch with the named problem and no
// transaction is opened. Any failure — a statement error, a replay
// conflict, an unresolved correction lineage — rolls the whole batch back
// (withPolicyTx), so partial persistence is impossible. An identical
// replay of an already-stored delivery deduplicates: success, no second
// row, no doubled quantity.
func (s *Store) StoreDimensionalComponents(ctx context.Context, orgID string, components []dimensions.Component) error {
	if orgID == "" {
		return fmt.Errorf("org id is required")
	}
	for i := range components {
		if err := components[i].Validate(); err != nil {
			return fmt.Errorf("component %d: %w", i, err)
		}
	}
	return s.withPolicyTx(ctx, orgID, func(tx auditTx) error {
		for i := range components {
			if _, err := storeDimensionalComponent(ctx, tx, orgID, components[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// storeDimensionalComponent writes one validated component and classifies
// the outcome through the ON CONFLICT protocol:
//
//   - the statement inserted (RowsAffected 1): a fresh admission, gated by
//     the correction-lineage resolution — a correction whose predecessor
//     does not resolve exactly (or whose pair is incompatible) fails inside
//     this transaction and the whole batch rolls back; a resolvable
//     correction records its predecessor's event_id on the row in the same
//     transaction (dimensionalLineageBindSQL), and the bind must touch
//     exactly the one row this admission wrote
//     (bindDimensionalCorrectionLineage). The gate runs strictly after
//     the arbiter's verdict, so a replayed correction is classified, never
//     re-resolved — a correction stays bound to the predecessor its
//     original admission resolved even once later admissions make the bare
//     component_id ambiguous.
//   - the statement skipped (RowsAffected 0): the delivery-identity primary
//     key already holds this identity. The DO NOTHING skip kept the
//     transaction usable, and a concurrent duplicate serialized on the key
//     (the loser waits for the winner's commit), so the committed winner is
//     readable right here. A byte-identical canonical payload is a replay
//     dedup (no error, no second row); any differing field is a typed
//     replay conflict. DO NOTHING writes nothing, so the skip can never
//     double-count or half-write.
//   - any statement error (a different constraint, a different SQLSTATE)
//     stays a loud store error and rolls the batch back.
//
// The delivery-identity primary key itself is the concurrency arbiter:
// skip-then-classify needs no retry loop and cannot double-count.
// The bool reports a fresh admission (true) versus a classified replay
// (false), so a caller can meter a delivery without re-deriving it.
func storeDimensionalComponent(ctx context.Context, tx auditTx, orgID string, c dimensions.Component) (bool, error) {
	carrier := dimensionalCarrierFromComponent(c)
	tag, err := tx.Exec(ctx, dimensionalInsertSQL, dimensionalInsertArgs(orgID, carrier)...)
	if err != nil {
		return false, fmt.Errorf("store dimensional component %q: %w", c.ComponentID, err)
	}
	if tag.RowsAffected() == 0 {
		return false, classifyDimensionalReplay(ctx, tx, orgID, carrier)
	}
	predEvent, err := resolveDimensionalCorrectionLineage(ctx, tx, orgID, c)
	if err != nil {
		return false, err
	}
	// Bind by lifecycle, never by the resolved event: an empty predEvent on
	// a corrected row is a refusal (DimensionalLineageBindError), not a
	// silent "not a correction" — 0035's text NOT NULL admits an empty
	// predecessor event_id, and committing such a correction unbound would
	// turn its exact replay into the legacy fail-closed refusal.
	if c.Lifecycle != dimensions.LifecycleCorrected {
		return true, nil
	}
	return true, bindDimensionalCorrectionLineage(ctx, tx, orgID, c, predEvent)
}

// classifyDimensionalReplay classifies an identity skip by reading the
// committed winner through the full delivery identity: a byte-identical
// canonical payload deduplicates (nothing was written; the original verdict
// stands), any differing field is a typed conflict, and a winner that is
// unreadable by classification time (e.g. the org scope was cascade-deleted
// between the skip and the read) stays a loud store error — never a silent
// dedup.
func classifyDimensionalReplay(ctx context.Context, tx auditTx, orgID string, carrier dimensionalComponentCarrier) error {
	stored, err := scanDimensionalCarrier(tx.QueryRow(ctx, dimensionalIdentitySelectSQL,
		orgID, carrier.tenantID, carrier.eventID, carrier.componentID))
	if err != nil {
		return fmt.Errorf("classify dimensional replay of component %q after the identity skip: %w", carrier.componentID, err)
	}
	if diff := dimensionalCarrierDifference(&carrier, &stored); diff != "" {
		return &DimensionalReplayConflictError{
			TenantID:    carrier.tenantID,
			EventID:     carrier.eventID,
			ComponentID: carrier.componentID,
			Field:       diff,
		}
	}
	// Fail closed for unresolvable legacy corrections: the row predates the
	// stored binding (corrects_event_id is NULL), so byte-identity of the
	// declared payload cannot prove what the original admission bound —
	// replays never re-resolve, and lineage is never guessed. The delivery
	// is refused loudly instead of deduplicated on an unverifiable
	// reference; rows with a recorded binding (including everything this
	// store writes) are unaffected.
	if stored.correctsComponentID != "" && stored.correctsEventID == nil {
		return &DimensionalLegacyCorrectionError{
			TenantID:            carrier.tenantID,
			EventID:             carrier.eventID,
			ComponentID:         carrier.componentID,
			CorrectsComponentID: stored.correctsComponentID,
		}
	}
	return nil // exact replay: deduplicated, nothing written
}

// DimensionalLegacyCorrectionError refuses the replay of a correction row
// whose stored lineage binding is missing (a pre-0036 row that 0036's
// single-candidate backfill could not resolve). The declared payload may be
// byte-identical, but without the recorded binding the store cannot verify
// what the original delivery corrected without fabricating lineage — so the
// replay fails closed rather than deduplicating.
type DimensionalLegacyCorrectionError struct {
	TenantID            string
	EventID             string
	ComponentID         string
	CorrectsComponentID string
}

func (e *DimensionalLegacyCorrectionError) Error() string {
	return fmt.Sprintf("dimensional replay refused: component %q (tenant %q, event %q) corrects %q, but the stored row predates the recorded lineage binding and the reference no longer resolves to exactly one candidate; the replay fails closed — resolve the legacy lineage out of band, never by re-admitting the payload",
		e.ComponentID, e.TenantID, e.EventID, e.CorrectsComponentID)
}

// bindDimensionalCorrectionLineage records the resolved predecessor's
// event_id on the just-inserted correction row. Binding is fail-closed: an
// empty resolved event id is the predecessor-absence marker (0035's text
// NOT NULL admits ” as an event_id) and can never be bound as lineage,
// and the UPDATE must touch exactly the one row this admission wrote — a
// RowsAffected 0 would otherwise read as a bound correction while the row
// stays unbound and its exact replay hits the legacy refusal. Any refusal
// rolls the whole batch back.
func bindDimensionalCorrectionLineage(ctx context.Context, tx auditTx, orgID string, c dimensions.Component, predEvent string) error {
	if predEvent == "" {
		return &DimensionalLineageBindError{
			TenantID:            c.TenantID,
			EventID:             c.EventID,
			ComponentID:         c.ComponentID,
			CorrectsComponentID: c.CorrectsComponentID,
		}
	}
	tag, err := tx.Exec(ctx, dimensionalLineageBindSQL,
		orgID, c.TenantID, c.EventID, c.ComponentID, predEvent)
	if err != nil {
		return fmt.Errorf("bind resolved lineage of component %q: %w", c.ComponentID, err)
	}
	if tag.RowsAffected() != 1 {
		return &DimensionalLineageBindError{
			TenantID:            c.TenantID,
			EventID:             c.EventID,
			ComponentID:         c.ComponentID,
			CorrectsComponentID: c.CorrectsComponentID,
			PredEvent:           predEvent,
			RowsAffected:        tag.RowsAffected(),
		}
	}
	return nil
}

// DimensionalLineageBindError refuses to record a fresh correction's
// lineage binding when the resolution cannot be stored as-is: the resolved
// predecessor's event id is empty (binding ” would make the row replay
// like an unbound legacy correction instead of riding its own admission
// verdict), or the bind UPDATE modified other than the single
// freshly-inserted row. Nothing persists — the caller's transaction rolls
// back.
type DimensionalLineageBindError struct {
	TenantID            string
	EventID             string
	ComponentID         string
	CorrectsComponentID string
	PredEvent           string
	RowsAffected        int64
}

func (e *DimensionalLineageBindError) Error() string {
	if e.PredEvent == "" {
		return fmt.Sprintf("dimensional correction refused: component %q (tenant %q, event %q) corrects %q whose stored event id is empty; the absence marker cannot be bound as lineage",
			e.ComponentID, e.TenantID, e.EventID, e.CorrectsComponentID)
	}
	return fmt.Sprintf("dimensional lineage bind refused: component %q (tenant %q, event %q): binding predecessor %q modified %d rows instead of the one freshly inserted correction row",
		e.ComponentID, e.TenantID, e.EventID, e.PredEvent, e.RowsAffected)
}

// resolveDimensionalCorrectionLineage gates a FRESH correction insert: the
// predecessor reference must resolve to exactly one stored component in the
// correction's own tenant, inside the org scope, and the pair must be
// compatible (different event_id; equal meter and unit — the value-binding
// contract of dimensions.BindCorrection). It returns the resolved
// predecessor's event_id for the caller to record as the row's permanent
// lineage binding; the empty string means the component is not a correction.
// Replays never re-resolve — a deduplicated correction keeps its original
// accepted verdict — and BindCorrection gives every successor its own
// component id, so explicit chains resolve one predecessor at a time.
// dimensionalCorrectionPairMatches mirrors dimensions.BindCorrection's pair
// contract at the stored-row level: the resolved predecessor must carry a
// nonempty event id (the ” absence marker is never bindable lineage), the
// correction's event id must differ from it, and meter and unit must
// agree — the value bindings a correction re-asserts on the exact row it
// supersedes.
func dimensionalCorrectionPairMatches(c dimensions.Component, predEvent, predMeter, predUnit *string) bool {
	return predEvent != nil && predMeter != nil && predUnit != nil &&
		*predEvent != "" && *predEvent != c.EventID &&
		*predMeter == c.Meter && *predUnit == c.Unit
}

func resolveDimensionalCorrectionLineage(ctx context.Context, tx auditTx, orgID string, c dimensions.Component) (string, error) {
	if c.Lifecycle != dimensions.LifecycleCorrected {
		return "", nil
	}
	target := func(reason DimensionalCorrectionTargetReason, matches int64) *DimensionalCorrectionTargetError {
		return &DimensionalCorrectionTargetError{
			TenantID: c.TenantID, EventID: c.EventID, ComponentID: c.ComponentID,
			CorrectsComponentID: c.CorrectsComponentID,
			Reason:              reason,
			Matches:             matches,
		}
	}
	// One statement reads count and candidate fields from a single
	// snapshot: min() of a single-row set is that row's value, so with
	// count = 1 the pair gate and the stored binding key provably exactly
	// one row. Two separate reads could straddle a concurrent admission
	// under READ COMMITTED and bind a row that was never the unique
	// candidate.
	var sameTenant int64
	var predEvent, predMeter, predUnit *string
	if err := tx.QueryRow(ctx, dimensionalLineageCandidateSQL, orgID, c.TenantID, c.CorrectsComponentID).Scan(&sameTenant, &predEvent, &predMeter, &predUnit); err != nil {
		return "", fmt.Errorf("resolve correction lineage for component %q: %w", c.ComponentID, err)
	}
	if sameTenant > 1 {
		return "", target(CorrectionTargetAmbiguous, sameTenant)
	}
	if sameTenant == 1 {
		if !dimensionalCorrectionPairMatches(c, predEvent, predMeter, predUnit) {
			return "", target(CorrectionTargetInvalidPair, 1)
		}
		return *predEvent, nil
	}
	var otherExists bool
	if err := tx.QueryRow(ctx, dimensionalLineageOtherTenantSQL, orgID, c.TenantID, c.CorrectsComponentID).Scan(&otherExists); err != nil {
		return "", fmt.Errorf("resolve correction lineage for component %q: %w", c.ComponentID, err)
	}
	if otherExists {
		// The EXISTS bit only: other tenants' cardinality is not this
		// tenant's data and stays out of the error.
		return "", target(CorrectionTargetCrossTenant, 1)
	}
	return "", target(CorrectionTargetMissing, 0)
}

// ListDimensionalComponents returns one page of the requested tenant's
// components inside the org scope, newest event first, plus the tenant's
// total row count (page metadata like PolicyDecisions).
func (s *Store) ListDimensionalComponents(ctx context.Context, orgID, tenantID string, filters DimensionalComponentFilters) ([]dimensions.Component, int64, error) {
	if orgID == "" || tenantID == "" {
		return nil, 0, fmt.Errorf("org and tenant ids are required")
	}
	filters = filters.withDefaultPage()
	var components []dimensions.Component
	var total int64
	err := s.withPolicyTx(ctx, orgID, func(tx auditTx) error {
		where, args := dimensionalWhere(orgID, tenantID, filters)
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM dimensional_components`+where, args...).Scan(&total); err != nil {
			return fmt.Errorf("count dimensional components: %w", err)
		}
		return listDimensionalComponents(ctx, tx, where, args, filters, &components)
	})
	if err != nil {
		return nil, 0, err
	}
	if components == nil {
		components = []dimensions.Component{}
	}
	return components, total, nil
}

// listDimensionalComponents pages through the scoped rows in stable order.
func listDimensionalComponents(ctx context.Context, tx auditTx, where string, args []any, filters DimensionalComponentFilters, out *[]dimensions.Component) error {
	// The bound filter args stay last by contract: the page LIMIT/OFFSET
	// placeholders follow them (dimensionalListSQL), so the carrier is
	// allocated at exact capacity and the bounds are appended after the
	// caller's args, never merged into the copy expression.
	listArgs := make([]any, 0, len(args)+2)
	listArgs = append(listArgs, args...)
	listArgs = append(listArgs, filters.PageSize, filters.Offset())
	rows, err := tx.Query(ctx, dimensionalListSQL(where, len(args)), listArgs...)
	if err != nil {
		return fmt.Errorf("list dimensional components: %w", err)
	}
	return collectDimensionalComponents(rows, out)
}

// dimensionalListSQL renders the explicit-column page query; the ORDER BY
// pairs the chronologically exact instant order (numeric true second,
// integer fraction) with the remaining in-scope primary-key columns so
// page boundaries are deterministic, and the LIMIT and OFFSET placeholders
// follow the bound filter args.
func dimensionalListSQL(where string, boundArgs int) string {
	return `SELECT ` + dimensionalComponentColumns + ` FROM dimensional_components` + where +
		` ORDER BY event_time_unix DESC, event_time_nanos DESC, event_id DESC, component_id DESC LIMIT $` + fmt.Sprint(boundArgs+1) +
		` OFFSET $` + fmt.Sprint(boundArgs+2)
}

// collectDimensionalComponents scans the page rows.
func collectDimensionalComponents(rows pgx.Rows, out *[]dimensions.Component) error {
	defer rows.Close()
	for rows.Next() {
		c, err := scanDimensionalComponent(rows)
		if err != nil {
			return err
		}
		*out = append(*out, c)
	}
	return rows.Err()
}

// scanDimensionalComponent reconstructs a component from the explicit
// column list; absent quantity/bounds stay nil, coverage normalizes the
// empty array back to nil so the roundtrip preserves absence, a NULL
// csv_external_id stays the empty ID, and the (numeric true second,
// integer fraction) pairs rebuild the exact instants.
func scanDimensionalComponent(row pgx.Row) (dimensions.Component, error) {
	var c dimensions.Component
	var quantity, lower, upper, csvExternalID *string
	var coverage []string
	var eventSecText, effectiveSecText string
	var eventNanos, effectiveNanos int32
	if err := row.Scan(&c.TenantID, &c.EventID, &c.ComponentID, &c.RequestID, &c.TaskID,
		&c.Meter, &c.Unit, &quantity, &lower, &upper,
		&c.SourceKind, &c.SourceRef, &c.Method, &c.Formula, &c.FactorVersion,
		&eventSecText, &eventNanos, &effectiveSecText, &effectiveNanos, &c.Boundary, &c.AllocationBasis,
		&c.Precision, &c.Lifecycle, &c.CorrectsComponentID, &coverage, &csvExternalID); err != nil {
		return dimensions.Component{}, fmt.Errorf("scan dimensional component: %w", err)
	}
	if csvExternalID != nil {
		c.CSVExternalID = *csvExternalID
	}
	if eventTime, err := dimensionalInstantFromCarrier(eventSecText, eventNanos); err != nil {
		return dimensions.Component{}, fmt.Errorf("scan dimensional component: %w", err)
	} else {
		c.EventTime = eventTime
	}
	if effectiveTime, err := dimensionalInstantFromCarrier(effectiveSecText, effectiveNanos); err != nil {
		return dimensions.Component{}, fmt.Errorf("scan dimensional component: %w", err)
	} else {
		c.EffectiveTime = effectiveTime
	}
	return buildDimensionalComponent(c, quantity, lower, upper, coverage)
}

// buildDimensionalComponent reassembles the decimal carrier and re-validates
// the reconstructed row against the component contract, so a stored value
// that no longer parses (or a corrupted closed-set value) surfaces as a
// named integrity error instead of reading as a plausible component.
func buildDimensionalComponent(c dimensions.Component, quantity, lower, upper *string, coverage []string) (dimensions.Component, error) {
	q, qPresent, err := decimalFromText(quantity)
	if err != nil {
		return dimensions.Component{}, err
	}
	if qPresent {
		c.Quantity = q
	}
	bounds, boundsPresent, err := dimensionalBounds(lower, upper)
	if err != nil {
		return dimensions.Component{}, err
	}
	if boundsPresent {
		c.Bounds = bounds
	}
	if len(coverage) == 0 {
		coverage = nil
	}
	c.CoverageMeters = coverage
	if err := c.Validate(); err != nil {
		return dimensions.Component{}, fmt.Errorf("stored row fails the component contract: %w", err)
	}
	return c, nil
}
