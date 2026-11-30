package adminstore

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	pgconn "github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// journalStmt is one statement issued on a journaled transaction.
type journalStmt struct {
	sql  string
	args []any
}

// journalTx records every statement of one journaled transaction so a test
// can assert the order in which the row lock, the mutation and the journal
// append ran, and how the transaction ended.
type journalTx struct {
	rows       func(sql string) pgx.Row
	stmts      []journalStmt
	execErr    func(sql string) error
	commitErr  error
	committed  bool
	rolledBack bool
}

func (t *journalTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	t.stmts = append(t.stmts, journalStmt{sql, args})
	if strings.Contains(sql, "FROM admin_audit_logs") {
		return &mockPGXRow{data: [][]interface{}{{"prev"}}} // the journal head
	}
	return t.rows(sql)
}

func (t *journalTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.stmts = append(t.stmts, journalStmt{sql, args})
	if t.execErr != nil {
		if err := t.execErr(sql); err != nil {
			return pgconn.NewCommandTag(""), err
		}
	}
	return pgconn.NewCommandTag("OK"), nil
}

func (t *journalTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, pgx.ErrNoRows
}

func (t *journalTx) Commit(context.Context) error {
	if t.commitErr != nil {
		return t.commitErr
	}
	t.committed = true
	return nil
}

// Rollback mirrors pgx: after a commit it is a closed no-op.
func (t *journalTx) Rollback(context.Context) error {
	t.rolledBack = !t.committed
	return nil
}

// journalFixture is a store whose only transaction is the recorded one;
// rows answers each pricing row statement.
type journalFixture struct {
	store *Store
	tx    *journalTx
}

func newJournalFixture(rows func(sql string) pgx.Row) *journalFixture {
	f := &journalFixture{tx: &journalTx{rows: rows}}
	db := &mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return f.tx, nil }}
	f.store = newForTest(db, newTestLogger(), nil)
	return f
}

// statementKind names a journaled statement for sequence assertions.
func statementKind(sql string) string {
	for _, kind := range []string{
		"FOR UPDATE", "UPDATE models_pricing", "INSERT INTO models_pricing", "DELETE FROM models_pricing",
		"pg_advisory_xact_lock", "FROM admin_audit_logs", "INSERT INTO admin_audit_logs",
	} {
		if strings.Contains(sql, kind) {
			return kind
		}
	}
	return "other"
}

// sequence lists the recorded statements by kind, in order.
func (f *journalFixture) sequence() []string {
	out := make([]string, 0, len(f.tx.stmts))
	for _, s := range f.tx.stmts {
		out = append(out, statementKind(s.sql))
	}
	return out
}

// statement returns the recorded statement containing fragment.
func (f *journalFixture) statement(t *testing.T, fragment string) journalStmt {
	t.Helper()
	for _, s := range f.tx.stmts {
		if strings.Contains(s.sql, fragment) {
			return s
		}
	}
	t.Fatalf("no recorded statement contains %q; recorded: %v", fragment, f.sequence())
	return journalStmt{}
}

var auditStamp = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

func pricingAuditEvent() PricingAudit {
	return PricingAudit{
		ID: "audit-1", AdminID: "root-1", AdminName: "root@example.com",
		IPAddress: "203.0.113.7", Reason: "price correction", CreatedAt: auditStamp,
	}
}

// importedRow is a catalog row (2.5 in, 10 out) an operator corrects.
func importedRow() []any {
	row := pricingRowValues()
	row[7], row[8], row[9] = PricingSourceCatalog, "litellm#openai/gpt-4o", "pricing-sync"
	return row
}

// correctedRow is importedRow after a manual edit stamped its provenance.
func correctedRow() []any {
	row := importedRow()
	row[3] = 3.0
	row[7], row[8], row[9] = PricingSourceManual, PricingOriginAdmin, "root@example.com"
	return row
}

var journalAppendSequence = []string{
	"pg_advisory_xact_lock", "FROM admin_audit_logs", "INSERT INTO admin_audit_logs",
}

