package adminstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Source classes of models_pricing. The catalog machinery (import, day-0
// sync, promotion) owns the catalog and seed classes. The day-0 sync and
// the rates-catalog promotion read `source` when they plan and skip a row
// that is manual or local_gpu at that moment; applying a planned update
// closes the row by id without reading the class again, so a correction
// that commits after the plan was made can still be closed and replaced by
// that run. A catalog import does not look at the class and replaces the
// open row of a mapped model whenever its price differs.
const (
	PricingSourceManual   = "manual"
	PricingSourceCatalog  = "catalog"
	PricingSourceLocalGPU = "local_gpu"
	PricingSourceSeed     = "seed"
)

// PricingOriginAdmin is the source_ref stamped on rows an operator enters or
// edits through the admin API: the schema's per-source reference slot is
// where an admin-entered price records where it came from.
const PricingOriginAdmin = "internal:admin-api"

// Journal resource and action names of the pricing mutations.
const (
	PricingResource     = "models_pricing"
	PricingActionCreate = "pricing_create"
	PricingActionUpdate = "pricing_update"
	PricingActionDelete = "pricing_delete"
)

// PricingEntry represents a row in the models_pricing table.
type PricingEntry struct {
	ID             int64      `json:"id"`
	Provider       string     `json:"provider"`
	Model          string     `json:"model"`
	InputPerM      float64    `json:"input_per_m"`
	OutputPerM     float64    `json:"output_per_m"`
	CacheWritePerM float64    `json:"cache_write_per_m"`
	CacheReadPerM  float64    `json:"cache_read_per_m"`
	Source         string     `json:"source"`
	SourceRef      string     `json:"source_ref,omitempty"`
	UpdatedBy      string     `json:"updated_by,omitempty"`
	EffectiveFrom  time.Time  `json:"effective_from"`
	EffectiveTo    *time.Time `json:"effective_to,omitempty"`
	// cacheWriteStored and cacheReadStored record whether the row holds a
	// value on its nullable cache axis. The exported axes flatten an unset
	// cache price to 0 for the wire; only the audit journal tells the two
	// apart.
	cacheWriteStored bool
	cacheReadStored  bool
	// effectiveFromInfinity and effectiveToInfinity mark an open-ended
	// timestamptz (±infinity), which time.Time cannot hold: the exported
	// fields then carry the nearest instant JSON cannot encode.
	effectiveFromInfinity pgtype.InfinityModifier
	effectiveToInfinity   pgtype.InfinityModifier
}

// CreatePricingParams holds parameters for creating a new pricing entry.
// Source is the operator-owned class to store (empty means manual).
type CreatePricingParams struct {
	Provider       string  `json:"provider"`
	Model          string  `json:"model"`
	InputPerM      float64 `json:"input_per_m"`
	OutputPerM     float64 `json:"output_per_m"`
	CacheWritePerM float64 `json:"cache_write_per_m"`
	CacheReadPerM  float64 `json:"cache_read_per_m"`
	Source         string  `json:"source,omitempty"`
	SourceRef      string  `json:"source_ref,omitempty"`
	UpdatedBy      string  `json:"updated_by,omitempty"`
}

// UpdatePricingParams holds parameters for updating an existing pricing entry.
type UpdatePricingParams struct {
	ID             int64      `json:"-"`
	InputPerM      *float64   `json:"input_per_m,omitempty"`
	OutputPerM     *float64   `json:"output_per_m,omitempty"`
	CacheWritePerM *float64   `json:"cache_write_per_m,omitempty"`
	CacheReadPerM  *float64   `json:"cache_read_per_m,omitempty"`
	EffectiveTo    *time.Time `json:"effective_to,omitempty"`
	// Source is the operator-owned class the edit asks for; nil or empty
	// leaves the class alone.
	Source *string `json:"source,omitempty"`
	// SourceRef and UpdatedBy are server-owned provenance. They are never
	// decoded from request bodies: the store stamps them from the row being
	// edited and the authenticated operator.
	SourceRef *string `json:"-"`
	UpdatedBy *string `json:"-"`
}

// HasEditableFields reports whether the update carries a client-editable
// value: a rate axis, effective_to or a non-empty operator-owned class.
// Provenance stamps do not count: a write that only re-stamps the row is
// not an edit.
func (p UpdatePricingParams) HasEditableFields() bool {
	return p.InputPerM != nil || p.OutputPerM != nil || p.CacheWritePerM != nil ||
		p.CacheReadPerM != nil || p.EffectiveTo != nil || (p.Source != nil && *p.Source != "")
}

// ListPricingOptions holds filter options for listing pricing entries.
type ListPricingOptions struct {
	Provider string // Optional filter by provider
	Model    string // Optional filter by model
	Active   bool   // If true, only return entries where effective_to IS NULL
}

// AdminPricingSource maps a source class to the class an admin-entered or
// admin-edited row may carry. It is the store's floor: only operator-owned
// classes survive, so this path never writes catalog or seed, whichever
// class a caller claims.
func AdminPricingSource(requested string) string {
	if requested == PricingSourceLocalGPU {
		return PricingSourceLocalGPU
	}
	return PricingSourceManual
}

// ValidatePricingSourceClass checks the class a client asked for. Only the
// operator-owned classes are inputs: catalog and seed are written by the
// catalog machinery alone, and no other class is rewritten silently. An
// empty class is no request.
func ValidatePricingSourceClass(requested string) error {
	switch requested {
	case "", PricingSourceManual, PricingSourceLocalGPU:
		return nil
	default:
		return fmt.Errorf("source must be %s or %s", PricingSourceManual, PricingSourceLocalGPU)
	}
}

// StampPricingCreate sets the provenance of an admin-entered row: the
// operator-owned class requested (manual unless local_gpu), the admin
// origin reference and the operator identity. The attribution is always
// the one the server knows, so a caller's is never kept when it is unknown.
func StampPricingCreate(p *CreatePricingParams, operator string) {
	p.Source, p.SourceRef = AdminPricingSource(p.Source), PricingOriginAdmin
	p.UpdatedBy = operator
}

// StampPricingEdit sets the provenance of a row an operator just edited.
// The row is operator-owned afterwards: it takes the operator-owned class
// the edit asked for and otherwise keeps its class, with catalog and seed
// read as manual, since an operator's correction is no longer machinery
// data. The origin reference and the attribution are the server's alone.
func StampPricingEdit(p *UpdatePricingParams, beforeSource, operator string) {
	source := AdminPricingSource(beforeSource)
	if p.Source != nil && *p.Source != "" {
		source = AdminPricingSource(*p.Source)
	}
	ref := PricingOriginAdmin
	p.Source, p.SourceRef, p.UpdatedBy = &source, &ref, &operator
}

// pricingQuerier is the single-row query surface shared by the pool and an
// open transaction, so each pricing write runs unchanged inside either.
type pricingQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// CreatePricing inserts a new pricing entry into models_pricing.
// It automatically sets effective_from to now() and effective_to to NULL (active).
func (s *Store) CreatePricing(ctx context.Context, p CreatePricingParams) (*PricingEntry, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}
	return insertPricingRow(ctx, s.db, p)
}

