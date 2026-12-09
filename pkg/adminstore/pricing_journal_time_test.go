package adminstore

// The database time domain is wider than a JSON time, and the journal
// writer re-encodes every document it redacts through generic JSON numbers.

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var wireFormats = []struct {
	name string
	code int16
}{{"text", pgtype.TextFormatCode}, {"binary", pgtype.BinaryFormatCode}}

// localMeanTime has an offset of whole minutes minus two seconds, as local
// mean time zones had: RFC 3339 spells it as -04:56, so an instant rendered
// in it reads back two seconds early.
var localMeanTime = time.FixedZone("LMT", -(4*3600 + 56*60 + 2))

// processZones are the zones a scan may land in.
var processZones = []struct {
	name string
	loc  *time.Location
}{
	{"UTC", time.UTC},
	{"local mean time", localMeanTime},
}

// withProcessZone runs fn with time.Local set to loc; pgx scans timestamptz
// into the process zone.
func withProcessZone(t *testing.T, loc *time.Location, fn func(t *testing.T)) {
	t.Helper()
	original := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = original })
	fn(t)
}

// storedTimesOutsideJSON are timestamptz values a JSON time cannot say, as
// pgx puts them on the wire, and the journal's spelling of each.
var storedTimesOutsideJSON = []struct {
	name  string
	value any
	want  string
}{
	{"five-digit year", time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC), "10000-01-01T00:00:00Z"},
	{"year before year zero", time.Date(-4712, 1, 1, 0, 0, 0, 0, time.UTC), "-4712-01-01T00:00:00Z"},
	{"open end", pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true}, "infinity"},
	{"open start", pgtype.Timestamptz{InfinityModifier: pgtype.NegativeInfinity, Valid: true}, "-infinity"},
}

// snapshotText is one text member of a journal snapshot, which the writer
// must have emitted.
func snapshotText(t *testing.T, raw any, key string) string {
	t.Helper()
	value := snapshotMember(t, raw, key)
	var text string
	require.NoError(t, json.Unmarshal(value, &text), "%s of %v", key, raw)
	return text
}

func snapshotMember(t *testing.T, raw any, key string) json.RawMessage {
	t.Helper()
	value, present := decodeSnapshotKey(t, raw, key)
	require.True(t, present, "%s missing from %v", key, raw)
	return value
}

// A row read back keeps the stored instant on its own terms: the scan
// succeeds where time.Time alone would fail on an open end, and the wire
// entry then holds an instant JSON refuses rather than a false date.
func TestScanPricingRow_StoredTimeOutsideJSON(t *testing.T) {
	for _, format := range wireFormats {
		for _, tc := range storedTimesOutsideJSON {
			t.Run(format.name+" "+tc.name, func(t *testing.T) {
				values := pricingRowValues()
				values[10], values[11] = tc.value, tc.value

				entry, err := scanPricingRow(pgPricingRow{values: values, format: format.code})

				require.NoError(t, err)
				require.NotNil(t, entry.EffectiveTo)
				openEnd := pgtype.InfinityModifier(0)
				if infinite, ok := tc.value.(pgtype.Timestamptz); ok {
					openEnd = infinite.InfinityModifier
				}
				assert.Equal(t, openEnd, entry.effectiveFromInfinity)
				assert.Equal(t, openEnd, entry.effectiveToInfinity)
				_, err = json.Marshal(entry)
				require.Error(t, err, "the wire entry cannot carry %s", tc.name)
			})
		}
	}
}

// A stored end date outside the JSON calendar never blocks the delete: the
// journal writes the instant as the database kept it.
func TestDeletePricingJournaled_SnapshotKeepsStoredTimeOutsideJSON(t *testing.T) {
	for _, format := range wireFormats {
		for _, tc := range storedTimesOutsideJSON {
			t.Run(format.name+" "+tc.name, func(t *testing.T) {
				values := pricingRowValues()
				values[11] = tc.value
				f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: values, format: format.code} })

				removed, err := f.store.DeletePricingJournaled(context.Background(), 7, pricingAuditEvent())

				require.NoError(t, err)
				require.NotNil(t, removed)
				assert.True(t, f.tx.committed, "the delete commits with its journal row")
				before := f.statement(t, "INSERT INTO admin_audit_logs").args[10]
				assert.Equal(t, tc.want, snapshotText(t, before, "effective_to"))
				assert.Equal(t, "2026-11-30T12:00:00Z", snapshotText(t, before, "effective_from"),
					"an ordinary instant keeps the wire's RFC 3339 form")
			})
		}
	}
	t.Run("effective_from beyond the calendar", func(t *testing.T) {
		values := pricingRowValues()
		values[10] = storedTimesOutsideJSON[0].value
		f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: values, format: pgtype.BinaryFormatCode} })

		_, err := f.store.DeletePricingJournaled(context.Background(), 7, pricingAuditEvent())

		require.NoError(t, err)
		assert.True(t, f.tx.committed)
		before := f.statement(t, "INSERT INTO admin_audit_logs").args[10]
		assert.Equal(t, "10000-01-01T00:00:00Z", snapshotText(t, before, "effective_from"))
		_, present := decodeSnapshotKey(t, before, "effective_to")
		assert.False(t, present, "the row has no end date")
	})
}

