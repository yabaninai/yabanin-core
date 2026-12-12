package adminstore

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// journalSnapshot is a decoded journal snapshot. The rate axes stay decoded
// JSON values so null, zero and a named non-finite value remain distinct;
// the id is the decimal string the journal writes.
type journalSnapshot struct {
	ID             string `json:"id"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	InputPerM      any    `json:"input_per_m"`
	OutputPerM     any    `json:"output_per_m"`
	CacheWritePerM any    `json:"cache_write_per_m"`
	CacheReadPerM  any    `json:"cache_read_per_m"`
	Source         string `json:"source"`
}

func decodeJournalSnapshot(t *testing.T, raw any) journalSnapshot {
	t.Helper()
	text, ok := raw.(string)
	require.True(t, ok, "snapshot argument must be text, got %T", raw)
	var snap journalSnapshot
	require.NoError(t, json.Unmarshal([]byte(text), &snap), "snapshot %q", text)
	return snap
}

func assertJournalRate(t *testing.T, want float64, raw any, msg ...any) {
	t.Helper()
	got, ok := raw.(float64)
	require.True(t, ok, "journal rate must be a JSON number, got %T", raw)
	assert.InDelta(t, want, got, 0, msg...)
}

// decodeSnapshotKey returns one member of a journal snapshot by name and
// whether the writer emitted it at all: decoding into a struct field of
// type any cannot tell an omitted member from an explicit null.
func decodeSnapshotKey(t *testing.T, raw any, key string) (json.RawMessage, bool) {
	t.Helper()
	text, ok := raw.(string)
	require.True(t, ok, "snapshot argument must be text, got %T", raw)
	var members map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(text), &members), "snapshot %q", text)
	value, present := members[key]
	return value, present
}

// cache_write_per_m and cache_read_per_m are nullable: an unset cache price
// and an explicit zero are different stored facts, although the wire entry
// flattens both to 0. The journal keeps them apart: the member is present
// in both cases and is an explicit JSON null when the row stored nothing.
func TestDeletePricingJournaled_SnapshotKeepsNullCacheRateApartFromZero(t *testing.T) {
	cases := []struct {
		name     string
		stored   any // as pgx puts it on the wire; nil is SQL NULL
		want     any
		wantText string
	}{
		{name: "NULL cache rates", stored: nil, want: nil, wantText: "null"},
		{name: "explicit zero cache rates", stored: 0.0, want: float64(0), wantText: "0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := pricingRowValues()
			row[5], row[6] = tc.stored, tc.stored
			f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: row} })

			removed, err := f.store.DeletePricingJournaled(context.Background(), 7, pricingAuditEvent())

			require.NoError(t, err)
			assert.Equal(t, tc.stored != nil, removed.cacheWriteStored, "the entry remembers whether a value was stored")
			assert.Equal(t, tc.stored != nil, removed.cacheReadStored)
			before := f.statement(t, "INSERT INTO admin_audit_logs").args[10]
			snap := decodeJournalSnapshot(t, before)
			assert.Equal(t, tc.want, snap.CacheWritePerM)
			assert.Equal(t, tc.want, snap.CacheReadPerM)
			for _, axis := range []string{"cache_write_per_m", "cache_read_per_m"} {
				value, present := decodeSnapshotKey(t, before, axis)
				assert.True(t, present, "%s is written, not omitted", axis)
				assert.JSONEq(t, tc.wantText, string(value), "%s of %q", axis, before)
			}
		})
	}
}

// Setting an unset cache axis to zero is a real change: the journal must
// read null → 0, and the SQL must carry the explicit zero.
func TestUpdatePricingJournaled_NullToZeroCacheRateIsAJournaledChange(t *testing.T) {
	before, after := pricingRowValues(), pricingRowValues()
	after[5], after[6] = 0.0, 0.0
	f := newJournalFixture(func(sql string) pgx.Row {
		if strings.Contains(sql, "FOR UPDATE") {
			return pgPricingRow{values: before}
		}
		return pgPricingRow{values: after}
	})

	zero := 0.0
	_, stored, err := f.store.UpdatePricingJournaled(context.Background(),
		UpdatePricingParams{ID: 7, CacheWritePerM: &zero, CacheReadPerM: &zero}, pricingAuditEvent())

	require.NoError(t, err)
	assert.Equal(t, []any{0.0, 0.0, PricingSourceManual, PricingOriginAdmin, "root@example.com", int64(7)},
		f.statement(t, "UPDATE models_pricing SET").args, "both axes are written as the number zero")
	assert.True(t, stored.cacheWriteStored, "the stored row holds a value on the axis")
	assert.True(t, stored.cacheReadStored)

	audit := f.statement(t, "INSERT INTO admin_audit_logs").args
	beforeSnap := decodeJournalSnapshot(t, audit[10])
	afterSnap := decodeJournalSnapshot(t, audit[11])
	assert.Nil(t, beforeSnap.CacheWritePerM, "before: the axis was unset")
	assert.Nil(t, beforeSnap.CacheReadPerM)
	assertJournalRate(t, 0, afterSnap.CacheWritePerM, "after: an explicit zero price")
	assertJournalRate(t, 0, afterSnap.CacheReadPerM)
	for _, snapshot := range []any{audit[10], audit[11]} {
		for _, axis := range []string{"cache_write_per_m", "cache_read_per_m"} {
			_, present := decodeSnapshotKey(t, snapshot, axis)
			assert.True(t, present, "%s of %q is written on both sides", axis, snapshot)
		}
	}
}

var nonFinitePrices = []struct {
	name  string
	value float64
	want  string
}{
	{"NaN", math.NaN(), "NaN"},
	{"positive infinity", math.Inf(1), "Infinity"},
	{"negative infinity", math.Inf(-1), "-Infinity"},
}

// PostgreSQL's numeric has no finite check: NaN is admissible even in a
// numeric(10,6) column, and ±Infinity in an unconstrained one. Such a
// price must not make the row impossible to repair or delete, and the
// journal names the value it replaced instead of failing to encode it.
func TestUpdatePricingJournaled_RepairsNonFiniteStoredPrice(t *testing.T) {
	for _, tc := range nonFinitePrices {
		t.Run(tc.name, func(t *testing.T) {
			stored, repaired := pricingRowValues(), pricingRowValues()
			stored[3], repaired[3] = tc.value, 3.0
			f := newJournalFixture(func(sql string) pgx.Row {
				if strings.Contains(sql, "FOR UPDATE") {
					return pgPricingRow{values: stored}
				}
				return pgPricingRow{values: repaired}
			})

			_, _, err := f.store.UpdatePricingJournaled(context.Background(),
				UpdatePricingParams{ID: 7, InputPerM: ptr64(3)}, pricingAuditEvent())

			require.NoError(t, err)
			assert.True(t, f.tx.committed)
			assert.Equal(t, []any{3.0, PricingSourceManual, PricingOriginAdmin, "root@example.com", int64(7)},
				f.statement(t, "UPDATE models_pricing SET").args)
			audit := f.statement(t, "INSERT INTO admin_audit_logs").args
			assert.Equal(t, tc.want, decodeJournalSnapshot(t, audit[10]).InputPerM, "before names the exceptional value")
			assertJournalRate(t, 3, decodeJournalSnapshot(t, audit[11]).InputPerM, "after is the finite repair")
		})
	}
}

func TestDeletePricingJournaled_RemovesNonFiniteStoredPrice(t *testing.T) {
	for _, tc := range nonFinitePrices {
		t.Run(tc.name, func(t *testing.T) {
			stored := pricingRowValues()
			stored[4] = tc.value
			f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: stored} })

			_, err := f.store.DeletePricingJournaled(context.Background(), 7, pricingAuditEvent())

			require.NoError(t, err)
			assert.True(t, f.tx.committed, "the delete commits with its journal row")
			snap := decodeJournalSnapshot(t, f.statement(t, "INSERT INTO admin_audit_logs").args[10])
			assert.Equal(t, tc.want, snap.OutputPerM, "the removed revision names its exceptional value")
			assertJournalRate(t, 2.5, snap.InputPerM)
		})
	}
}

// The journal writer scrubs the snapshots and the reason but never details,
// so details must not repeat the row's free text: a credential-looking
// provider or model reaches the record only through the scrubbed snapshots.
func TestPricingJournaled_DetailsCarryNoRowText(t *testing.T) {
	const canary = "SYNTHETIC-CANARY-0123456789"
	row := pricingRowValues()
	row[1], row[2] = "openai bearer "+canary, "gpt-4o bearer "+canary
	edited := append([]any(nil), row...)
	edited[3] = 3.0

	mutations := map[string]func(f *journalFixture) error{
		"create": func(f *journalFixture) error {
			_, err := f.store.CreatePricingJournaled(context.Background(),
				CreatePricingParams{Provider: row[1].(string), Model: row[2].(string), InputPerM: 2.5}, pricingAuditEvent())
			return err
		},
		"update": func(f *journalFixture) error {
			_, _, err := f.store.UpdatePricingJournaled(context.Background(),
				UpdatePricingParams{ID: 7, InputPerM: ptr64(3)}, pricingAuditEvent())
			return err
		},
		"delete": func(f *journalFixture) error {
			_, err := f.store.DeletePricingJournaled(context.Background(), 7, pricingAuditEvent())
			return err
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			f := newJournalFixture(func(sql string) pgx.Row {
				if strings.Contains(sql, "UPDATE models_pricing SET") {
					return pgPricingRow{values: edited}
				}
				return pgPricingRow{values: row}
			})

			require.NoError(t, mutate(f))

			audit := f.statement(t, "INSERT INTO admin_audit_logs").args
			assert.Equal(t, "id=7", audit[3], "details carry the stable row id only")
			for i, arg := range audit {
				text, _ := arg.(string)
				assert.NotContains(t, text, canary, "journal argument %d must not carry the row text", i)
			}
			assert.Contains(t, audit[10].(string)+audit[11].(string), "[REDACTED]", "the snapshots still identify the row, scrubbed")
		})
	}
}

// Each text column of a snapshot is bounded: a column at the limit passes
// whole, one byte more is cut and marked on a rune boundary, and the id and
// the rates are never touched.
func TestPricingSnapshot_BoundsTextColumns(t *testing.T) {
	before, after := pricingRowValues(), pricingRowValues()
	before[1] = strings.Repeat("p", pricingSnapshotTextMax)
	before[2] = strings.Repeat("€", 171) // 513 bytes: the byte limit falls inside a rune
	after[1], after[2], after[3] = before[1], before[2], 3.0
	f := newJournalFixture(func(sql string) pgx.Row {
		if strings.Contains(sql, "FOR UPDATE") {
			return pgPricingRow{values: before}
		}
		return pgPricingRow{values: after}
	})

	_, _, err := f.store.UpdatePricingJournaled(context.Background(),
		UpdatePricingParams{ID: 7, InputPerM: ptr64(3)}, pricingAuditEvent())

	require.NoError(t, err)
	audit := f.statement(t, "INSERT INTO admin_audit_logs").args
	beforeSnap, afterSnap := decodeJournalSnapshot(t, audit[10]), decodeJournalSnapshot(t, audit[11])
	assert.Equal(t, before[1], beforeSnap.Provider, "a column at the limit is kept whole")
	const marker = "…[truncated]"
	assert.True(t, utf8.ValidString(beforeSnap.Model), "the cut keeps the snapshot valid UTF-8")
	require.True(t, strings.HasSuffix(beforeSnap.Model, marker), "the cut is marked: %q", beforeSnap.Model)
	assert.Equal(t, strings.Repeat("€", 170), strings.TrimSuffix(beforeSnap.Model, marker), "cut back to the rune boundary")
	assert.Equal(t, beforeSnap.Model, afterSnap.Model)
	assert.Equal(t, "7", beforeSnap.ID)
	assertJournalRate(t, 2.5, beforeSnap.InputPerM, "the rates are never cut")
	assertJournalRate(t, 3, afterSnap.InputPerM)
}
