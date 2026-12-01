package adminstore

// Real-database acceptance of the journaled pricing mutations: the before
// side under concurrency, the mutation/journal all-or-nothing rule, what
// the snapshots say about NULL, zero and non-finite stored prices, and the
// class and provenance of admin-entered and admin-edited rows. DB-gated
// like TestStore_PricingCRUD_Integration (skipped in -short mode).

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/pricing"
)

type pricingJournalFixture struct {
	t      *testing.T
	pool   *pgxpool.Pool
	store  *Store
	ctx    context.Context
	model  string
	prefix string
}

func newPricingJournalFixture(t *testing.T, label string) *pricingJournalFixture {
	t.Helper()
	pool := openAdminTestPool(t)
	f := &pricingJournalFixture{
		t: t, pool: pool, store: New(pool, slog.Default(), nil),
		ctx: context.Background(), model: "qa-pricing-" + label,
		prefix: fmt.Sprintf("qa-pricing-%s-%d", label, time.Now().UnixNano()),
	}
	_, err := pool.Exec(f.ctx, "DELETE FROM models_pricing WHERE model = $1", f.model)
	require.NoError(t, err)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, "DELETE FROM models_pricing WHERE model = $1", f.model)
		_, _ = pool.Exec(bg, "DELETE FROM admin_audit_logs WHERE id LIKE $1", f.prefix+"%")
	})
	return f
}

func (f *pricingJournalFixture) audit(label, operator string) PricingAudit {
	return PricingAudit{
		ID: f.prefix + "-" + label, AdminID: "qa-root", AdminName: operator,
		IPAddress: "203.0.113.7", Reason: "quarterly correction", CreatedAt: time.Now().UTC(),
	}
}

// storedPrice reads the column as PostgreSQL prints it, independent of any
// Go decoding.
func (f *pricingJournalFixture) storedPrice(t *testing.T, id int64) (input, output string) {
	t.Helper()
	require.NoError(t, f.pool.QueryRow(f.ctx,
		`SELECT input_per_m::text, output_per_m::text FROM models_pricing WHERE id = $1`, id).Scan(&input, &output))
	return input, output
}

type journalRow struct {
	action, resource, details, adminID, adminName, ip, reason string
	before, after                                             string
	hashVersion                                               int
}

// journal reads the durable journal row by its id (independent SQL).
func (f *pricingJournalFixture) journal(t *testing.T, id string) journalRow {
	t.Helper()
	var r journalRow
	require.NoError(t, f.pool.QueryRow(f.ctx, `
		SELECT action, resource, details, admin_id, admin_name, ip_address, reason,
		       COALESCE(before_snapshot, ''), COALESCE(after_snapshot, ''), hash_version
		FROM admin_audit_logs WHERE id = $1`, id).
		Scan(&r.action, &r.resource, &r.details, &r.adminID, &r.adminName, &r.ip, &r.reason, &r.before, &r.after, &r.hashVersion))
	return r
}

func (f *pricingJournalFixture) seed(t *testing.T, input float64, source, sourceRef, updatedBy string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, f.pool.QueryRow(f.ctx, `
		INSERT INTO models_pricing (provider, model, input_per_m, output_per_m, cache_write_per_m, cache_read_per_m, source, source_ref, updated_by)
		VALUES ('qa', $1, $2, 10, 0.5, 0.25, $3, NULLIF($4, ''), NULLIF($5, ''))
		RETURNING id`, f.model, input, source, sourceRef, updatedBy).Scan(&id))
	return id
}

