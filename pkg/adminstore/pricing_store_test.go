package adminstore

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdatePricing_ArgIdxIncremented(t *testing.T) {
	// Verify that UpdatePricing generates correct $N placeholders.
	// Regression: argIdx was never incremented, causing all UPDATE columns
	// to use $1 and the WHERE clause to filter by the field value, not ID.

	tests := []struct {
		name      string
		params    UpdatePricingParams
		expectSQL string // expected query prefix to verify placeholder correctness
	}{
		{
			name: "single field update",
			params: UpdatePricingParams{
				ID:        123,
				InputPerM: ptr64(0.5),
			},
			expectSQL: `UPDATE models_pricing SET input_per_m = $1 WHERE id = $2`,
		},
		{
			name: "two fields update",
			params: UpdatePricingParams{
				ID:         456,
				InputPerM:  ptr64(0.1),
				OutputPerM: ptr64(0.2),
			},
			expectSQL: `UPDATE models_pricing SET input_per_m = $1, output_per_m = $2 WHERE id = $3`,
		},
		{
			name: "all fields update",
			params: UpdatePricingParams{
				ID:             789,
				InputPerM:      ptr64(0.1),
				OutputPerM:     ptr64(0.2),
				CacheWritePerM: ptr64(0.01),
				CacheReadPerM:  ptr64(0.005),
			},
			expectSQL: `UPDATE models_pricing SET input_per_m = $1, output_per_m = $2, cache_write_per_m = $3, cache_read_per_m = $4 WHERE id = $5`,
		},
		{
			// The operator stamp participates in the SET list with its own
			// $N placeholder, after the provenance fields.
			name: "rate and operator update",
			params: UpdatePricingParams{
				ID:        321,
				InputPerM: ptr64(0.5),
				UpdatedBy: ptrStr("root@example.com"),
			},
			expectSQL: `UPDATE models_pricing SET input_per_m = $1, updated_by = $2 WHERE id = $3`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedSQL string
			var capturedArgs []interface{}

			mock := &mockDB{
				queryRowFn: func(ctx context.Context, sql string, args ...interface{}) pgx.Row {
					capturedSQL = sql
					capturedArgs = args
					return &mockPGXRow{data: [][]interface{}{{
						int64(1), "test", "gpt-4", 0.5, 1.0, 0.01, 0.005, "manual", nil, nil, time.Now(), nil,
					}}}
				},
			}

			store := newForTest(mock, newTestLogger(), nil)

			_, err := store.UpdatePricing(context.Background(), tt.params)
			require.NoError(t, err)

			assert.Contains(t, capturedSQL, tt.expectSQL, "SQL placeholder mismatch — argIdx not incremented")

			// Verify args count matches $N placeholders in final WHERE clause
			// The query ends with: ... WHERE id = $N RETURNING ...
			// Count all $1-$N placeholders across the full query
			placeholderCount := 0
			for _, ch := range capturedSQL {
				if ch == '$' {
					placeholderCount++
				}
			}
			assert.Len(t, capturedArgs, placeholderCount, "args count must match $N placeholders in SQL")
		})
	}
}

func TestListPricing_ArgIdxIncremented(t *testing.T) {
	tests := []struct {
		name      string
		opts      ListPricingOptions
		expectSQL string
	}{
		{
			name:      "provider filter only",
			opts:      ListPricingOptions{Provider: "openai"},
			expectSQL: `SELECT id, provider, model, input_per_m, output_per_m, cache_write_per_m, cache_read_per_m, source, source_ref, updated_by, effective_from, effective_to FROM models_pricing WHERE 1=1 AND provider = $1`,
		},
		{
			name:      "provider + model filter",
			opts:      ListPricingOptions{Provider: "openai", Model: "gpt-4"},
			expectSQL: `SELECT id, provider, model, input_per_m, output_per_m, cache_write_per_m, cache_read_per_m, source, source_ref, updated_by, effective_from, effective_to FROM models_pricing WHERE 1=1 AND provider = $1 AND model = $2`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedSQL string
			var capturedArgs []interface{}

			rows := &mockPGXRows{
				data: [][]interface{}{},
			}

			mock := &mockDB{
				queryFn: func(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
					capturedSQL = sql
					capturedArgs = args
					return rows, nil
				},
			}

			store := newForTest(mock, newTestLogger(), nil)

			_, err := store.ListPricing(context.Background(), tt.opts)
			require.NoError(t, err)

			assert.Contains(t, capturedSQL, tt.expectSQL, "SQL placeholder mismatch — argIdx not incremented")

			// Count $N placeholders in expected SQL and verify args match
			expectedCount := 0
			for _, ch := range tt.expectSQL {
				if ch == '$' {
					expectedCount++
				}
			}
			assert.Len(t, capturedArgs, expectedCount, "args count mismatch with placeholders")
		})
	}
}