func TestUpdatePricingJournaled_LocksRowThenJournalsInSameTx(t *testing.T) {
	f := newJournalFixture(func(sql string) pgx.Row {
		if strings.Contains(sql, "FOR UPDATE") {
			return pgPricingRow{values: importedRow()}
		}
		return pgPricingRow{values: correctedRow()}
	})

	before, after, err := f.store.UpdatePricingJournaled(context.Background(),
		UpdatePricingParams{ID: 7, InputPerM: ptr64(3)}, pricingAuditEvent())

	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, after)
	assert.InDelta(t, 2.5, before.InputPerM, 0, "before is the locked revision")
	assert.Equal(t, PricingSourceCatalog, before.Source)
	assert.InDelta(t, 3.0, after.InputPerM, 0)

	assert.Equal(t, append([]string{"FOR UPDATE", "UPDATE models_pricing"}, journalAppendSequence...), f.sequence(),
		"lock, mutation and journal append share one transaction")
	assert.Contains(t, f.statement(t, "FOR UPDATE").sql, "FROM models_pricing WHERE id = $1 FOR UPDATE")
	assert.Equal(t, []any{int64(7)}, f.statement(t, "FOR UPDATE").args)
	assert.True(t, f.tx.committed, "the transaction commits once the journal row is in")

	update := f.statement(t, "UPDATE models_pricing SET")
	assert.Equal(t, []any{3.0, PricingSourceManual, PricingOriginAdmin, "root@example.com", int64(7)}, update.args,
		"the edit is stamped operator-owned: class, origin reference, operator, then the id")
	assert.Contains(t, update.sql, "source = $2, source_ref = $3, updated_by = $4 WHERE id = $5")

	audit := f.statement(t, "INSERT INTO admin_audit_logs").args
	require.Len(t, audit, 14)
	assert.Equal(t, "audit-1", audit[0])
	assert.Equal(t, PricingActionUpdate, audit[1])
	assert.Equal(t, PricingResource, audit[2])
	assert.Equal(t, "id=7", audit[3], "details name the row by id; its text lives in the scrubbed snapshots")
	assert.Contains(t, audit[10].(string)+audit[11].(string), `"provider":"openai"`, "the snapshots identify the row")
	assert.Contains(t, audit[10].(string)+audit[11].(string), `"model":"gpt-4o"`)
	assert.Equal(t, "root-1", audit[4])
	assert.Equal(t, "root@example.com", audit[5])
	assert.Equal(t, "203.0.113.7", audit[6])
	assert.Contains(t, audit[10], `"input_per_m":2.5`, "before snapshot is the locked revision")
	assert.Contains(t, audit[10], `"source":"catalog"`, "before snapshot keeps the replaced provenance")
	assert.Contains(t, audit[11], `"input_per_m":3`, "after snapshot is the stored result")
	assert.Contains(t, audit[11], `"source":"manual"`)
	assert.Equal(t, "price correction", audit[12])
	assert.Equal(t, auditStamp, audit[13])
}

func TestUpdatePricingJournaled_KeepsLocalGPUClass(t *testing.T) {
	row := pricingRowValues()
	row[7] = PricingSourceLocalGPU
	f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: row} })

	_, _, err := f.store.UpdatePricingJournaled(context.Background(),
		UpdatePricingParams{ID: 7, InputPerM: ptr64(3)}, pricingAuditEvent())

	require.NoError(t, err)
	assert.Equal(t, PricingSourceLocalGPU, f.statement(t, "UPDATE models_pricing SET").args[1])
}