// Replacing such an end date is a repair, not a failure: the before side
// still carries the instant the edit replaced.
func TestUpdatePricingJournaled_RepairsStoredTimeOutsideJSON(t *testing.T) {
	until := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, format := range wireFormats {
		for _, tc := range storedTimesOutsideJSON {
			t.Run(format.name+" "+tc.name, func(t *testing.T) {
				before, after := pricingRowValues(), pricingRowValues()
				before[11], after[11] = tc.value, until
				f := newJournalFixture(func(sql string) pgx.Row {
					values := after
					if strings.Contains(sql, "FOR UPDATE") {
						values = before
					}
					return pgPricingRow{values: values, format: format.code}
				})

				_, stored, err := f.store.UpdatePricingJournaled(context.Background(),
					UpdatePricingParams{ID: 7, EffectiveTo: &until}, pricingAuditEvent())

				require.NoError(t, err)
				assert.True(t, f.tx.committed)
				require.NotNil(t, stored.EffectiveTo)
				assert.True(t, stored.EffectiveTo.Equal(until))
				audit := f.statement(t, "INSERT INTO admin_audit_logs").args
				assert.Equal(t, tc.want, snapshotText(t, audit[10], "effective_to"), "before: the instant replaced")
				assert.Equal(t, "2027-01-01T00:00:00Z", snapshotText(t, audit[11], "effective_to"), "after: the repair")
			})
		}
	}
}

// An edit that leaves a stored value in place which the response cannot
// carry is refused before commit: the journal never runs, the transaction
// rolls back and the error names what the request must set. A delete of
// the same row is not refused.
func TestUpdatePricingJournaled_RefusesResultTheResponseCannotCarry(t *testing.T) {
	cases := []struct {
		name  string
		store func(stored []any)
		edit  UpdatePricingParams
		field string
		value string
	}{
		{"NaN left on an untouched axis", func(v []any) { v[4] = math.NaN() },
			UpdatePricingParams{InputPerM: ptr64(3)}, "output_per_m", "NaN"},
		{"infinity left on an untouched axis", func(v []any) { v[6], v[5] = math.Inf(1), 0.5 },
			UpdatePricingParams{InputPerM: ptr64(3)}, "cache_read_per_m", "Infinity"},
		{"end date beyond the calendar left in place", func(v []any) { v[11] = storedTimesOutsideJSON[0].value },
			UpdatePricingParams{InputPerM: ptr64(3)}, "effective_to", "10000-01-01T00:00:00Z"},
		{"open end left in place", func(v []any) { v[11] = storedTimesOutsideJSON[2].value },
			UpdatePricingParams{InputPerM: ptr64(3)}, "effective_to", "infinity"},
		{"open start, which no edit can replace", func(v []any) { v[10] = storedTimesOutsideJSON[3].value },
			UpdatePricingParams{InputPerM: ptr64(3)}, "effective_from", "-infinity"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stored := pricingRowValues()
			tc.store(stored)
			// The stored result keeps every value the edit does not set.
			result := append([]any(nil), stored...)
			result[3] = 3.0
			f := newJournalFixture(func(sql string) pgx.Row {
				values := result
				if strings.Contains(sql, "FOR UPDATE") {
					values = stored
				}
				return pgPricingRow{values: values, format: pgtype.BinaryFormatCode}
			})
			edit := tc.edit
			edit.ID = 7

			_, _, err := f.store.UpdatePricingJournaled(context.Background(), edit, pricingAuditEvent())

			require.ErrorIs(t, err, ErrPricingUnrepresentable)
			assert.Contains(t, err.Error(), tc.field)
			assert.Contains(t, err.Error(), tc.value)
			assert.Equal(t, []string{"FOR UPDATE", "UPDATE models_pricing"}, f.sequence(), "no journal statement ran")
			assert.True(t, f.tx.rolledBack, "the issued edit is rolled back")
			assert.False(t, f.tx.committed)
		})
	}
	t.Run("the refused row can still be deleted", func(t *testing.T) {
		stored := pricingRowValues()
		stored[4] = math.NaN()
		f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: stored, format: pgtype.BinaryFormatCode} })

		_, err := f.store.DeletePricingJournaled(context.Background(), 7, pricingAuditEvent())

		require.NoError(t, err)
		assert.True(t, f.tx.committed)
		assert.Equal(t, "NaN", snapshotText(t, f.statement(t, "INSERT INTO admin_audit_logs").args[10], "output_per_m"))
	})
}

