package adminstore

// Dimensional meter registry and scoped observation ingest over the lineage
// store in dimensions.go. The registry is append-only so that a stored
// observation's unit keeps the meaning it had at admission; units are
// therefore compared as text and never converted.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

// maxMeterDescriptionBytes bounds the free-text description.
const maxMeterDescriptionBytes = 1024

// CanonicalOrgID reduces an organization id to the organization's identity,
// the canonical lowercase spelling of its UUID. Case, braces, a urn prefix
// and missing hyphens all yield the same value, so a scope, a lock or a
// default tenant keyed on it cannot split on the spelling. Only braces
// wrap the 36-character form: the UUID parser ignores both outer bytes of
// a 38-byte string, so any other wrapper is refused here.
func CanonicalOrgID(orgID string) (string, error) {
	if orgID == "" {
		return "", fmt.Errorf("org_id is required")
	}
	if text := orgID; len(text) == 38 {
		if text[0] != '{' || text[37] != '}' {
			return "", fmt.Errorf("org_id must be a UUID")
		}
		orgID = text[1:37]
	}
	id, err := uuid.Parse(orgID)
	if err != nil {
		return "", fmt.Errorf("org_id must be a UUID")
	}
	return id.String(), nil
}

// DimensionalMeter is one version of a registered meter definition: the
// unit, declared source and measurement boundary that observations of this
// meter carry verbatim. Version is assigned by the registry, never by the
// caller.
type DimensionalMeter struct {
	Meter       string              `json:"meter"`
	Unit        string              `json:"unit"`
	Version     int                 `json:"version"`
	Description string              `json:"description"`
	SourceKind  string              `json:"source_kind"`
	SourceRef   string              `json:"source_ref"`
	Boundary    dimensions.Boundary `json:"boundary"`
}

// Validate checks a caller-supplied definition (before any version exists).
func (m DimensionalMeter) Validate() error {
	fields := []struct{ kind, value string }{
		{"meter", m.Meter}, {"unit", m.Unit},
		{"source_kind", m.SourceKind}, {"source_ref", m.SourceRef},
	}
	for _, f := range fields {
		if err := dimensions.ValidateIdentifier(f.kind, f.value); err != nil {
			return err
		}
	}
	if err := m.Boundary.Validate(); err != nil {
		return err
	}
	return validateMeterDescription(m.Description)
}

// validateMeterDescription checks the one free-text field against its
// PostgreSQL text carrier, which cannot hold a NUL byte; the limit is
// bytes, not characters.
func validateMeterDescription(description string) error {
	if !utf8.ValidString(description) || len(description) > maxMeterDescriptionBytes {
		return fmt.Errorf("description must be valid UTF-8 of at most %d bytes", maxMeterDescriptionBytes)
	}
	if strings.ContainsRune(description, 0) {
		return errors.New("description must not contain a NUL character")
	}
	return nil
}

// sameDefinition reports whether two rows describe the same meter: version
// is the registry's counter and never part of the comparison.
func (m DimensionalMeter) sameDefinition(o DimensionalMeter) bool {
	return m.Unit == o.Unit && m.Description == o.Description &&
		m.SourceKind == o.SourceKind && m.SourceRef == o.SourceRef &&
		m.Boundary == o.Boundary
}

const dimensionalMeterLockSQL = `SELECT pg_advisory_xact_lock(hashtextextended(($1::text) || '/' || ($2::text), 0))`

// dimensionalMeterLatestSQL reads the newest version of one meter inside
// the org scope (explicit-column compatibility pattern).
const dimensionalMeterLatestSQL = `SELECT version, unit, description, source_kind, source_ref, boundary
FROM dimensional_meters
WHERE org_id = $1 AND meter = $2 ORDER BY version DESC LIMIT 1`

const dimensionalMeterInsertSQL = `INSERT INTO dimensional_meters (
	org_id, meter, version, unit, description, source_kind, source_ref, boundary
) VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8)`