// A requested operator-owned class is part of the edit: the UPDATE carries
// it and the journal records the transition, even when nothing else changed.
func TestUpdatePricingJournaled_ClassEditIsJournaled(t *testing.T) {
	before, after := pricingRowValues(), pricingRowValues()
	after[7], after[8], after[9] = PricingSourceLocalGPU, PricingOriginAdmin, "root@example.com"
	f := newJournalFixture(func(sql string) pgx.Row {
		if strings.Contains(sql, "FOR UPDATE") {
			return pgPricingRow{values: before}
		}
		return pgPricingRow{values: after}
	})

	_, stored, err := f.store.UpdatePricingJournaled(context.Background(),
		UpdatePricingParams{ID: 7, Source: ptrStr(PricingSourceLocalGPU)}, pricingAuditEvent())

	require.NoError(t, err)
	assert.Equal(t, PricingSourceLocalGPU, stored.Source)
	assert.Equal(t, []any{PricingSourceLocalGPU, PricingOriginAdmin, "root@example.com", int64(7)},
		f.statement(t, "UPDATE models_pricing SET").args)
	audit := f.statement(t, "INSERT INTO admin_audit_logs").args
	assert.Contains(t, audit[10], `"source":"manual"`, "before: the class the edit replaced")
	assert.Contains(t, audit[11], `"source":"local_gpu"`, "after: the requested class")
}

// The journaled mutations are the store's write API: they enforce the rate
// bounds themselves, so a Go caller cannot store what the handlers refuse.
func TestCreatePricingJournaled_RefusesInvalidRateBeforeTransaction(t *testing.T) {
	f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: pricingRowValues()} })

	_, err := f.store.CreatePricingJournaled(context.Background(),
		CreatePricingParams{Provider: "openai", Model: "gpt-4o", CacheReadPerM: -1}, pricingAuditEvent())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "cache_read_per_m")
	assert.Empty(t, f.tx.stmts, "no statement may run")
	assert.False(t, f.tx.committed)
}

func TestUpdatePricingJournaled_RefusesInvalidRateBeforeTransaction(t *testing.T) {
	f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: pricingRowValues()} })

	_, _, err := f.store.UpdatePricingJournaled(context.Background(),
		UpdatePricingParams{ID: 7, InputPerM: ptr64(math.NaN())}, pricingAuditEvent())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "input_per_m")
	assert.Empty(t, f.tx.stmts, "no statement may run")
	assert.False(t, f.tx.committed)
}

// A provenance stamp is not an edit: an update without a client-editable
// field is refused before any transaction opens.
func TestUpdatePricingJournaled_NoEditableFieldIsRefusedBeforeTransaction(t *testing.T) {
	f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: pricingRowValues()} })

	_, _, err := f.store.UpdatePricingJournaled(context.Background(),
		UpdatePricingParams{ID: 7, UpdatedBy: ptrStr("root@example.com")}, pricingAuditEvent())

	require.ErrorIs(t, err, ErrNoPricingFields)
	assert.Empty(t, f.tx.stmts, "no statement may run")
	assert.False(t, f.tx.committed)
}

func TestUpdatePricingJournaled_MissingRowIsNotJournaled(t *testing.T) {
	f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{err: pgx.ErrNoRows} })

	_, _, err := f.store.UpdatePricingJournaled(context.Background(),
		UpdatePricingParams{ID: 7, InputPerM: ptr64(3)}, pricingAuditEvent())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "lock pricing 7")
	assert.Equal(t, []string{"FOR UPDATE"}, f.sequence(), "only the locked read ran")
	assert.True(t, f.tx.rolledBack)
	assert.False(t, f.tx.committed)
}

// A journal that cannot take the row refuses the change: the mutation was
// issued inside the transaction but never commits.
func TestUpdatePricingJournaled_JournalFailureRollsBackMutation(t *testing.T) {
	f := newJournalFixture(func(sql string) pgx.Row {
		if strings.Contains(sql, "FOR UPDATE") {
			return pgPricingRow{values: importedRow()}
		}
		return pgPricingRow{values: correctedRow()}
	})
	f.tx.execErr = journalUnavailable

	_, _, err := f.store.UpdatePricingJournaled(context.Background(),
		UpdatePricingParams{ID: 7, InputPerM: ptr64(3)}, pricingAuditEvent())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "journal pricing_update")
	assert.Contains(t, err.Error(), "journal unavailable")
	assert.Equal(t, append([]string{"FOR UPDATE", "UPDATE models_pricing"}, journalAppendSequence...), f.sequence(),
		"the mutation and the journal append were both issued before the failure")
	assert.True(t, f.tx.rolledBack, "the issued mutation is rolled back")
	assert.False(t, f.tx.committed)
}

