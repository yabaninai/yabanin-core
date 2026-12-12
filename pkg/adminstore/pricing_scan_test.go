package adminstore

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pricingColumnOIDs mirrors pricingReturningCols, column for column.
var pricingColumnOIDs = []uint32{
	pgtype.Int8OID, pgtype.TextOID, pgtype.TextOID,
	pgtype.NumericOID, pgtype.NumericOID, pgtype.NumericOID, pgtype.NumericOID,
	pgtype.TextOID, pgtype.TextOID, pgtype.TextOID,
	pgtype.TimestamptzOID, pgtype.TimestamptzOID,
}

// pgPricingRow is a single-row scanner that hands each destination exactly
// what pgx would for that column: a nil value is a SQL NULL, anything else
// is put on the wire by pgx's own encoder in the requested format.
type pgPricingRow struct {
	values       []any // one per pricing column; nil = NULL
	format       int16
	scanLocation *time.Location
	err          error
}

func (r pgPricingRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	m := pricingTypeMap(r.scanLocation)
	for i, dst := range dest {
		var src []byte
		if r.values[i] != nil {
			encoded, err := m.Encode(pricingColumnOIDs[i], r.format, r.values[i], nil)
			if err != nil {
				return err
			}
			src = encoded
		}
		if err := m.Scan(pricingColumnOIDs[i], r.format, src, dst); err != nil {
			return err
		}
	}
	return nil
}

func pricingTypeMap(loc *time.Location) *pgtype.Map {
	m := pgtype.NewMap()
	if loc != nil {
		m.RegisterType(&pgtype.Type{
			Name: "timestamptz", OID: pgtype.TimestamptzOID,
			Codec: &pgtype.TimestamptzCodec{ScanLocation: loc},
		})
	}
	return m
}

// pricingRowValues is one stored row with both cache axes NULL, which the
// schema allows (numeric DEFAULT 0, not NOT NULL).
func pricingRowValues() []any {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	return []any{int64(7), "openai", "gpt-4o", 2.5, 10.0, nil, nil, "manual", nil, "root@example.com", now, nil}
}

// A NULL cache rate must not break a row read: the schema allows it, and
// the before-image of an update or delete depends on the read succeeding.
func TestScanPricingRow_NullableColumns(t *testing.T) {
	for _, format := range []struct {
		name string
		code int16
	}{{"text", pgtype.TextFormatCode}, {"binary", pgtype.BinaryFormatCode}} {
		t.Run(format.name, func(t *testing.T) {
			entry, err := scanPricingRow(pgPricingRow{values: pricingRowValues(), format: format.code})
			require.NoError(t, err)
			assert.Equal(t, int64(7), entry.ID)
			assert.Equal(t, "openai", entry.Provider)
			assert.Equal(t, "gpt-4o", entry.Model)
			assert.InDelta(t, 2.5, entry.InputPerM, 0)
			assert.InDelta(t, 10.0, entry.OutputPerM, 0)
			assert.Zero(t, entry.CacheWritePerM, "NULL cache rate reads as no cache price")
			assert.Zero(t, entry.CacheReadPerM, "NULL cache rate reads as no cache price")
			assert.Equal(t, "manual", entry.Source)
			assert.Empty(t, entry.SourceRef)
			assert.Equal(t, "root@example.com", entry.UpdatedBy)
			assert.Nil(t, entry.EffectiveTo)
		})
	}
}

func TestScanPricingRow_PresentValues(t *testing.T) {
	values := pricingRowValues()
	values[5], values[6] = 0.25, 1.5
	values[8] = "litellm#openai/gpt-4o"
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	values[11] = end
	entry, err := scanPricingRow(pgPricingRow{values: values, format: pgtype.BinaryFormatCode})
	require.NoError(t, err)
	assert.InDelta(t, 0.25, entry.CacheWritePerM, 0)
	assert.InDelta(t, 1.5, entry.CacheReadPerM, 0)
	assert.Equal(t, "litellm#openai/gpt-4o", entry.SourceRef)
	require.NotNil(t, entry.EffectiveTo)
	assert.True(t, entry.EffectiveTo.Equal(end))
}

func TestScanPricingRow_PropagatesError(t *testing.T) {
	_, err := scanPricingRow(pgPricingRow{err: pgx.ErrNoRows})
	require.ErrorIs(t, err, pgx.ErrNoRows)
}

func TestPricingTypeMap_ScansInConfiguredZone(t *testing.T) {
	stored := time.Date(1800, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, format := range wireFormats {
		t.Run(format.name, func(t *testing.T) {
			m := pricingTypeMap(localMeanTime)
			data, err := m.Encode(pgtype.TimestamptzOID, format.code, stored, nil)
			require.NoError(t, err)
			var scanned pgtype.Timestamptz
			require.NoError(t, m.Scan(pgtype.TimestamptzOID, format.code, data, &scanned))
			require.True(t, scanned.Valid)
			assert.Same(t, localMeanTime, scanned.Time.Location())
			assert.True(t, stored.Equal(scanned.Time))
		})
	}
}