// Unrepresentable names every axis and leaves an ordinary row alone.
func TestPricingEntry_UnrepresentableNamesTheAxis(t *testing.T) {
	for _, tc := range nonFinitePrices {
		for i, axis := range []string{"input_per_m", "output_per_m", "cache_write_per_m", "cache_read_per_m"} {
			entry := PricingEntry{ID: 1, Provider: "openai", Model: "gpt-4o", Source: PricingSourceManual,
				EffectiveFrom: auditStamp, cacheWriteStored: true, cacheReadStored: true}
			rates := []*float64{&entry.InputPerM, &entry.OutputPerM, &entry.CacheWritePerM, &entry.CacheReadPerM}
			*rates[i] = tc.value

			err := entry.Unrepresentable()

			require.ErrorIs(t, err, ErrPricingUnrepresentable, "%s = %s", axis, tc.name)
			assert.Contains(t, err.Error(), axis)
			assert.Contains(t, err.Error(), tc.want)
		}
	}
	assert.NoError(t, (&PricingEntry{EffectiveFrom: auditStamp, ID: 9007199254740993}).Unrepresentable())
}

// The journal writer scrubs a snapshot by decoding and re-encoding it with
// generic JSON numbers, so a bigint id beyond float64's exact range is
// rounded as soon as any string of the same document is redacted. The
// snapshot therefore carries the id as a decimal string: details and
// snapshot name the same row exactly, redacted or not.
func TestPricingJournaled_SnapshotKeepsExactRowIDThroughRedaction(t *testing.T) {
	const canary = "SYNTHETIC-CANARY-0123456789"
	const id = int64(9007199254740993) // 2^53 + 1: no float64 holds it
	mutations := map[string]struct {
		run   func(f *journalFixture) error
		sides []int // journal arguments carrying a snapshot
	}{
		"delete": {func(f *journalFixture) error {
			_, err := f.store.DeletePricingJournaled(context.Background(), id, pricingAuditEvent())
			return err
		}, []int{10}},
		"update": {func(f *journalFixture) error {
			_, _, err := f.store.UpdatePricingJournaled(context.Background(),
				UpdatePricingParams{ID: id, InputPerM: ptr64(3)}, pricingAuditEvent())
			return err
		}, []int{10, 11}},
	}
	for mutation, m := range mutations {
		for name, redacted := range map[string]bool{"plain row": false, "redacted row": true} {
			t.Run(mutation+" "+name, func(t *testing.T) {
				values := pricingRowValues()
				values[0] = id
				if redacted {
					values[2] = "gpt-4o bearer " + canary
				}
				f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: values, format: pgtype.BinaryFormatCode} })

				require.NoError(t, m.run(f))

				audit := f.statement(t, "INSERT INTO admin_audit_logs").args
				assert.Equal(t, "id=9007199254740993", audit[3])
				for _, side := range m.sides {
					assert.Equal(t, "9007199254740993", snapshotText(t, audit[side], "id"), "details and snapshot %d agree", side)
				}
				if redacted {
					assert.Contains(t, audit[10], "[REDACTED]", "the redaction pass did rewrite the document")
					assert.NotContains(t, audit[10], canary)
				}
			})
		}
	}
}

// journalledInstants are stored instants and the journal text each must
// produce: UTC, so the text parses back to the exact stored instant.
var journalledInstants = []struct {
	name    string
	stored  time.Time
	journal string
}{
	{"ordinary", auditStamp, "2026-11-30T12:00:00Z"},
	{"local mean time era", time.Date(1800, 1, 1, 0, 0, 0, 0, time.UTC), "1800-01-01T00:00:00Z"},
	{"last returnable second", time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC), "9999-12-31T23:59:59Z"},
	{"fractional seconds", time.Date(2026, 11, 30, 12, 0, 0, 123456000, time.UTC), "2026-11-30T12:00:00.123456Z"},
}