// insertPricingRow inserts on q (the pool or an open transaction) and
// returns the stored row. An empty source defaults to manual.
func insertPricingRow(ctx context.Context, q pricingQuerier, p CreatePricingParams) (*PricingEntry, error) {
	source := p.Source
	if source == "" {
		source = PricingSourceManual
	}
	if err := validatePricingSource(source); err != nil {
		return nil, err
	}
	entry, err := scanPricingRow(q.QueryRow(ctx, `
		INSERT INTO models_pricing (provider, model, input_per_m, output_per_m, cache_write_per_m, cache_read_per_m, source, source_ref, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), NULLIF($9, ''))
		RETURNING `+pricingReturningCols+`
	`, p.Provider, p.Model, p.InputPerM, p.OutputPerM, p.CacheWritePerM, p.CacheReadPerM, source, p.SourceRef, p.UpdatedBy))
	if err != nil {
		return nil, fmt.Errorf("create pricing: %w", err)
	}
	return entry, nil
}

// pricingUpdateSets converts a partial update into SET column/value pairs,
// preserving the historical column order: rate axes, effective_to, then the
// provenance fields.
func pricingUpdateSets(p UpdatePricingParams) ([]string, []any, error) {
	cols := make([]string, 0, 7)
	vals := make([]any, 0, 7)
	rates := []struct {
		col  string
		rate *float64
	}{
		{"input_per_m", p.InputPerM},
		{"output_per_m", p.OutputPerM},
		{"cache_write_per_m", p.CacheWritePerM},
		{"cache_read_per_m", p.CacheReadPerM},
	}
	for _, r := range rates {
		if r.rate != nil {
			cols = append(cols, r.col)
			vals = append(vals, *r.rate)
		}
	}
	if p.EffectiveTo != nil {
		cols = append(cols, "effective_to")
		vals = append(vals, *p.EffectiveTo)
	}
	if p.Source != nil {
		if err := validatePricingSource(*p.Source); err != nil {
			return nil, nil, err
		}
		cols = append(cols, "source")
		vals = append(vals, *p.Source)
	}
	if p.SourceRef != nil {
		cols = append(cols, "source_ref")
		vals = append(vals, *p.SourceRef)
	}
	if p.UpdatedBy != nil {
		cols = append(cols, "updated_by")
		vals = append(vals, *p.UpdatedBy)
	}
	if len(cols) == 0 {
		return nil, nil, fmt.Errorf("no fields to update")
	}
	return cols, vals, nil
}