func TestUpdatePricingJournaled_CommitFailureIsAnError(t *testing.T) {
	f := newJournalFixture(func(sql string) pgx.Row {
		if strings.Contains(sql, "FOR UPDATE") {
			return pgPricingRow{values: importedRow()}
		}
		return pgPricingRow{values: correctedRow()}
	})
	f.tx.commitErr = errors.New("connection lost")

	before, after, err := f.store.UpdatePricingJournaled(context.Background(),
		UpdatePricingParams{ID: 7, InputPerM: ptr64(3)}, pricingAuditEvent())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "commit pricing_update")
	assert.Nil(t, before)
	assert.Nil(t, after, "a change whose commit failed is not reported as applied")
}

// journalUnavailable fails exactly the journal append of a transaction.
func journalUnavailable(sql string) error {
	if strings.Contains(sql, "INSERT INTO admin_audit_logs") {
		return errors.New("journal unavailable")
	}
	return nil
}

func TestCreatePricingJournaled_InsertsRowAndJournalInSameTx(t *testing.T) {
	created := pricingRowValues()
	created[7], created[8], created[9] = PricingSourceManual, PricingOriginAdmin, "root@example.com"
	f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: created} })

	entry, err := f.store.CreatePricingJournaled(context.Background(), CreatePricingParams{
		Provider: "openai", Model: "gpt-4o", InputPerM: 2.5, OutputPerM: 10,
		Source: "catalog", SourceRef: "forged#x", UpdatedBy: "spoof@example.com",
	}, pricingAuditEvent())

	require.NoError(t, err)
	assert.Equal(t, int64(7), entry.ID)
	assert.Equal(t, append([]string{"INSERT INTO models_pricing"}, journalAppendSequence...), f.sequence(),
		"insert and journal append share one transaction")
	assert.True(t, f.tx.committed)

	insert := f.statement(t, "INSERT INTO models_pricing").args
	require.Len(t, insert, 9)
	assert.Equal(t, []any{"openai", "gpt-4o", 2.5, float64(10), float64(0), float64(0)}, insert[:6])
	assert.Equal(t, PricingSourceManual, insert[6], "a catalog claim is stored as the operator-owned class")
	assert.Equal(t, PricingOriginAdmin, insert[7], "the origin reference is server-owned")
	assert.Equal(t, "root@example.com", insert[8], "the operator is server-derived")

	audit := f.statement(t, "INSERT INTO admin_audit_logs").args
	assert.Equal(t, PricingActionCreate, audit[1])
	assert.Equal(t, PricingResource, audit[2])
	assert.Equal(t, "id=7", audit[3], "details name the row by id; its text lives in the scrubbed snapshots")
	assert.Contains(t, audit[10].(string)+audit[11].(string), `"provider":"openai"`, "the snapshots identify the row")
	assert.Contains(t, audit[10].(string)+audit[11].(string), `"model":"gpt-4o"`)
	assert.Equal(t, "root-1", audit[4])
	assert.Equal(t, "", audit[10], "create has no before side")
	assert.Contains(t, audit[11], `"input_per_m":2.5`)
	assert.Contains(t, audit[11], `"source":"manual"`)
	assert.Equal(t, "price correction", audit[12])
	assert.Equal(t, auditStamp, audit[13])
}

func TestCreatePricingJournaled_KeepsLocalGPUClass(t *testing.T) {
	f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: pricingRowValues()} })

	_, err := f.store.CreatePricingJournaled(context.Background(),
		CreatePricingParams{Provider: "acme", Model: "gpu-small", Source: PricingSourceLocalGPU}, pricingAuditEvent())

	require.NoError(t, err)
	assert.Equal(t, PricingSourceLocalGPU, f.statement(t, "INSERT INTO models_pricing").args[6])
}