const dimensionalMeterColumns = `meter, version, unit, description, source_kind, source_ref, boundary`

// RegisterDimensionalMeter stores m as the meter's next version, or returns
// the stored latest row unchanged when m repeats it exactly. The bool
// reports whether a new row was written.
func (s *Store) RegisterDimensionalMeter(ctx context.Context, orgID string, m DimensionalMeter) (DimensionalMeter, bool, error) {
	org, err := CanonicalOrgID(orgID)
	if err != nil {
		return DimensionalMeter{}, false, err
	}
	if err := m.Validate(); err != nil {
		return DimensionalMeter{}, false, err
	}
	var stored DimensionalMeter
	var created bool
	err = s.withPolicyTx(ctx, org, func(tx auditTx) error {
		next, wrote, err := registerDimensionalMeter(ctx, tx, org, m)
		stored, created = next, wrote
		return err
	})
	if err != nil {
		return DimensionalMeter{}, false, err
	}
	return stored, created, nil
}

func registerDimensionalMeter(ctx context.Context, tx auditTx, orgID string, m DimensionalMeter) (DimensionalMeter, bool, error) {
	// One writer per (org, meter) decides the next version: without the
	// lock two concurrent first registrations would both compute version 1
	// and one would fail on the primary key instead of classifying. The
	// org arrives canonical, so spellings of one UUID share the lock.
	if _, err := tx.Exec(ctx, dimensionalMeterLockSQL, orgID, m.Meter); err != nil {
		return DimensionalMeter{}, false, fmt.Errorf("lock meter %q: %w", m.Meter, err)
	}
	latest, found, err := latestDimensionalMeter(ctx, tx, orgID, m.Meter)
	if err != nil {
		return DimensionalMeter{}, false, err
	}
	if found && latest.sameDefinition(m) {
		return latest, false, nil
	}
	m.Version = 1
	if found {
		m.Version = latest.Version + 1
	}
	_, err = tx.Exec(ctx, dimensionalMeterInsertSQL, orgID, m.Meter, m.Version,
		m.Unit, m.Description, m.SourceKind, m.SourceRef, m.Boundary)
	if err != nil {
		return DimensionalMeter{}, false, fmt.Errorf("store meter %q version %d: %w", m.Meter, m.Version, err)
	}
	return m, true, nil
}

func latestDimensionalMeter(ctx context.Context, tx auditTx, orgID, meter string) (DimensionalMeter, bool, error) {
	var m DimensionalMeter
	err := tx.QueryRow(ctx, dimensionalMeterLatestSQL, orgID, meter).Scan(
		&m.Version, &m.Unit, &m.Description, &m.SourceKind, &m.SourceRef, &m.Boundary)
	if errors.Is(err, pgx.ErrNoRows) {
		return DimensionalMeter{}, false, nil
	}
	if err != nil {
		return DimensionalMeter{}, false, fmt.Errorf("load latest version of meter %q: %w", meter, err)
	}
	m.Meter = meter
	return m, true, nil
}