// UpdatePricing modifies an existing pricing entry.
// If EffectiveTo is set, it marks the entry as deprecated/expired.
func (s *Store) UpdatePricing(ctx context.Context, p UpdatePricingParams) (*PricingEntry, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}
	return updatePricingRow(ctx, s.db, p)
}

// updatePricingRow applies the partial update on q (the pool or an open
// transaction) and returns the stored row.
func updatePricingRow(ctx context.Context, q pricingQuerier, p UpdatePricingParams) (*PricingEntry, error) {
	cols, vals, err := pricingUpdateSets(p)
	if err != nil {
		return nil, err
	}

	query := `UPDATE models_pricing SET`
	for i, col := range cols {
		if i > 0 {
			query += ","
		}
		query += fmt.Sprintf(" %s = $%d", col, i+1)
	}
	query += fmt.Sprintf(" WHERE id = $%d RETURNING "+pricingReturningCols, len(cols)+1)
	vals = append(vals, p.ID)

	entry, err := scanPricingRow(q.QueryRow(ctx, query, vals...))
	if err != nil {
		return nil, fmt.Errorf("update pricing: %w", err)
	}
	return entry, nil
}

// DeletePricing permanently removes a pricing entry from models_pricing.
func (s *Store) DeletePricing(ctx context.Context, id int64) error {
	if s.db == nil {
		return fmt.Errorf("database not available")
	}
	_, err := removePricingRow(ctx, s.db, id)
	return err
}

// removePricingRow deletes on q and returns the removed revision: the row
// comes back from the DELETE itself, never from a separate pre-read.
func removePricingRow(ctx context.Context, q pricingQuerier, id int64) (*PricingEntry, error) {
	entry, err := scanPricingRow(q.QueryRow(ctx,
		`DELETE FROM models_pricing WHERE id = $1 RETURNING `+pricingReturningCols, id))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("pricing entry with id %d not found", id)
		}
		return nil, fmt.Errorf("delete pricing: %w", err)
	}
	return entry, nil
}

// GetPricing returns a single pricing entry by id. A row whose stored
// instant has no JSON spelling is an error, not a stand-in date.
func (s *Store) GetPricing(ctx context.Context, id int64) (*PricingEntry, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}
	entry, err := scanPricingRow(s.db.QueryRow(ctx,
		`SELECT `+pricingReturningCols+` FROM models_pricing WHERE id = $1`, id))
	if err != nil {
		return nil, fmt.Errorf("get pricing: %w", err)
	}
	if err := entry.unreturnableTime(); err != nil {
		return nil, fmt.Errorf("get pricing: %w", err)
	}
	return entry, nil
}

// ListPricing returns pricing entries with optional filters. A row whose
// stored instant has no JSON spelling (an open end, a year beyond four
// digits) is left out rather than answered with a stand-in date that would
// make the whole list unencodable; such a row can still be edited, deleted
// and journalled by id.
func (s *Store) ListPricing(ctx context.Context, opts ListPricingOptions) ([]PricingEntry, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}

	query := `SELECT ` + pricingReturningCols + ` FROM models_pricing WHERE 1=1`
	args := []interface{}{}
	argIdx := 1

	if opts.Provider != "" {
		query += fmt.Sprintf(" AND provider = $%d", argIdx)
		args = append(args, opts.Provider)
		argIdx++
	}
	if opts.Model != "" {
		query += fmt.Sprintf(" AND model = $%d", argIdx)
		args = append(args, opts.Model)
	}
	if opts.Active {
		query += " AND effective_to IS NULL"
	}

	query += " ORDER BY provider, model, effective_from DESC"

	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list pricing: %w", err)
	}
	defer rows.Close()

	var entries []PricingEntry
	for rows.Next() {
		var e PricingEntry
		var buf pricingScanBuf
		buf.entry = &e
		if err := rows.Scan(buf.dest()...); err != nil {
			break
		}
		buf.finish()
		if e.unreturnableTime() != nil {
			continue
		}
		entries = append(entries, e)
	}

	return entries, nil
}