func TestStore_PricingJournaled_CreateProvenanceAndJournal_Integration(t *testing.T) {
	f := newPricingJournalFixture(t, "create")
	ev := f.audit("create", "qa-root@example.test")

	created, err := f.store.CreatePricingJournaled(f.ctx, CreatePricingParams{
		Provider: "qa", Model: f.model, InputPerM: 9999.999999, OutputPerM: 3,
		Source: "catalog", SourceRef: "forged#x", UpdatedBy: "spoof@example.test",
	}, ev)
	require.NoError(t, err)

	input, output := f.storedPrice(t, created.ID)
	assert.Equal(t, "9999.999999", input, "the column limit is stored exactly")
	assert.Equal(t, "3.000000", output)

	var source, sourceRef, updatedBy string
	require.NoError(t, f.pool.QueryRow(f.ctx,
		`SELECT source, source_ref, updated_by FROM models_pricing WHERE id = $1`, created.ID).
		Scan(&source, &sourceRef, &updatedBy))
	assert.Equal(t, PricingSourceManual, source, "a catalog claim is stored as operator-owned")
	assert.Equal(t, PricingOriginAdmin, sourceRef, "the origin reference is server-owned")
	assert.Equal(t, "qa-root@example.test", updatedBy, "the operator is server-derived")

	row := f.journal(t, ev.ID)
	assert.Equal(t, PricingActionCreate, row.action)
	assert.Equal(t, PricingResource, row.resource)
	assert.Equal(t, fmt.Sprintf("id=%d", created.ID), row.details, "details name the row by id only")
	assert.Equal(t, "qa-root", row.adminID)
	assert.Equal(t, "qa-root@example.test", row.adminName)
	assert.Equal(t, "203.0.113.7", row.ip)
	assert.Equal(t, "quarterly correction", row.reason)
	assert.Equal(t, "", row.before, "create has no before side")
	createdSnap := decodeJournalSnapshot(t, row.after)
	assert.Equal(t, strconv.FormatInt(created.ID, 10), createdSnap.ID, "the snapshot names the exact row id")
	assert.Equal(t, "qa", createdSnap.Provider)
	assert.Equal(t, f.model, createdSnap.Model, "the snapshot, not details, identifies the row")
	assert.InDelta(t, 9999.999999, createdSnap.InputPerM, 0)
	assert.Equal(t, PricingSourceManual, createdSnap.Source)
	assert.Equal(t, float64(0), createdSnap.CacheWritePerM, "an omitted create axis is stored as zero, not NULL")
	assert.Equal(t, 2, row.hashVersion, "a row with snapshots is hashed under the v2 payload")
}

type journaledOutcome struct {
	before float64
	err    error
}

// mutateBehindCorrection runs mutate against id while another transaction
// holds the row lock and then commits a correction from 2.5 to 3. The
// mutation must queue on the lock and journal 3 — the revision it actually
// replaced — not the 2.5 an earlier reader would have seen.
func (f *pricingJournalFixture) mutateBehindCorrection(t *testing.T, id int64, mutate func(ev PricingAudit) (float64, error)) string {
	t.Helper()
	holder, err := f.pool.Begin(f.ctx)
	require.NoError(t, err)
	defer func() { _ = holder.Rollback(context.Background()) }()
	var locked float64
	require.NoError(t, holder.QueryRow(f.ctx,
		`SELECT input_per_m FROM models_pricing WHERE id = $1 FOR UPDATE`, id).Scan(&locked))
	require.InDelta(t, 2.5, locked, 0, "the holder still sees the pre-correction price")

	ev := f.audit("behind-correction", "qa-second@example.test")
	done := make(chan journaledOutcome, 1)
	go func() {
		before, err := mutate(ev)
		done <- journaledOutcome{before, err}
	}()
	f.requireQueuedOnRowLock(t, done)

	_, err = holder.Exec(f.ctx, `UPDATE models_pricing SET input_per_m = 3 WHERE id = $1`, id)
	require.NoError(t, err)
	require.NoError(t, holder.Commit(f.ctx))

	select {
	case out := <-done:
		require.NoError(t, out.err)
		assert.InDelta(t, 3.0, out.before, 0, "the before side is the correction that committed first")
	case <-time.After(15 * time.Second):
		t.Fatal("the journaled mutation never completed after the correction committed")
	}
	return ev.ID
}