// ListDimensionalMeters returns every stored version of the org's meters,
// ordered by meter then version.
func (s *Store) ListDimensionalMeters(ctx context.Context, orgID string) ([]DimensionalMeter, error) {
	if orgID == "" {
		return nil, fmt.Errorf("org id is required")
	}
	var meters []DimensionalMeter
	err := s.withPolicyTx(ctx, orgID, func(tx auditTx) error {
		rows, err := tx.Query(ctx, `SELECT `+dimensionalMeterColumns+`
			FROM dimensional_meters WHERE org_id = $1 ORDER BY meter, version`, orgID)
		if err != nil {
			return fmt.Errorf("list dimensional meters: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var m DimensionalMeter
			if err := rows.Scan(&m.Meter, &m.Version, &m.Unit, &m.Description, &m.SourceKind, &m.SourceRef, &m.Boundary); err != nil {
				return fmt.Errorf("scan dimensional meter: %w", err)
			}
			meters = append(meters, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if meters == nil {
		meters = []DimensionalMeter{}
	}
	return meters, nil
}

// Keep all organization-scoped statements on one repeatable-read snapshot.
func (s *Store) withOrgReadSnapshot(ctx context.Context, orgID string, fn func(auditTx) error) error {
	if s.db == nil {
		return fmt.Errorf("database not available")
	}
	tx, err := s.db.BeginAuditTx(ctx)
	if err != nil {
		return fmt.Errorf("begin org read tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ"); err != nil {
		return fmt.Errorf("set org read isolation: %w", err)
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('app.current_org', $1, true)", orgID); err != nil {
		return fmt.Errorf("set read org: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit org read tx: %w", err)
	}
	return nil
}

// DimensionalIngestResult reports what one observation delivery did:
// received rows, fresh admissions and replays the identity arbiter
// deduplicated. A conflicting replay fails the whole delivery and returns
// no partial counts.
type DimensionalIngestResult struct {
	Received     int `json:"received"`
	Stored       int `json:"stored"`
	Deduplicated int `json:"deduplicated"`
}

// DimensionalMeterUnitError refuses a fresh observation whose unit differs
// from its meter's latest registered version, or whose meter is not
// registered in the organization (RegisteredUnit is empty). Nothing of the
// delivery persists.
type DimensionalMeterUnitError struct {
	Meter          string
	Unit           string
	RegisteredUnit string
}

func (e *DimensionalMeterUnitError) Error() string {
	if e.RegisteredUnit == "" {
		return fmt.Sprintf("meter %q (unit %q) is not registered in this organization; register the meter before delivering observations of it", e.Meter, e.Unit)
	}
	return fmt.Sprintf("observation of meter %q carries unit %q, but the meter's latest registered version carries unit %q; units are never converted", e.Meter, e.Unit, e.RegisteredUnit)
}

// IngestDimensionalObservations persists one org-scoped delivery with the
// replay semantics of StoreDimensionalComponents (exact replay deduplicates,
// a differing payload is a typed conflict) and the registry's unit gate.
// Both instants of every component must have a JSON form, because the
// scoped read answers in JSON. Any refusal rolls the whole delivery back,
// so a delivery is all-or-nothing.
func (s *Store) IngestDimensionalObservations(ctx context.Context, orgID string, components []dimensions.Component) (DimensionalIngestResult, error) {
	var result DimensionalIngestResult
	if orgID == "" {
		return result, fmt.Errorf("org id is required")
	}
	for i := range components {
		if err := validateIngestComponent(components[i]); err != nil {
			return result, fmt.Errorf("component %d: %w", i, err)
		}
	}
	result.Received = len(components)
	err := s.withPolicyTx(ctx, orgID, func(tx auditTx) error {
		return admitDimensionalObservations(ctx, tx, orgID, components, &result)
	})
	if err != nil {
		return DimensionalIngestResult{}, err
	}
	return result, nil
}

// validateIngestComponent applies the component contract, the JSON
// read-back rule and the observation-only provenance rule to one component
// of a delivery.
func validateIngestComponent(c dimensions.Component) error {
	if err := c.Validate(); err != nil {
		return err
	}
	if err := refuseMethodProvenance(c); err != nil {
		return err
	}
	return c.ValidateJSONInstants()
}

// admitDimensionalObservations admits each component through the identity
// arbiter and gates only fresh admissions on the registry (units caches the
// latest registered unit per meter for this delivery). Gating after the
// arbiter keeps an exact replay of an older version's observation a dedup
// instead of a refusal by a version registered later.
func admitDimensionalObservations(ctx context.Context, tx auditTx, orgID string, components []dimensions.Component, result *DimensionalIngestResult) error {
	units := map[string]string{}
	for i := range components {
		inserted, err := storeDimensionalComponent(ctx, tx, orgID, components[i])
		if err != nil {
			return err
		}
		if !inserted {
			result.Deduplicated++
			continue
		}
		if err := requireRegisteredMeterUnit(ctx, tx, orgID, components[i], units); err != nil {
			return err
		}
		result.Stored++
	}
	return nil
}

func requireRegisteredMeterUnit(ctx context.Context, tx auditTx, orgID string, c dimensions.Component, units map[string]string) error {
	registered, ok := units[c.Meter]
	if !ok {
		var err error
		registered, err = registeredMeterUnit(ctx, tx, orgID, c.Meter)
		if err != nil {
			return err
		}
		units[c.Meter] = registered
	}
	if registered != c.Unit {
		return &DimensionalMeterUnitError{Meter: c.Meter, Unit: c.Unit, RegisteredUnit: registered}
	}
	return nil
}

// registeredMeterUnit reads the unit of the meter's latest version inside
// the org scope; no row means the meter is unregistered.
func registeredMeterUnit(ctx context.Context, tx auditTx, orgID, meter string) (string, error) {
	var version int
	var unit, description, sourceKind, sourceRef string
	var boundary dimensions.Boundary
	err := tx.QueryRow(ctx, dimensionalMeterLatestSQL, orgID, meter).Scan(
		&version, &unit, &description, &sourceKind, &sourceRef, &boundary)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load latest version of meter %q: %w", meter, err)
	}
	return unit, nil
}

// appendWindowBound appends one instant's exact int64 window carrier (true
// second, nanosecond fraction) as two bound arguments. Instants outside the
// carrier's int64 second range are refused: their stored rows carry a NULL
// event_time_unix_i and no int64-bounded window can address them (the
// report path's documented convention).
func appendWindowBound(args []any, t time.Time) ([]any, error) {
	sec, err := dimensionalWindowSeconds(t)
	if err != nil {
		return nil, err
	}
	return append(args, sec, dimensionalFractionNanos(t)), nil
}

// appendDimensionalComponentWindowBound appends one instant's exact carrier
// pair as two bound arguments and renders its leakproof row comparison
// against event_time_unix_i with op, numbering the placeholders behind the
// bound arguments.
func appendDimensionalComponentWindowBound(where string, args []any, t time.Time, op string) (string, []any, error) {
	args, err := appendWindowBound(args, t)
	if err != nil {
		return "", nil, fmt.Errorf("bind dimensional component window: %w", err)
	}
	return where + fmt.Sprintf(" AND (event_time_unix_i, event_time_nanos) %s ($%d::bigint, $%d::int)",
		op, len(args)-1, len(args)), args, nil
}

// validateDimensionalComponentWindowBounds refuses any set bound outside the
// int64 window-second range: such a bound cannot ride the event_time_unix_i
// carrier, whose stored rows are NULL below the floor (the report path's
// documented convention). A zero bound stays open.
func validateDimensionalComponentWindowBounds(q DimensionalComponentQuery) error {
	for _, bound := range []time.Time{q.From, q.To} {
		if bound.IsZero() {
			continue
		}
		if _, err := dimensionalWindowSeconds(bound); err != nil {
			return fmt.Errorf("bind dimensional component window: %w", err)
		}
	}
	return nil
}

// DimensionalComponentQuery narrows an org+tenant read to one request, one
// CSV external ID, an exact meter/unit pair and a half-open [From, To)
// event-time window. A zero bound is open; TenantID is required.
type DimensionalComponentQuery struct {
	TenantID      string
	RequestID     string
	CSVExternalID string
	Group         DimensionalMeterUnitFilter
	From          time.Time
	To            time.Time
	PageFilter
}

// DimensionalWindowError refuses a read whose two bounds are set but out of
// order: the half-open [From, To) range would be empty or inverted.
type DimensionalWindowError struct {
	From, To time.Time
}

func (e *DimensionalWindowError) Error() string {
	return fmt.Sprintf("dimensional component window is empty: from %s must be before to %s",
		e.From.UTC().Format(time.RFC3339Nano), e.To.UTC().Format(time.RFC3339Nano))
}

// QueryDimensionalComponents returns one page of the tenant's components
// inside the org scope, newest event first, plus the tenant's total row
// count for the query.
func (s *Store) QueryDimensionalComponents(ctx context.Context, orgID string, q DimensionalComponentQuery) ([]dimensions.Component, int64, error) {
	if orgID == "" || q.TenantID == "" {
		return nil, 0, fmt.Errorf("org and tenant ids are required")
	}
	// The HTTP layer refuses this window before the store; this typed
	// refusal is the net for any other caller.
	if !q.From.IsZero() && !q.To.IsZero() && !q.From.Before(q.To) {
		return nil, 0, &DimensionalWindowError{From: q.From, To: q.To}
	}
	// A bound outside the int64 window-second range cannot seek the carrier
	// column; refuse it before the snapshot opens, the way the empty-window
	// refusal above stays out of the transaction.
	if err := validateDimensionalComponentWindowBounds(q); err != nil {
		return nil, 0, err
	}
	if err := q.Group.Validate(); err != nil {
		return nil, 0, err
	}
	q.PageFilter = NewPageFilter(q.Page, q.PageSize)
	var components []dimensions.Component
	var total int64
	err := s.withOrgReadSnapshot(ctx, orgID, func(tx auditTx) error {
		var err error
		components, total, err = queryDimensionalPage(ctx, tx, orgID, q)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	return components, total, nil
}

func queryDimensionalPage(ctx context.Context, tx auditTx, orgID string, q DimensionalComponentQuery) ([]dimensions.Component, int64, error) {
	where, args, err := dimensionalWindowWhere(orgID, q)
	if err != nil {
		return nil, 0, err
	}
	var total int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM dimensional_components`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count dimensional components: %w", err)
	}
	var components []dimensions.Component
	filters := DimensionalComponentFilters{PageFilter: q.PageFilter}
	if err := listDimensionalComponents(ctx, tx, where, args, filters, &components); err != nil {
		return nil, 0, err
	}
	if components == nil {
		components = []dimensions.Component{}
	}
	return components, total, nil
}

// dimensionalWindowWhere renders the org+tenant scoped clause with the
// optional request, CSV external ID and meter/unit filters and the half-open event-time
// window. Each bound compares the exact (int64 whole-second carrier,
// nanosecond fraction) generated column event_time_unix_i as a row — not the
// numeric event_time_unix, whose operators are not leakproof under
// row-level security, so the bounds would demote to filters and every
// bounded read would scan the whole org prefix (the dimensional report path
// documents the same consequence). The window stays precise to the
// nanosecond and never rounds an event in or out.
func dimensionalWindowWhere(orgID string, q DimensionalComponentQuery) (string, []any, error) {
	where := " WHERE org_id = $1 AND tenant_id = $2"
	args := []any{orgID, q.TenantID}
	if q.RequestID != "" {
		args = append(args, q.RequestID)
		where += fmt.Sprintf(" AND request_id = $%d", len(args))
	}
	if q.CSVExternalID != "" {
		args = append(args, q.CSVExternalID)
		where += fmt.Sprintf(" AND csv_external_id = $%d", len(args))
	}
	if !q.From.IsZero() {
		var err error
		where, args, err = appendDimensionalComponentWindowBound(where, args, q.From, ">=")
		if err != nil {
			return "", nil, err
		}
	}
	if !q.To.IsZero() {
		var err error
		where, args, err = appendDimensionalComponentWindowBound(where, args, q.To, "<")
		if err != nil {
			return "", nil, err
		}
	}
	where, args = appendDimensionalMeterUnitFilter(where, args, q.Group)
	return where, args, nil
}