const pricingReturningCols = `id, provider, model, input_per_m, output_per_m, cache_write_per_m, cache_read_per_m, source, source_ref, updated_by, effective_from, effective_to`

type pricingScanBuf struct {
	entry      *PricingEntry
	cacheWrite sql.NullFloat64
	cacheRead  sql.NullFloat64
	sourceRef  sql.NullString
	updatedBy  sql.NullString
	// The two timestamptz columns are read as pgtype.Timestamptz: unlike
	// time.Time it keeps an open-ended value (±infinity), which the schema
	// allows and which would otherwise make the row unreadable.
	effectiveFrom pgtype.Timestamptz
	effectiveTo   pgtype.Timestamptz
}

func (b *pricingScanBuf) dest() []any {
	return []any{
		&b.entry.ID, &b.entry.Provider, &b.entry.Model,
		&b.entry.InputPerM, &b.entry.OutputPerM, &b.cacheWrite, &b.cacheRead,
		&b.entry.Source, &b.sourceRef, &b.updatedBy,
		&b.effectiveFrom, &b.effectiveTo,
	}
}

// finish resolves the nullable columns. A NULL cache rate reads as no
// cache price: 0, what the serving pricer charges through COALESCE. Whether
// the row held a value at all is kept for the journal, which must not
// report an unset axis as a zero price. A NULL effective_to stays nil.
func (b *pricingScanBuf) finish() {
	b.entry.CacheWritePerM, b.entry.cacheWriteStored = b.cacheWrite.Float64, b.cacheWrite.Valid
	b.entry.CacheReadPerM, b.entry.cacheReadStored = b.cacheRead.Float64, b.cacheRead.Valid
	if b.sourceRef.Valid {
		b.entry.SourceRef = b.sourceRef.String
	}
	if b.updatedBy.Valid {
		b.entry.UpdatedBy = b.updatedBy.String
	}
	b.entry.EffectiveFrom = pricingStoredTime(b.effectiveFrom, &b.entry.effectiveFromInfinity)
	if b.effectiveTo.Valid {
		to := pricingStoredTime(b.effectiveTo, &b.entry.effectiveToInfinity)
		b.entry.EffectiveTo = &to
	}
}

// pricingOpenEndedFuture and pricingOpenEndedPast stand in the wire entry
// for an open-ended timestamptz. JSON has no spelling for it, so the entry
// holds the first instant beyond RFC 3339's four-digit years on that side:
// a response carrying it fails to encode instead of reporting a false date,
// and an edit that would leave one in place is refused before commit (see
// Unrepresentable). The journal writes the database's own spelling.
var (
	pricingOpenEndedFuture = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	pricingOpenEndedPast   = time.Date(-1, 1, 1, 0, 0, 0, 0, time.UTC)
)

// pricingStoredTime resolves one scanned timestamptz into the entry's wire
// time and records an open-ended value in infinity. A finite instant is
// kept in UTC, the calendar the wire entry, the journal and the
// returnability check share: RFC 3339 cannot spell a zone offset with
// seconds, such as local mean time, so pgx's process-zone time would drift.
func pricingStoredTime(tz pgtype.Timestamptz, infinity *pgtype.InfinityModifier) time.Time {
	*infinity = tz.InfinityModifier
	switch tz.InfinityModifier {
	case pgtype.Infinity:
		return pricingOpenEndedFuture
	case pgtype.NegativeInfinity:
		return pricingOpenEndedPast
	}
	return tz.Time.UTC()
}

// scanPricingRow reads one pricing row through any single-row scanner.
func scanPricingRow(row pgx.Row) (*PricingEntry, error) {
	var entry PricingEntry
	var buf pricingScanBuf
	buf.entry = &entry
	if err := row.Scan(buf.dest()...); err != nil {
		return nil, err
	}
	buf.finish()
	return &entry, nil
}

func validatePricingSource(source string) error {
	switch source {
	case PricingSourceManual, PricingSourceCatalog, PricingSourceLocalGPU, PricingSourceSeed:
		return nil
	default:
		return fmt.Errorf("pricing source %q is not allowed", source)
	}
}