func TestUpdatePricing_NoFields(t *testing.T) {
	mock := &mockDB{}
	store := newForTest(mock, newTestLogger(), nil)

	_, err := store.UpdatePricing(context.Background(), UpdatePricingParams{ID: 1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no fields to update")
}

// Client-editable values make an update: the rate axes, effective_to and
// the operator-owned class. Provenance stamps alone do not, so they can
// never turn an empty patch into a write.
func TestUpdatePricingParams_HasEditableFields(t *testing.T) {
	stamp, class, ref := ptrStr("root@example.com"), ptrStr(PricingSourceManual), ptrStr(PricingOriginAdmin)
	cases := []struct {
		name   string
		params UpdatePricingParams
		want   bool
	}{
		{"empty patch", UpdatePricingParams{ID: 7}, false},
		{"operator stamp only", UpdatePricingParams{ID: 7, UpdatedBy: stamp}, false},
		{"reference stamp only", UpdatePricingParams{ID: 7, SourceRef: ref}, false},
		{"empty class only", UpdatePricingParams{ID: 7, Source: ptrStr("")}, false},
		{"operator-owned class", UpdatePricingParams{ID: 7, Source: class}, true},
		{"input rate", UpdatePricingParams{ID: 7, InputPerM: ptr64(3)}, true},
		{"output rate", UpdatePricingParams{ID: 7, OutputPerM: ptr64(3)}, true},
		{"cache write rate", UpdatePricingParams{ID: 7, CacheWritePerM: ptr64(3)}, true},
		{"cache read rate", UpdatePricingParams{ID: 7, CacheReadPerM: ptr64(3)}, true},
		{"effective_to", UpdatePricingParams{ID: 7, EffectiveTo: ptrTime(time.Now())}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.params.HasEditableFields())
		})
	}
}

// The schema's operator-owned classes are the only ones an admin write may
// produce. This is the store's floor for Go callers: the HTTP handlers
// refuse the other classes outright rather than rewriting them.
func TestAdminPricingSource(t *testing.T) {
	cases := map[string]string{
		"":            PricingSourceManual,
		"manual":      PricingSourceManual,
		"local_gpu":   PricingSourceLocalGPU,
		"catalog":     PricingSourceManual,
		"seed":        PricingSourceManual,
		"not-a-class": PricingSourceManual,
	}
	for requested, want := range cases {
		t.Run("requested "+requested, func(t *testing.T) {
			assert.Equal(t, want, AdminPricingSource(requested))
		})
	}
}

// Only the operator-owned classes are inputs; catalog and seed belong to
// the catalog machinery, and an unknown class is refused, never rewritten.
func TestValidatePricingSourceClass(t *testing.T) {
	for _, requested := range []string{"", PricingSourceManual, PricingSourceLocalGPU} {
		t.Run("accepted "+requested, func(t *testing.T) {
			assert.NoError(t, ValidatePricingSourceClass(requested))
		})
	}
	for _, requested := range []string{PricingSourceCatalog, PricingSourceSeed, "not-a-class", "MANUAL", " manual"} {
		t.Run("refused "+requested, func(t *testing.T) {
			err := ValidatePricingSourceClass(requested)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "source", "the error names the field")
			assert.Contains(t, err.Error(), PricingSourceManual)
			assert.Contains(t, err.Error(), PricingSourceLocalGPU)
		})
	}
}

func TestStampPricingCreate(t *testing.T) {
	t.Run("catalog claim and forged reference are overridden", func(t *testing.T) {
		p := CreatePricingParams{Source: "catalog", SourceRef: "litellm#openai/gpt-4o", UpdatedBy: "spoof@example.com"}
		StampPricingCreate(&p, "root@example.com")
		assert.Equal(t, PricingSourceManual, p.Source)
		assert.Equal(t, PricingOriginAdmin, p.SourceRef)
		assert.Equal(t, "root@example.com", p.UpdatedBy)
	})
	t.Run("operator-owned class survives", func(t *testing.T) {
		p := CreatePricingParams{Source: "local_gpu"}
		StampPricingCreate(&p, "root@example.com")
		assert.Equal(t, PricingSourceLocalGPU, p.Source)
		assert.Equal(t, PricingOriginAdmin, p.SourceRef)
	})
	t.Run("unknown operator leaves attribution empty", func(t *testing.T) {
		p := CreatePricingParams{}
		StampPricingCreate(&p, "")
		assert.Empty(t, p.UpdatedBy)
	})
	t.Run("unknown operator never keeps a caller's attribution", func(t *testing.T) {
		p := CreatePricingParams{UpdatedBy: "spoof@example.com"}
		StampPricingCreate(&p, "")
		assert.Empty(t, p.UpdatedBy, "attribution is server-derived or absent, never carried over")
	})
}