func TestCreatePricingJournaled_JournalFailureRollsBackInsert(t *testing.T) {
	f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: pricingRowValues()} })
	f.tx.execErr = journalUnavailable

	entry, err := f.store.CreatePricingJournaled(context.Background(),
		CreatePricingParams{Provider: "openai", Model: "gpt-4o", InputPerM: 2.5}, pricingAuditEvent())

	require.Error(t, err)
	assert.Nil(t, entry)
	assert.Contains(t, err.Error(), "journal pricing_create")
	assert.True(t, f.tx.rolledBack, "the issued insert is rolled back")
	assert.False(t, f.tx.committed)
}

func TestCreatePricingJournaled_InsertFailureIsNotJournaled(t *testing.T) {
	f := newJournalFixture(func(string) pgx.Row {
		return pgPricingRow{err: errors.New("numeric field overflow")}
	})

	_, err := f.store.CreatePricingJournaled(context.Background(),
		CreatePricingParams{Provider: "openai", Model: "gpt-4o", InputPerM: 2.5}, pricingAuditEvent())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "create pricing")
	assert.Equal(t, []string{"INSERT INTO models_pricing"}, f.sequence(), "no journal statement ran")
	assert.False(t, f.tx.committed)
}

func TestDeletePricingJournaled_DeletesReturningAndJournalsInSameTx(t *testing.T) {
	f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: pricingRowValues()} })

	removed, err := f.store.DeletePricingJournaled(context.Background(), 7, pricingAuditEvent())

	require.NoError(t, err)
	require.NotNil(t, removed)
	assert.Equal(t, int64(7), removed.ID)
	assert.InDelta(t, 2.5, removed.InputPerM, 0, "the removed revision comes back from the DELETE")
	del := f.statement(t, "DELETE FROM models_pricing")
	assert.Equal(t, []any{int64(7)}, del.args)
	assert.Contains(t, del.sql, "DELETE FROM models_pricing WHERE id = $1 RETURNING "+pricingReturningCols)
	assert.Equal(t, append([]string{"DELETE FROM models_pricing"}, journalAppendSequence...), f.sequence(),
		"delete and journal append share one transaction")
	assert.True(t, f.tx.committed)

	audit := f.statement(t, "INSERT INTO admin_audit_logs").args
	assert.Equal(t, PricingActionDelete, audit[1])
	assert.Equal(t, PricingResource, audit[2])
	assert.Equal(t, "id=7", audit[3], "details name the row by id; its text lives in the scrubbed snapshots")
	assert.Contains(t, audit[10].(string)+audit[11].(string), `"provider":"openai"`, "the snapshots identify the row")
	assert.Contains(t, audit[10].(string)+audit[11].(string), `"model":"gpt-4o"`)
	assert.Equal(t, "root-1", audit[4])
	assert.Contains(t, audit[10], `"input_per_m":2.5`, "before snapshot is the deleted revision")
	assert.Equal(t, "", audit[11], "delete has no after side")
	assert.Equal(t, "price correction", audit[12])
}

func TestDeletePricingJournaled_MissingRowIsNotJournaled(t *testing.T) {
	f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{err: pgx.ErrNoRows} })

	removed, err := f.store.DeletePricingJournaled(context.Background(), 7, pricingAuditEvent())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "pricing entry with id 7 not found")
	assert.Nil(t, removed)
	assert.Equal(t, []string{"DELETE FROM models_pricing"}, f.sequence(), "no journal statement ran")
	assert.False(t, f.tx.committed)
}

func TestDeletePricingJournaled_JournalFailureRollsBackDelete(t *testing.T) {
	f := newJournalFixture(func(string) pgx.Row { return pgPricingRow{values: pricingRowValues()} })
	f.tx.execErr = journalUnavailable

	removed, err := f.store.DeletePricingJournaled(context.Background(), 7, pricingAuditEvent())

	require.Error(t, err)
	assert.Nil(t, removed)
	assert.Contains(t, err.Error(), "journal pricing_delete")
	assert.True(t, f.tx.rolledBack, "the issued delete is rolled back")
	assert.False(t, f.tx.committed)
}