// A stored instant is journalled in UTC and the text parses back to that
// exact instant, whatever zone the process scans in; the wire entry carries
// the same UTC instant, so the response and the journal never disagree.
func TestPricingJournal_InstantRoundTripsInEveryZone(t *testing.T) {
	for _, zone := range processZones {
		for _, format := range wireFormats {
			for _, tc := range journalledInstants {
				t.Run(zone.name+" "+format.name+" "+tc.name, func(t *testing.T) {
					withProcessZone(t, zone.loc, func(t *testing.T) {
						t.Helper()
						values := pricingRowValues()
						values[10], values[11] = tc.stored, tc.stored

						entry, err := scanPricingRow(pgPricingRow{values: values, format: format.code})

						require.NoError(t, err)
						assert.True(t, entry.EffectiveFrom.Equal(tc.stored), "the wire entry holds the stored instant")
						assert.Same(t, time.UTC, entry.EffectiveFrom.Location(), "the wire entry is in UTC")
						require.NotNil(t, entry.EffectiveTo)
						assert.True(t, entry.EffectiveTo.Equal(tc.stored))
						assert.Same(t, time.UTC, entry.EffectiveTo.Location())
						snapshot, err := pricingSnapshot(entry)
						require.NoError(t, err)
						for _, key := range []string{"effective_from", "effective_to"} {
							text := snapshotText(t, snapshot, key)
							assert.Equal(t, tc.journal, text)
							back, err := time.Parse(time.RFC3339Nano, text)
							require.NoError(t, err)
							assert.True(t, back.Equal(tc.stored), "%s parses back to the stored instant", key)
						}
					})
				})
			}
		}
	}
}

// The journal renders an instant in UTC whatever location the entry holds,
// so its text reads back as the stored instant.
func TestPricingSnapshotTime_RendersUTCForAnyLocation(t *testing.T) {
	stored := time.Date(1800, 1, 1, 0, 0, 0, 0, time.UTC)
	entry := &PricingEntry{EffectiveFrom: stored.In(localMeanTime)}

	snapshot, err := pricingSnapshot(entry)

	require.NoError(t, err)
	text := snapshotText(t, snapshot, "effective_from")
	assert.Equal(t, "1800-01-01T00:00:00Z", text)
	back, err := time.Parse(time.RFC3339Nano, text)
	require.NoError(t, err)
	assert.True(t, back.Equal(stored), "the journal instant is the stored instant, to the second")
}

// The four-digit-year boundary is judged on the UTC instant, not on the
// wall clock of the entry's location: the last local second of 9999 in a
// zone west of UTC is already year 10000 in UTC and is refused, and the
// first local second of 10000 in a zone east of UTC is still 9999 in UTC
// and is returned.
func TestPricingEntry_UnrepresentableBoundaryJudgedInUTC(t *testing.T) {
	west := localMeanTime
	east := time.FixedZone("plus thirty", 30*60)
	cases := []struct {
		name    string
		stored  time.Time
		refused bool
	}{
		{"UTC year 10000 read as local 9999", time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC).In(west), true},
		{"UTC 9999 read as local year 10000", time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC).In(east), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			entry := &PricingEntry{EffectiveFrom: auditStamp, EffectiveTo: &tc.stored}

			err := entry.Unrepresentable()

			if tc.refused {
				require.ErrorIs(t, err, ErrPricingUnrepresentable)
				assert.Contains(t, err.Error(), "effective_to")
				return
			}
			assert.NoError(t, err)
		})
	}
}

// The same stored UTC instant is decided the same way in every zone: an
// edit that leaves the first instant beyond the four-digit years in place
// is refused before commit, one that leaves the last instant of 9999 is not.
func TestUpdatePricingJournaled_BoundaryDecisionIsZoneIndependent(t *testing.T) {
	cases := []struct {
		name    string
		stored  time.Time
		refused bool
	}{
		{"first instant beyond the four-digit years", time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC), true},
		{"last instant of the four-digit years", time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC), false},
	}
	for _, zone := range processZones {
		for _, format := range wireFormats {
			for _, tc := range cases {
				t.Run(zone.name+" "+format.name+" "+tc.name, func(t *testing.T) {
					withProcessZone(t, zone.loc, func(t *testing.T) {
						t.Helper()
						stored := pricingRowValues()
						stored[11] = tc.stored
						result := append([]any(nil), stored...)
						result[3] = 3.0
						f := newJournalFixture(func(sql string) pgx.Row {
							values := result
							if strings.Contains(sql, "FOR UPDATE") {
								values = stored
							}
							return pgPricingRow{values: values, format: format.code}
						})

						_, _, err := f.store.UpdatePricingJournaled(context.Background(),
							UpdatePricingParams{ID: 7, InputPerM: ptr64(3)}, pricingAuditEvent())

						if tc.refused {
							require.ErrorIs(t, err, ErrPricingUnrepresentable)
							assert.False(t, f.tx.committed, "the refused edit is not committed")
							return
						}
						require.NoError(t, err)
						assert.True(t, f.tx.committed, "an encodable end date does not block the edit")
					})
				})
			}
		}
	}
}