// After an edit the row is operator-owned: it takes the operator-owned
// class the edit asked for and otherwise keeps its class, with catalog and
// seed read as manual.
func TestStampPricingEdit(t *testing.T) {
	cases := map[string]struct{ before, requested, want string }{
		"no request keeps manual":                       {PricingSourceManual, "", PricingSourceManual},
		"no request keeps local_gpu":                    {PricingSourceLocalGPU, "", PricingSourceLocalGPU},
		"no request turns catalog into manual":          {PricingSourceCatalog, "", PricingSourceManual},
		"no request turns seed into manual":             {PricingSourceSeed, "", PricingSourceManual},
		"no request turns an unknown class into manual": {"unexpected", "", PricingSourceManual},
		"manual to local_gpu":                           {PricingSourceManual, PricingSourceLocalGPU, PricingSourceLocalGPU},
		"local_gpu to manual":                           {PricingSourceLocalGPU, PricingSourceManual, PricingSourceManual},
		"catalog to local_gpu":                          {PricingSourceCatalog, PricingSourceLocalGPU, PricingSourceLocalGPU},
		"a machinery class request is floored":          {PricingSourceLocalGPU, PricingSourceSeed, PricingSourceManual},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := UpdatePricingParams{}
			if tc.requested != "" {
				p.Source = ptrStr(tc.requested)
			}
			StampPricingEdit(&p, tc.before, "root@example.com")
			require.NotNil(t, p.Source)
			require.NotNil(t, p.SourceRef)
			require.NotNil(t, p.UpdatedBy)
			assert.Equal(t, tc.want, *p.Source)
			assert.Equal(t, PricingOriginAdmin, *p.SourceRef)
			assert.Equal(t, "root@example.com", *p.UpdatedBy)
		})
	}
	t.Run("reference and operator stamps are replaced", func(t *testing.T) {
		p := UpdatePricingParams{SourceRef: ptrStr("forged#x"), UpdatedBy: ptrStr("spoof@example.com")}
		StampPricingEdit(&p, PricingSourceCatalog, "root@example.com")
		assert.Equal(t, PricingOriginAdmin, *p.SourceRef, "the caller's reference is not written")
		assert.Equal(t, "root@example.com", *p.UpdatedBy, "the caller's operator is not written")
	})
	t.Run("unknown operator clears a caller's attribution", func(t *testing.T) {
		p := UpdatePricingParams{UpdatedBy: ptrStr("spoof@example.com")}
		StampPricingEdit(&p, PricingSourceCatalog, "")
		require.NotNil(t, p.UpdatedBy)
		assert.Empty(t, *p.UpdatedBy, "attribution is server-derived or empty, never carried over")
	})
}

func TestGetPricing_ByID(t *testing.T) {
	var capturedSQL string
	var capturedArgs []interface{}

	mock := &mockDB{
		queryRowFn: func(ctx context.Context, sql string, args ...interface{}) pgx.Row {
			capturedSQL = sql
			capturedArgs = args
			return &mockPGXRow{data: [][]interface{}{{
				int64(7), "openai", "gpt-4o", 2.5, 10.0, 0.01, 0.005, "manual", nil, "root@example.com", time.Now(), nil,
			}}}
		},
	}

	store := newForTest(mock, newTestLogger(), nil)
	entry, err := store.GetPricing(context.Background(), 7)
	require.NoError(t, err)

	assert.Contains(t, capturedSQL, `FROM models_pricing WHERE id = $1`)
	assert.Equal(t, []interface{}{int64(7)}, capturedArgs)
	assert.Equal(t, int64(7), entry.ID)
	assert.Equal(t, "openai", entry.Provider)
	assert.Equal(t, "gpt-4o", entry.Model)
	assert.InDelta(t, 2.5, entry.InputPerM, 1e-9)
	assert.Equal(t, "root@example.com", entry.UpdatedBy)
}

func TestGetPricing_NotFound(t *testing.T) {
	mock := &mockDB{
		queryRowFn: func(ctx context.Context, _ string, _ ...interface{}) pgx.Row {
			return &mockPGXRow{err: pgx.ErrNoRows}
		},
	}

	store := newForTest(mock, newTestLogger(), nil)
	_, err := store.GetPricing(context.Background(), 99)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get pricing")
}

func ptrStr(s string) *string { return &s }

func ptr64(f float64) *float64 { return &f }
