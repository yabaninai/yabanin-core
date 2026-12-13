package adminstore

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	pgconn "github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/pricing"
)

// pgPricingRows serves stored rows through pgx's own codec, column for
// column, as pgPricingRow does for one row.
type pgPricingRows struct {
	rows   [][]any
	format int16
	idx    int
}

func (r *pgPricingRows) Next() bool             { r.idx++; return r.idx <= len(r.rows) }
func (r *pgPricingRows) Err() error             { return nil }
func (r *pgPricingRows) Close()                 {}
func (r *pgPricingRows) RawValues() [][]byte    { return nil }
func (r *pgPricingRows) Values() ([]any, error) { return nil, nil }
func (r *pgPricingRows) Conn() *pgx.Conn        { return nil }
func (r *pgPricingRows) TypeMap() *pgtype.Map   { return pgtype.NewMap() }
func (r *pgPricingRows) FieldDescriptions() []pgconn.FieldDescription {
	return nil
}
func (r *pgPricingRows) CommandTag() pgconn.CommandTag { return pgconn.NewCommandTag("") }

func (r *pgPricingRows) Scan(dest ...any) error {
	return pgPricingRow{values: r.rows[r.idx-1], format: r.format}.Scan(dest...)
}

// listingStore is a store whose pricing list query returns rows.
func listingStore(format int16, rows ...[]any) *Store {
	return newForTest(&mockDB{queryFn: func(context.Context, string, ...any) (pgx.Rows, error) {
		return &pgPricingRows{rows: rows, format: format}, nil
	}}, newTestLogger(), nil)
}

// unreturnableInstants are stored timestamptz values a JSON time cannot
// say, as pgx puts them on the wire: the open ends, and a year beyond the
// four digits RFC 3339 has.
var unreturnableInstants = []struct {
	name  string
	value any
}{
	{"open end", pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true}},
	{"open start", pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}},
	{"five-digit year", time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)},
}

// Such an instant is schema-valid and the journal can still name it, but the
// read projection has no truthful spelling for it: the row is left out of
// the list and the rows around it come back whole and encodable.
func TestListPricing_LeavesUnreturnableInstantsOutOfTheWire(t *testing.T) {
	columns := []struct {
		name  string
		index int
	}{{"effective_from", 10}, {"effective_to", 11}}
	for _, column := range columns {
		for _, value := range unreturnableInstants {
			for _, format := range wireFormats {
				t.Run(column.name+" "+value.name+" "+format.name, func(t *testing.T) {
					before, exceptional, after := pricingRowValues(), pricingRowValues(), pricingRowValues()
					before[0], exceptional[0], after[0] = int64(1), int64(2), int64(3)
					exceptional[column.index] = value.value

					entries, err := listingStore(format.code, before, exceptional, after).ListPricing(context.Background(), ListPricingOptions{})

					require.NoError(t, err)
					require.Len(t, entries, 2, "the row without a JSON spelling is left out")
					assert.Equal(t, int64(1), entries[0].ID)
					assert.Equal(t, int64(3), entries[1].ID)
					_, err = json.Marshal(entries)
					require.NoError(t, err, "the whole list encodes")
				})
			}
		}
	}
}

// The by-id read of such a row is an error rather than a stand-in instant.
func TestGetPricing_RefusesUnreturnableInstant(t *testing.T) {
	for _, value := range unreturnableInstants {
		t.Run(value.name, func(t *testing.T) {
			values := pricingRowValues()
			values[10] = value.value
			store := newForTest(&mockDB{queryRowFn: func(context.Context, string, ...any) pgx.Row {
				return pgPricingRow{values: values, format: pgtype.BinaryFormatCode}
			}}, newTestLogger(), nil)

			entry, err := store.GetPricing(context.Background(), 7)

			require.ErrorIs(t, err, ErrPricingUnrepresentable)
			assert.Nil(t, entry)
		})
	}
}

// An ordinary row is unaffected, and the unset cache price of a row is read
// as the zero the pricer charges, so such a row stays listed.
func TestListPricing_KeepsOrdinaryAndNullCacheRows(t *testing.T) {
	plain, nullCache := pricingRowValues(), pricingRowValues()
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	plain[5], plain[6], plain[11] = 0.25, 1.5, end

	entries, err := listingStore(pgtype.BinaryFormatCode, plain, nullCache).ListPricing(context.Background(), ListPricingOptions{})

	require.NoError(t, err)
	require.Len(t, entries, 2)
	assert.InDelta(t, 0.25, entries[0].CacheWritePerM, 0)
	assert.True(t, entries[0].cacheWriteStored)
	require.NotNil(t, entries[0].EffectiveTo)
	assert.True(t, entries[0].EffectiveTo.Equal(end))
	assert.Zero(t, entries[1].CacheWritePerM)
	assert.False(t, entries[1].cacheWriteStored)
	assert.Nil(t, entries[1].EffectiveTo)
	_, err = json.Marshal(entries)
	require.NoError(t, err)
}

var importMapping = []CatalogPriceMap{{
	RegistryProvider: "openai", RegistryModel: "gpt-4o", CatalogProvider: "openai", CatalogModel: "gpt-4o",
}}

func importCatalog() pricing.PriceFile {
	return pricing.PriceFile{Source: "litellm@abc", Models: []pricing.PriceFileModel{
		{Provider: "openai", Model: "gpt-4o", Input: 2.5, Output: 10},
	}}
}

// importStore serves the active-row read of one mapping.
func importStore(values []any) *Store {
	return newForTest(&mockDB{queryRowFn: func(context.Context, string, ...any) pgx.Row {
		return pgPricingRow{values: values, format: pgtype.BinaryFormatCode}
	}}, newTestLogger(), nil)
}

// The catalog import reads the open row through the same scanner as the
// journaled writes, so an open-ended instant no longer fails that read:
// such a row is planned like any other open row whose price differs from
// the catalog, closed and replaced.
func TestImportCatalogPricing_PlansOnOpenEndedActiveRow(t *testing.T) {
	for _, value := range unreturnableInstants {
		t.Run(value.name, func(t *testing.T) {
			values := pricingRowValues()
			values[10], values[3] = value.value, 9.0 // a stored price the catalog changes

			result, err := importStore(values).ImportCatalogPricing(context.Background(), importCatalog(), importMapping, true, false, "root@example.com")

			require.NoError(t, err)
			assert.Equal(t, "dry_run", result.Mode)
			assert.Equal(t, 1, result.Created, "the row is planned for close and replace")
			assert.Zero(t, result.Unchanged)
			assert.Empty(t, result.Errors)
		})
	}
}

// An unset cache price reads as the zero the pricer charges, so an open row
// whose stored prices equal the catalog is unchanged, not replaced.
func TestImportCatalogPricing_ReadsNullCacheRatesAsNoCachePrice(t *testing.T) {
	values := pricingRowValues()
	values[5], values[6] = nil, nil

	result, err := importStore(values).ImportCatalogPricing(context.Background(), importCatalog(), importMapping, true, false, "root@example.com")

	require.NoError(t, err)
	assert.Equal(t, "dry_run", result.Mode)
	assert.Equal(t, 1, result.Unchanged)
	assert.Zero(t, result.Created)
	assert.Empty(t, result.Errors)
}