// requireQueuedOnRowLock proves the background mutation is blocked on the
// holder's row lock: a backend must be waiting on a lock, and the mutation
// must not have returned.
func (f *pricingJournalFixture) requireQueuedOnRowLock(t *testing.T, done <-chan journaledOutcome) {
	t.Helper()
	reached := false
	for deadline := time.Now().Add(5 * time.Second); !reached && time.Now().Before(deadline); {
		var waiting int64
		require.NoError(t, f.pool.QueryRow(f.ctx,
			`SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%models_pricing%'`).Scan(&waiting))
		if waiting > 0 {
			reached = true
			break
		}
		select {
		case out := <-done:
			t.Fatalf("the mutation returned while the row was still locked: before=%v err=%v", out.before, out.err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	require.True(t, reached, "the mutation never queued on the row lock within 5s")
}

func TestStore_PricingJournaled_UpdateSeesConcurrentCorrection_Integration(t *testing.T) {
	f := newPricingJournalFixture(t, "two-writers")
	id := f.seed(t, 2.5, PricingSourceManual, "", "first@example.test")

	auditID := f.mutateBehindCorrection(t, id, func(ev PricingAudit) (float64, error) {
		four := 4.0
		before, _, err := f.store.UpdatePricingJournaled(f.ctx,
			UpdatePricingParams{ID: id, InputPerM: &four}, ev)
		if err != nil {
			return 0, err
		}
		return before.InputPerM, nil
	})

	input, _ := f.storedPrice(t, id)
	assert.Equal(t, "4.000000", input, "the later writer's value is stored")
	row := f.journal(t, auditID)
	assert.Equal(t, PricingActionUpdate, row.action)
	assert.Equal(t, float64(3), decodeJournalSnapshot(t, row.before).InputPerM, "journal: before is the committed correction")
	assert.Equal(t, float64(4), decodeJournalSnapshot(t, row.after).InputPerM)
	assert.Equal(t, "qa-second@example.test", row.adminName)
}

func TestStore_PricingJournaled_DeleteSeesConcurrentCorrection_Integration(t *testing.T) {
	f := newPricingJournalFixture(t, "delete-racing")
	id := f.seed(t, 2.5, PricingSourceManual, "", "first@example.test")

	auditID := f.mutateBehindCorrection(t, id, func(ev PricingAudit) (float64, error) {
		removed, err := f.store.DeletePricingJournaled(f.ctx, id, ev)
		if err != nil {
			return 0, err
		}
		return removed.InputPerM, nil
	})

	var count int64
	require.NoError(t, f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM models_pricing WHERE id = $1`, id).Scan(&count))
	assert.Zero(t, count, "the row is gone")
	row := f.journal(t, auditID)
	assert.Equal(t, PricingActionDelete, row.action)
	assert.Equal(t, float64(3), decodeJournalSnapshot(t, row.before).InputPerM, "journal: the delete records the value it actually deleted")
	assert.Equal(t, "", row.after)
}

// A journal row that cannot be written refuses the change: a colliding
// journal id makes the in-transaction append fail, and the price stays.
func TestStore_PricingJournaled_JournalFailureRefusesChange_Integration(t *testing.T) {
	f := newPricingJournalFixture(t, "journal-failure")
	id := f.seed(t, 2.5, PricingSourceManual, "", "first@example.test")

	ev := f.audit("collision", "qa-root@example.test")
	require.NoError(t, f.store.InsertAuditLogEntry(f.ctx, AuditLogEntryRecord{
		ID: ev.ID, Action: f.prefix + ".collision", Resource: "journal", AdminID: "qa-root",
	}), "a durable journal row now occupies the id the mutation will use")

	three := 3.0
	_, _, err := f.store.UpdatePricingJournaled(f.ctx, UpdatePricingParams{ID: id, InputPerM: &three}, ev)
	require.Error(t, err, "a journal that cannot take the row refuses the change")
	assert.Contains(t, err.Error(), "journal "+PricingActionUpdate)

	input, _ := f.storedPrice(t, id)
	assert.Equal(t, "2.500000", input, "the refused change left the price untouched")
	var updates int64
	require.NoError(t, f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM admin_audit_logs WHERE action = $1 AND details = $2`,
		PricingActionUpdate, fmt.Sprintf("id=%d", id)).Scan(&updates))
	assert.Zero(t, updates, "no update was journalled")

	// The same edit with a free journal id commits and is journalled once.
	retry := f.audit("retry", "qa-root@example.test")
	before, after, err := f.store.UpdatePricingJournaled(f.ctx, UpdatePricingParams{ID: id, InputPerM: &three}, retry)
	require.NoError(t, err)
	assert.InDelta(t, 2.5, before.InputPerM, 0)
	assert.InDelta(t, 3.0, after.InputPerM, 0)
	input, _ = f.storedPrice(t, id)
	assert.Equal(t, "3.000000", input)
	row := f.journal(t, retry.ID)
	assert.Equal(t, float64(2.5), decodeJournalSnapshot(t, row.before).InputPerM)
	assert.Equal(t, float64(3), decodeJournalSnapshot(t, row.after).InputPerM)
	assert.Equal(t, fmt.Sprintf("id=%d", id), row.details)
}

// An operator edit turns an imported row into an operator override, and
// a catalog promotion that plans after the edit skips the row, whichever
// provenance the caller passed.
func TestStore_PricingJournaled_EditOfImportedRow_Integration(t *testing.T) {
	f := newPricingJournalFixture(t, "edit-imported")
	id := f.seed(t, 2.5, PricingSourceCatalog, "litellm#openai/gpt-4o", "pricing-sync")

	three := 3.0
	before, after, err := f.store.UpdatePricingJournaled(f.ctx, UpdatePricingParams{
		ID: id, InputPerM: &three,
		Source: ptrStr(PricingSourceCatalog), SourceRef: ptrStr("forged#x"), UpdatedBy: ptrStr("spoof@example.test"),
	}, f.audit("edit", "qa-root@example.test"))
	require.NoError(t, err)
	assert.Equal(t, PricingSourceCatalog, before.Source, "before keeps the replaced provenance")
	assert.Equal(t, PricingSourceManual, after.Source)

	var source, sourceRef, updatedBy string
	require.NoError(t, f.pool.QueryRow(f.ctx,
		`SELECT source, source_ref, updated_by FROM models_pricing WHERE id = $1`, id).
		Scan(&source, &sourceRef, &updatedBy))
	assert.Equal(t, PricingSourceManual, source, "a manual correction is an operator override, not catalog data")
	assert.Equal(t, PricingOriginAdmin, sourceRef, "the client-supplied reference was not written")
	assert.Equal(t, "qa-root@example.test", updatedBy, "the client-supplied operator was not written")

	// Promotion reads `source` to decide eligibility: the corrected row is now skipped.
	catalog := pricing.PriceFile{Source: "qa", Models: []pricing.PriceFileModel{{Provider: "qa", Model: f.model, Input: 9, Output: 9}}}
	active := map[string]*pricing.Day0ActiveRow{"qa\x00" + f.model: {ID: id, Source: source, InputPerM: 3, OutputPerM: 10}}
	report := pricing.PlanCatalogPromotion(catalog, active)
	require.Len(t, report.Ops, 1)
	assert.Equal(t, pricing.Day0ActionSkip, report.Ops[0].Action)
	assert.Equal(t, "manual override (source=manual)", report.Ops[0].Reason)

	row := f.journal(t, f.prefix+"-edit")
	assert.Equal(t, PricingSourceCatalog, decodeJournalSnapshot(t, row.before).Source, "the journal keeps the lineage of the replaced row")
	assert.Equal(t, PricingSourceManual, decodeJournalSnapshot(t, row.after).Source)
}

func TestStore_PricingJournaled_EditKeepsLocalGPUClass_Integration(t *testing.T) {
	f := newPricingJournalFixture(t, "edit-local-gpu")
	id := f.seed(t, 0, PricingSourceLocalGPU, "", "")

	five := 5.0
	_, after, err := f.store.UpdatePricingJournaled(f.ctx, UpdatePricingParams{ID: id, InputPerM: &five}, f.audit("edit", "qa-root@example.test"))
	require.NoError(t, err)
	assert.Equal(t, PricingSourceLocalGPU, after.Source)
	assert.Equal(t, PricingOriginAdmin, after.SourceRef)
}

// cache_write_per_m and cache_read_per_m are nullable: a row with NULL
// cache rates must stay readable, editable and deletable.
func TestStore_PricingJournaled_NullCacheRates_Integration(t *testing.T) {
	f := newPricingJournalFixture(t, "null-cache")
	var id int64
	require.NoError(t, f.pool.QueryRow(f.ctx, `
		INSERT INTO models_pricing (provider, model, input_per_m, output_per_m, cache_write_per_m, cache_read_per_m)
		VALUES ('qa', $1, 1.5, 3, NULL, NULL) RETURNING id`, f.model).Scan(&id))
	var nulls int
	require.NoError(t, f.pool.QueryRow(f.ctx,
		`SELECT count(*) FROM models_pricing WHERE id = $1 AND cache_write_per_m IS NULL AND cache_read_per_m IS NULL`, id).Scan(&nulls))
	require.Equal(t, 1, nulls, "the fixture row really stores NULL cache rates")

	got, err := f.store.GetPricing(f.ctx, id)
	require.NoError(t, err, "a NULL cache rate must not break the by-ID read")
	assert.Zero(t, got.CacheWritePerM, "NULL reads as no cache price")
	assert.Zero(t, got.CacheReadPerM)
	listed, err := f.store.ListPricing(f.ctx, ListPricingOptions{Provider: "qa", Model: f.model})
	require.NoError(t, err)
	require.Len(t, listed, 1)

	two := 2.0
	before, after, err := f.store.UpdatePricingJournaled(f.ctx, UpdatePricingParams{ID: id, InputPerM: &two}, f.audit("repair", "qa-root@example.test"))
	require.NoError(t, err, "a NULL cache rate must not block the update")
	assert.InDelta(t, 1.5, before.InputPerM, 0)
	assert.InDelta(t, 2.0, after.InputPerM, 0)

	removed, err := f.store.DeletePricingJournaled(f.ctx, id, f.audit("delete", "qa-root@example.test"))
	require.NoError(t, err, "a NULL cache rate must not block the delete")
	assert.Equal(t, id, removed.ID)
	assert.False(t, removed.cacheWriteStored, "the removed row had no cache write price")
	removedSnap := decodeJournalSnapshot(t, f.journal(t, f.prefix+"-delete").before)
	assert.Equal(t, float64(2), removedSnap.InputPerM, "the NULL cache rates did not block the before snapshot")
	assert.Nil(t, removedSnap.CacheWritePerM, "the removed row's unset cache axes are journalled as null")
	assert.Nil(t, removedSnap.CacheReadPerM)
}

// An unset cache axis and an explicit zero are different stored facts: the
// edit NULL → 0 reaches the column as the number zero and the journal reads
// null → 0.
func TestStore_PricingJournaled_NullToZeroCacheRate_Integration(t *testing.T) {
	f := newPricingJournalFixture(t, "null-to-zero")
	var id int64
	require.NoError(t, f.pool.QueryRow(f.ctx, `
		INSERT INTO models_pricing (provider, model, input_per_m, output_per_m, cache_write_per_m, cache_read_per_m)
		VALUES ('qa', $1, 1.5, 3, NULL, NULL) RETURNING id`, f.model).Scan(&id))

	zero := 0.0
	ev := f.audit("set-zero", "qa-root@example.test")
	_, after, err := f.store.UpdatePricingJournaled(f.ctx, UpdatePricingParams{ID: id, CacheWritePerM: &zero}, ev)
	require.NoError(t, err)
	assert.True(t, after.cacheWriteStored)
	assert.False(t, after.cacheReadStored)

	var storedWrite string
	var readIsNull bool
	require.NoError(t, f.pool.QueryRow(f.ctx,
		`SELECT cache_write_per_m::text, cache_read_per_m IS NULL FROM models_pricing WHERE id = $1`, id).
		Scan(&storedWrite, &readIsNull))
	assert.Equal(t, "0.000000", storedWrite, "the column holds an explicit zero")
	assert.True(t, readIsNull, "the untouched axis is still NULL")

	row := f.journal(t, ev.ID)
	assert.Equal(t, PricingActionUpdate, row.action)
	beforeSnap, afterSnap := decodeJournalSnapshot(t, row.before), decodeJournalSnapshot(t, row.after)
	assert.Nil(t, beforeSnap.CacheWritePerM)
	assert.Equal(t, float64(0), afterSnap.CacheWritePerM)
	assert.Nil(t, afterSnap.CacheReadPerM, "the untouched axis stays unset")
}

// numeric(10,6) accepts NaN: such a row is schema-valid, stays repairable
// and deletable, and the journal names the value it replaced.
func TestStore_PricingJournaled_NonFiniteStoredPrice_Integration(t *testing.T) {
	f := newPricingJournalFixture(t, "nan-price")
	var id int64
	require.NoError(t, f.pool.QueryRow(f.ctx, `
		INSERT INTO models_pricing (provider, model, input_per_m, output_per_m)
		VALUES ('qa', $1, 'NaN', 10) RETURNING id`, f.model).Scan(&id))
	var isNaN bool
	require.NoError(t, f.pool.QueryRow(f.ctx,
		`SELECT input_per_m = 'NaN' FROM models_pricing WHERE id = $1`, id).Scan(&isNaN))
	require.True(t, isNaN, "the fixture row really stores NaN")

	three := 3.0
	repair := f.audit("repair", "qa-root@example.test")
	_, after, err := f.store.UpdatePricingJournaled(f.ctx, UpdatePricingParams{ID: id, InputPerM: &three}, repair)
	require.NoError(t, err, "a NaN price must not block its repair")
	assert.InDelta(t, 3, after.InputPerM, 0)
	input, _ := f.storedPrice(t, id)
	assert.Equal(t, "3.000000", input)
	row := f.journal(t, repair.ID)
	assert.Equal(t, "NaN", decodeJournalSnapshot(t, row.before).InputPerM)
	assert.Equal(t, float64(3), decodeJournalSnapshot(t, row.after).InputPerM)

	remove := f.audit("remove", "qa-root@example.test")
	_, err = f.store.DeletePricingJournaled(f.ctx, id, remove)
	require.NoError(t, err, "a journaled delete still works after the repair")
	var count int64
	require.NoError(t, f.pool.QueryRow(f.ctx, `SELECT count(*) FROM models_pricing WHERE id = $1`, id).Scan(&count))
	assert.Zero(t, count)

	// A row that still holds NaN is deletable on its own, and the journal
	// names the value it removed.
	stale := f.seed(t, math.NaN(), PricingSourceManual, "", "")
	var stillNaN bool
	require.NoError(t, f.pool.QueryRow(f.ctx, `SELECT input_per_m = 'NaN' FROM models_pricing WHERE id = $1`, stale).Scan(&stillNaN))
	require.True(t, stillNaN, "the second row really stores NaN")
	removeStale := f.audit("remove-nan", "qa-root@example.test")
	removed, err := f.store.DeletePricingJournaled(f.ctx, stale, removeStale)
	require.NoError(t, err, "a row that still holds NaN can be deleted")
	assert.True(t, math.IsNaN(removed.InputPerM))
	staleRow := f.journal(t, removeStale.ID)
	assert.Equal(t, PricingActionDelete, staleRow.action)
	assert.Equal(t, "NaN", decodeJournalSnapshot(t, staleRow.before).InputPerM, "the snapshot names the removed NaN")
	assert.Equal(t, "", staleRow.after)
}

// A timestamptz outside the JSON calendar (a five-digit year, an open end)
// is schema-valid. It never blocks the delete; an edit that leaves it in
// place is refused before commit with nothing written; replacing it is a
// repair whose before side keeps the stored instant.
func TestStore_PricingJournaled_StoredTimeOutsideJSON_Integration(t *testing.T) {
	f := newPricingJournalFixture(t, "wide-time")
	for label, tc := range map[string]struct{ stored, want string }{
		"five-digit-year": {"10000-01-01", "10000-01-01T00:00:00Z"},
		"open-end":        {"infinity", "infinity"},
	} {
		t.Run(label, func(t *testing.T) {
			id := f.seed(t, 2.5, PricingSourceManual, "", "")
			_, err := f.pool.Exec(f.ctx, `UPDATE models_pricing SET effective_to = $2::timestamptz WHERE id = $1`, id, tc.stored)
			require.NoError(t, err)

			four := 4.0
			refused := f.audit("refused-"+label, "qa-root@example.test")
			_, _, err = f.store.UpdatePricingJournaled(f.ctx, UpdatePricingParams{ID: id, InputPerM: &four}, refused)
			require.ErrorIs(t, err, ErrPricingUnrepresentable, "an edit leaving the stored instant in place is refused")
			input, _ := f.storedPrice(t, id)
			assert.Equal(t, "2.500000", input, "the refused edit changed nothing")
			var refusedRows int64
			require.NoError(t, f.pool.QueryRow(f.ctx,
				`SELECT count(*) FROM admin_audit_logs WHERE id = $1`, refused.ID).Scan(&refusedRows))
			assert.Zero(t, refusedRows, "the refused edit is not journalled")

			until := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
			repair := f.audit("repair-"+label, "qa-root@example.test")
			_, after, err := f.store.UpdatePricingJournaled(f.ctx, UpdatePricingParams{ID: id, EffectiveTo: &until}, repair)
			require.NoError(t, err, "replacing the stored instant repairs the row")
			require.NotNil(t, after.EffectiveTo)
			assert.True(t, after.EffectiveTo.Equal(until))
			assert.Equal(t, tc.want, snapshotText(t, f.journal(t, repair.ID).before, "effective_to"),
				"the journal keeps the instant that was replaced")

			_, err = f.pool.Exec(f.ctx, `UPDATE models_pricing SET effective_to = $2::timestamptz WHERE id = $1`, id, tc.stored)
			require.NoError(t, err)
			remove := f.audit("remove-"+label, "qa-root@example.test")
			_, err = f.store.DeletePricingJournaled(f.ctx, id, remove)
			require.NoError(t, err, "a stored instant outside the JSON calendar never blocks the delete")
			removed := f.journal(t, remove.ID)
			assert.Equal(t, PricingActionDelete, removed.action)
			assert.Equal(t, tc.want, snapshotText(t, removed.before, "effective_to"))
		})
	}
}

// A requested operator-owned class is applied and journalled, even when it
// is the only field of the edit.
func TestStore_PricingJournaled_ClassEdit_Integration(t *testing.T) {
	f := newPricingJournalFixture(t, "class-edit")
	id := f.seed(t, 2.5, PricingSourceManual, "", "")

	ev := f.audit("to-local-gpu", "qa-root@example.test")
	_, after, err := f.store.UpdatePricingJournaled(f.ctx, UpdatePricingParams{ID: id, Source: ptrStr(PricingSourceLocalGPU)}, ev)
	require.NoError(t, err)
	assert.Equal(t, PricingSourceLocalGPU, after.Source)
	var source, sourceRef string
	require.NoError(t, f.pool.QueryRow(f.ctx,
		`SELECT source, source_ref FROM models_pricing WHERE id = $1`, id).Scan(&source, &sourceRef))
	assert.Equal(t, PricingSourceLocalGPU, source)
	assert.Equal(t, PricingOriginAdmin, sourceRef)
	row := f.journal(t, ev.ID)
	assert.Equal(t, PricingActionUpdate, row.action)
	assert.Equal(t, PricingSourceManual, decodeJournalSnapshot(t, row.before).Source)
	assert.Equal(t, PricingSourceLocalGPU, decodeJournalSnapshot(t, row.after).Source)
}
