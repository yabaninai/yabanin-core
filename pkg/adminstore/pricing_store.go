package adminstore

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"time"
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
}

// CreatePricingParams holds parameters for creating a new pricing entry.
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
	Source         *string    `json:"source,omitempty"`
	SourceRef      *string    `json:"source_ref,omitempty"`
	// UpdatedBy stamps the operator identity on the row. It is not decoded
	// from request bodies; handlers set it from the authenticated admin.
	UpdatedBy *string `json:"-"`
}

// ListPricingOptions holds filter options for listing pricing entries.
type ListPricingOptions struct {
	Provider string // Optional filter by provider
	Model    string // Optional filter by model
	Active   bool   // If true, only return entries where effective_to IS NULL
}

// CreatePricing inserts a new pricing entry into models_pricing.
// It automatically sets effective_from to now() and effective_to to NULL (active).
func (s *Store) CreatePricing(ctx context.Context, p CreatePricingParams) (*PricingEntry, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}

	source := p.Source
	if source == "" {
		source = "manual"
	}
	if err := validatePricingSource(source); err != nil {
		return nil, err
	}

	var entry PricingEntry
	var buf pricingScanBuf
	buf.entry = &entry
	err := s.db.QueryRow(ctx, `
		INSERT INTO models_pricing (provider, model, input_per_m, output_per_m, cache_write_per_m, cache_read_per_m, source, source_ref, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), NULLIF($9, ''))
		RETURNING `+pricingReturningCols+`
	`, p.Provider, p.Model, p.InputPerM, p.OutputPerM, p.CacheWritePerM, p.CacheReadPerM, source, p.SourceRef, p.UpdatedBy).Scan(buf.dest()...)
	if err != nil {
		return nil, fmt.Errorf("create pricing: %w", err)
	}
	buf.finish()

	return &entry, nil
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

	var entry PricingEntry
	var buf pricingScanBuf
	buf.entry = &entry
	if err := s.db.QueryRow(ctx, query, vals...).Scan(buf.dest()...); err != nil {
		return nil, fmt.Errorf("update pricing: %w", err)
	}
	buf.finish()

	return &entry, nil
}

// DeletePricing permanently removes a pricing entry from models_pricing.
func (s *Store) DeletePricing(ctx context.Context, id int64) error {
	if s.db == nil {
		return fmt.Errorf("database not available")
	}

	result, err := s.db.Exec(ctx, "DELETE FROM models_pricing WHERE id = $1", id)
	if err != nil {
		return fmt.Errorf("delete pricing: %w", err)
	}

	rowsAffected := result.RowsAffected()
	if rowsAffected == 0 {
		return fmt.Errorf("pricing entry with id %d not found", id)
	}

	return nil
}

// GetPricing returns a single pricing entry by id.
func (s *Store) GetPricing(ctx context.Context, id int64) (*PricingEntry, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}

	var entry PricingEntry
	var buf pricingScanBuf
	buf.entry = &entry
	err := s.db.QueryRow(ctx,
		`SELECT `+pricingReturningCols+` FROM models_pricing WHERE id = $1`, id).Scan(buf.dest()...)
	if err != nil {
		return nil, fmt.Errorf("get pricing: %w", err)
	}
	buf.finish()

	return &entry, nil
}

// ListPricing returns pricing entries with optional filters.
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
		entries = append(entries, e)
	}

	return entries, nil
}

const pricingReturningCols = `id, provider, model, input_per_m, output_per_m, cache_write_per_m, cache_read_per_m, source, source_ref, updated_by, effective_from, effective_to`

type pricingScanBuf struct {
	entry     *PricingEntry
	sourceRef sql.NullString
	updatedBy sql.NullString
}

func (b *pricingScanBuf) dest() []any {
	return []any{
		&b.entry.ID, &b.entry.Provider, &b.entry.Model,
		&b.entry.InputPerM, &b.entry.OutputPerM, &b.entry.CacheWritePerM, &b.entry.CacheReadPerM,
		&b.entry.Source, &b.sourceRef, &b.updatedBy,
		&b.entry.EffectiveFrom, &b.entry.EffectiveTo,
	}
}

func (b *pricingScanBuf) finish() {
	if b.sourceRef.Valid {
		b.entry.SourceRef = b.sourceRef.String
	}
	if b.updatedBy.Valid {
		b.entry.UpdatedBy = b.updatedBy.String
	}
}

func validatePricingSource(source string) error {
	switch source {
	case "manual", "catalog", "local_gpu", "seed":
		return nil
	default:
		return fmt.Errorf("pricing source %q is not allowed", source)
	}
}

// maxPricingRateMicros is the largest rate the numeric(10,6) column holds:
// 9999.999999 USD per million tokens.
const maxPricingRateMicros = 9999999999

// ValidatePricingRate checks one per-million-token rate against the
// models_pricing column bounds: finite, non-negative, and within
// numeric(10,6). field is the wire field name so the error can blame one
// axis. Rates are compared in micro-USD: 9999.9999995 fails at the column
// despite float rounding, but such values have no exact float64
// representation and are accepted here as an unavoidable representation
// corner.
func ValidatePricingRate(field string, rate float64) error {
	if math.IsNaN(rate) || math.IsInf(rate, 0) {
		return fmt.Errorf("%s must be a finite number", field)
	}
	if math.Round(rate*1e6) < 0 {
		return fmt.Errorf("%s must not be negative", field)
	}
	if math.Round(rate*1e6) > maxPricingRateMicros {
		return fmt.Errorf("%s exceeds the numeric(10,6) column limit (max 9999.999999)", field)
	}
	return nil
}

// ValidatePricingRates validates every rate axis of a create payload.
func ValidatePricingRates(p CreatePricingParams) error {
	for _, r := range []struct {
		field string
		rate  float64
	}{
		{"input_per_m", p.InputPerM},
		{"output_per_m", p.OutputPerM},
		{"cache_write_per_m", p.CacheWritePerM},
		{"cache_read_per_m", p.CacheReadPerM},
	} {
		if err := ValidatePricingRate(r.field, r.rate); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePricingUpdateRates validates the rate axes set by an update payload.
// Unset (nil) axes are skipped.
func ValidatePricingUpdateRates(p UpdatePricingParams) error {
	for _, r := range []struct {
		field string
		rate  *float64
	}{
		{"input_per_m", p.InputPerM},
		{"output_per_m", p.OutputPerM},
		{"cache_write_per_m", p.CacheWritePerM},
		{"cache_read_per_m", p.CacheReadPerM},
	} {
		if r.rate != nil {
			if err := ValidatePricingRate(r.field, *r.rate); err != nil {
				return err
			}
		}
	}
	return nil
}
