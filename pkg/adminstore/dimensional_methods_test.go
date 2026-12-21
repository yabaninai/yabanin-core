package adminstore

// The calculation-method store paths run against the tx doubles: every
// statement an operation issues is recorded, and each row the database would
// return is a hand-written fake. Identities and digests are literals from
// sha256sum, not values this package computes. Scope predicates are checked
// as statement text, so a statement that drops one fails every path, and a
// statement fails when its argument count differs from its highest $n
// placeholder, as PostgreSQL refuses it.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

// methodDocumentV1 prices one USD fee into internal credits: fee * 3.
const methodDocumentV1 = `{"method_id":"usage.credits","version":1,"unit":"credit","inputs":[{"name":"fee","meter":"usage.cost","unit":"USD"}],"steps":[{"id":"credit","op":"multiply","of":["fee"],"by":"3","unit":"credit"}],"rounding":"exact","scale":8}`

const (
	methodOrg      = "11111111-1111-4111-8111-111111111111"
	methodTenant   = "tenant-frozen"
	methodV1Digest = "62bc77675e82d06b7c2bc69084d1a7e3432583d634c224617a68e8ae6a49258a"
	// methodOneBindingJSON is the stored spelling of one observation set:
	// bindings by input name, references by event and component identity.
	methodOneBindingJSON = `[{"input":"fee","refs":[{"event_id":"evt-frozen-1","component_id":"comp-r"}]}]`
	methodPairBinding    = `[{"input":"fee","refs":[{"event_id":"evt-frozen-1","component_id":"comp-r"},{"event_id":"evt-frozen-2","component_id":"comp-s"}]}]`
	// methodOneID and methodPairID are v1 applied to those observation sets:
	// the SHA-256 of the digest, a colon and the stored binding JSON.
	methodOneID  = "calc:37af21b9a345028b22f4e5efef11730074f741ad6f5a14198dcd28925d2388a9"
	methodPairID = "calc:34aa2762d553768cfe22cd4a05a7e70539efbc8fcb73af41521d5e548e072d77"
)

var methodV1Pin = dimensions.MethodPin{MethodID: "usage.credits", Version: 1, Digest: methodV1Digest}

// methodStand is the database posture of one store operation.
type methodStand struct {
	tx *policyTxDouble
	// document answers the method load; nil answers "not admitted".
	document []byte
	// observations are the stored rows an application reads, by identity.
	observations map[ObservationRef][]any
	// methodTaken makes the method INSERT skip as when the version is stored.
	methodTaken bool
	// resultTaken makes the result INSERT skip as when the identity is stored.
	resultTaken bool
	// stored answers the replay classification; sameBinding answers its binding comparison.
	stored      []any
	sameBinding bool
	// predecessor answers the correction lineage probe: the same-tenant
	// candidate count and the minimum event, meter and unit.
	predecessor []any
	// bindSkipped makes the write-once bind report that it touched no row.
	bindSkipped bool
	// queries are the statements read through QueryRow, in call order.
	queries []sqlCall
}

// scopeRefusal checks that sql carries the organization predicate first and,
// when tenantScoped, the tenant predicate second, with the frozen scope
// bound at exactly those positions. The predicates are compared as text on
// purpose: dropping one from a statement changes its text, not its args.
func scopeRefusal(sql string, args []any, tenantScoped bool) error {
	if !strings.Contains(sql, "org_id = $1") || args[0] != methodOrg {
		return fmt.Errorf("statement is not scoped to the organization: %s %v", sql, args)
	}
	if tenantScoped && (!strings.Contains(sql, "tenant_id = $2") || args[1] != methodTenant) {
		return fmt.Errorf("statement is not scoped to the tenant: %s %v", sql, args)
	}
	return nil
}

// oneUnless is the row count of a write that stores one row, or skips when
// its identity is already taken.
func oneUnless(skipped bool) int64 {
	if skipped {
		return 0
	}
	return 1
}

// bindPlaceholders matches every $n bind parameter of a statement.
var bindPlaceholders = regexp.MustCompile(`\$(\d+)`)

// bindArity is the number of arguments a statement binds: its highest $n
// placeholder.
func bindArity(sql string) int {
	highest := 0
	for _, m := range bindPlaceholders.FindAllStringSubmatch(sql, -1) {
		if n, _ := strconv.Atoi(m[1]); n > highest {
			highest = n
		}
	}
	return highest
}

// arityRefusal applies PostgreSQL's rule that a statement binds exactly as
// many arguments as its highest placeholder; the double answers with the
// refusal the database would give.
func arityRefusal(sql string, args []any) error {
	if n := bindArity(sql); n != len(args) {
		return fmt.Errorf("statement with %d bind parameters got %d arguments: %s", n, len(args), sql)
	}
	return nil
}

func (w *methodStand) exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if sql == dimensionaIsolationExec {
		return pgconn.NewCommandTag("SET 1"), nil
	}
	if err := arityRefusal(sql, args); err != nil {
		return pgconn.CommandTag{}, err
	}
	// The store reads only the affected row count of a write.
	n, err := w.written(sql, args)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	return pgconn.NewCommandTag(fmt.Sprintf("UPDATE %d", n)), nil
}

// written is the row count each write reports: a taken identity makes its
// INSERT skip and a skipped bind touches nothing.
func (w *methodStand) written(sql string, args []any) (int64, error) {
	switch sql {
	case dimensionalMethodInsertSQL:
		// An INSERT has no predicate: the organization is its first column.
		if !strings.HasPrefix(sql, "INSERT INTO dimensional_methods (org_id, method_id, version, document) VALUES ($1,") || args[0] != methodOrg {
			return 0, fmt.Errorf("the method insert does not scope the organization first: %s %v", sql, args)
		}
		return oneUnless(w.methodTaken), nil
	case dimensionalInsertSQL:
		return oneUnless(w.resultTaken), nil
	case dimensionalMethodBindSQL:
		if err := scopeRefusal(sql, args, true); err != nil {
			return 0, err
		}
		if !strings.HasSuffix(sql, "AND method_inputs IS NULL") {
			return 0, fmt.Errorf("the bind is not write-once: %s", sql)
		}
		return oneUnless(w.bindSkipped), nil
	case dimensionalLineageBindSQL:
		if err := scopeRefusal(sql, args, true); err != nil {
			return 0, err
		}
		return 1, nil
	}
	return 0, fmt.Errorf("unexpected exec: %s", sql)
}

func (w *methodStand) queryRow(_ context.Context, sql string, args ...any) pgx.Row {
	w.queries = append(w.queries, sqlCall{sql: sql, args: args})
	if err := arityRefusal(sql, args); err != nil {
		return &mockPGXRow{err: err}
	}
	switch sql {
	case dimensionalMethodLoadSQL:
		return w.loadMethod(sql, args)
	case dimensionalObservationSQL:
		return w.loadObservation(sql, args)
	case dimensionalMethodCompareSQL:
		return w.compareBinding(sql, args)
	case dimensionalIdentitySelectSQL:
		return &dimensionalRowFake{row: w.stored}
	case dimensionalLineageCandidateSQL:
		return &dimensionalRowFake{row: w.predecessor}
	case dimensionalLineageOtherTenantSQL:
		return &mockPGXRow{data: [][]any{{false}}}
	}
	return &mockPGXRow{err: fmt.Errorf("unexpected query: %s", sql)}
}

func (w *methodStand) loadMethod(sql string, args []any) pgx.Row {
	if err := scopeRefusal(sql, args, false); err != nil {
		return &mockPGXRow{err: err}
	}
	if w.document == nil {
		return &mockPGXRow{err: pgx.ErrNoRows}
	}
	return &methodDocumentRow{raw: w.document}
}

// loadObservation answers the scoped read; the fifth argument is the source
// kind the statement must exclude.
func (w *methodStand) loadObservation(sql string, args []any) pgx.Row {
	if err := scopeRefusal(sql, args, true); err != nil {
		return &mockPGXRow{err: err}
	}
	if !strings.HasSuffix(sql, "AND method_inputs IS NULL AND source_kind <> $5") || args[4] != methodSourceKind {
		return &mockPGXRow{err: fmt.Errorf("the observation load does not exclude method results: %s %v", sql, args)}
	}
	row, ok := w.observations[ObservationRef{args[2].(string), args[3].(string)}]
	if !ok {
		return &mockPGXRow{err: pgx.ErrNoRows}
	}
	return &dimensionalRowFake{row: row}
}

func (w *methodStand) compareBinding(sql string, args []any) pgx.Row {
	if err := scopeRefusal(sql, args, true); err != nil {
		return &mockPGXRow{err: err}
	}
	return &mockPGXRow{data: [][]any{{w.sameBinding}}}
}

func newMethodStore(t *testing.T, w *methodStand) *Store {
	t.Helper()
	w.tx = &policyTxDouble{execFn: w.exec, queryRowFn: w.queryRow}
	return newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return w.tx, nil
	}}, newTestLogger(), nil)
}

// TestMethodStand_RefusesAMismatchedArgumentCount: known-red control for the
// double's arity rule, shaped like a one-parameter DELETE sent two
// arguments. The extra and the missing argument fail on the write and the
// read path; the matching count reaches the stand's own answer.
func TestMethodStand_RefusesAMismatchedArgumentCount(t *testing.T) {
	w := &methodStand{}
	_, err := w.exec(context.Background(), `DELETE FROM dimensional_methods WHERE org_id = $1`, methodOrg, []byte(methodDocumentV2))
	require.ErrorContains(t, err, "statement with 1 bind parameters got 2 arguments")
	var document []byte
	err = w.queryRow(context.Background(), dimensionalMethodLoadSQL, methodOrg, "usage.credits").Scan(&document)
	require.ErrorContains(t, err, "statement with 3 bind parameters got 2 arguments")
	require.ErrorIs(t, w.queryRow(context.Background(), dimensionalMethodLoadSQL, methodOrg, "usage.credits", int32(1)).Scan(&document), pgx.ErrNoRows)
}

// methodDocumentRow hands the stored document bytes back to the loader.
type methodDocumentRow struct{ raw []byte }

func (r *methodDocumentRow) Scan(dest ...any) error {
	if len(dest) != 1 {
		return fmt.Errorf("document row scans one destination, got %d", len(dest))
	}
	*(dest[0].(*[]byte)) = r.raw
	return nil
}

// storedObservation is one exact USD observation as the store reads it, in
// the component column order, filed under its identity. Both of its instants
// are the frozen one.
func storedObservation(eventID, componentID, quantity string, lifecycle dimensions.Lifecycle) (ObservationRef, []any) {
	return storedObservationBetween(eventID, componentID, quantity, lifecycle, dimensionalFrozenInstant, dimensionalFrozenInstant)
}

// storedObservationBetween is storedObservation with its own event and
// effective instants.
func storedObservationBetween(eventID, componentID, quantity string, lifecycle dimensions.Lifecycle, event, effective time.Time) (ObservationRef, []any) {
	row := dimensionalFakeRow(&quantity, nil, nil, dimensions.PrecisionExact, lifecycle, "", nil, nil)
	row[1], row[2] = eventID, componentID
	// Cells 15 to 18 are the event second and fraction, then the effective pair.
	row[15], row[16] = strconv.FormatInt(event.Unix(), 10), dimensionalFractionNanos(event)
	row[17], row[18] = strconv.FormatInt(effective.Unix(), 10), dimensionalFractionNanos(effective)
	return ObservationRef{EventID: eventID, ComponentID: componentID}, row
}

// storedResultRow is the committed v1 result of one frozen observation, in
// the replay classification's column order.
func storedResultRow(quantity, lifecycle, corrects, correctsEvent string) []any {
	second := strconv.FormatInt(dimensionalFrozenInstant.Unix(), 10)
	nanos := dimensionalFractionNanos(dimensionalFrozenInstant)
	var predecessor any
	if correctsEvent != "" {
		predecessor = correctsEvent
	}
	return []any{
		methodTenant, methodOneID, methodOneID, "req-frozen-1", "",
		"usage.credits", "credit", quantity, nil, nil,
		methodSourceKind, methodOneID, "usage.credits", methodV1Digest, "1",
		second, nanos, second, nanos,
		"allocation", "",
		"exact", lifecycle, corrects, predecessor, nil,
	}
}

// methodExecs returns the recorded statements that begin with prefix.
func methodExecs(tx *policyTxDouble, prefix string) []policyExecRecord {
	var out []policyExecRecord
	for _, e := range tx.execs {
		if strings.HasPrefix(e.sql, prefix) {
			out = append(out, e)
		}
	}
	return out
}

func TestStore_RegisterDimensionalMethod_StoresTheExactBytes(t *testing.T) {
	w := &methodStand{document: []byte(methodDocumentV1)}
	store := newMethodStore(t, w)

	pin, err := store.RegisterDimensionalMethod(context.Background(), "{"+methodOrg+"}", []byte(methodDocumentV1))
	require.NoError(t, err)
	require.Equal(t, methodV1Pin, pin, "a braced organization id is the same identity")
	require.True(t, w.tx.committed)
	inserts := methodExecs(w.tx, "INSERT INTO dimensional_methods")
	require.Len(t, inserts, 1)
	require.Equal(t, []any{methodOrg, "usage.credits", int32(1), []byte(methodDocumentV1)}, inserts[0].args)
	require.Contains(t, inserts[0].sql, "ON CONFLICT (org_id, method_id, version) DO NOTHING")
}

func TestStore_RegisterDimensionalMethod_StoredVersionIsImmutable(t *testing.T) {
	for name, tc := range map[string]struct {
		document string
		refused  bool
	}{
		"the same bytes again": {methodDocumentV1, false},
		"other bytes":          {methodDocumentV1 + " ", true},
	} {
		w := &methodStand{document: []byte(methodDocumentV1), methodTaken: true}
		store := newMethodStore(t, w)
		pin, err := store.RegisterDimensionalMethod(context.Background(), methodOrg, []byte(tc.document))
		if tc.refused {
			require.ErrorContains(t, err, "is immutable", name)
			require.True(t, w.tx.rolledBack, name)
			continue
		}
		require.NoError(t, err, name)
		require.Equal(t, methodV1Pin, pin, name)
		require.True(t, w.tx.committed, name)
		// The stored version is re-read inside the organization that holds it.
		require.Len(t, w.queries, 1, name)
		require.Equal(t, []any{methodOrg, "usage.credits", int32(1)}, w.queries[0].args, name)
		require.Contains(t, w.queries[0].sql, "WHERE org_id = $1 AND method_id = $2 AND version = $3", name)
	}
}

func TestStore_RegisterDimensionalMethod_RefusesBeforeTheTransaction(t *testing.T) {
	begun := 0
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		begun++
		return nil, errors.New("the transaction must not begin")
	}}, newTestLogger(), nil)

	_, err := store.RegisterDimensionalMethod(context.Background(), methodOrg, []byte(`{"method_id":"usage.credits","version":1}`))
	require.Error(t, err, "an incomplete document")
	_, err = store.RegisterDimensionalMethod(context.Background(), "not-a-uuid", []byte(methodDocumentV1))
	require.Error(t, err, "an organization id that is not a UUID")
	require.Zero(t, begun)
}

func TestStore_ApplyDimensionalMethod_AppendsOneBoundResult(t *testing.T) {
	ref, row := storedObservation("evt-frozen-1", "comp-r", "0.02", dimensions.LifecycleProvisional)
	w := &methodStand{document: []byte(methodDocumentV1), observations: map[ObservationRef][]any{ref: row}}
	store := newMethodStore(t, w)

	got, err := store.ApplyDimensionalMethod(context.Background(), methodOrg, methodTenant, methodV1Pin,
		[]MethodBinding{{Input: "fee", Refs: []ObservationRef{ref}}}, "")
	require.NoError(t, err)
	require.True(t, w.tx.committed)
	require.False(t, w.tx.rolledBack)

	// 0.02 USD * 3 = 0.06 credits. The observation is provisional, so is the result.
	quantity, err := dimensions.ParseDecimal("0.06")
	require.NoError(t, err)
	require.Equal(t, dimensions.Component{
		ComponentID: methodOneID, EventID: methodOneID, RequestID: "req-frozen-1", TenantID: methodTenant,
		Meter: "usage.credits", Unit: "credit", Quantity: &quantity,
		SourceKind: "dimensional_method", SourceRef: methodOneID,
		Method: "usage.credits", Formula: methodV1Digest, FactorVersion: "1",
		EventTime: dimensionalFrozenInstant, EffectiveTime: dimensionalFrozenInstant,
		Boundary:  dimensions.BoundaryAllocation,
		Precision: dimensions.PrecisionExact,
		Lifecycle: dimensions.LifecycleProvisional,
	}, got)

	inserts := methodExecs(w.tx, "INSERT INTO dimensional_components")
	require.Len(t, inserts, 1)
	require.Equal(t, []any{methodOrg, methodTenant, methodOneID, methodOneID}, inserts[0].args[:4])
	require.Equal(t, []any{"usage.credits", "credit"}, inserts[0].args[6:8])
	require.Equal(t, "0.06", *inserts[0].args[8].(*string), "the exact decimal is stored as canonical text")
	require.Equal(t, []any{"dimensional_method", methodOneID, "usage.credits", methodV1Digest, "1"}, inserts[0].args[11:16])

	// The fresh row receives its observation set in the same transaction.
	binds := methodExecs(w.tx, "UPDATE dimensional_components SET method_inputs")
	require.Len(t, binds, 1)
	// The exact spelling matters: the result identity hashes it.
	require.True(t, bytes.Equal([]byte(methodOneBindingJSON), []byte(binds[0].args[4].(string))), "got %s", binds[0].args[4])
	require.Less(t, indexOfExec(w.tx, inserts[0]), indexOfExec(w.tx, binds[0]))
}

// TestStore_ApplyDimensionalMethod_ScopesEveryStatementToTheOrganizationAndTenant:
// the container-backed tests read as a login that bypasses RLS, so the
// explicit predicates are the only scope there is. Every statement names the
// canonical organization first and, where rows are tenant-scoped, the tenant
// second; the observation load also excludes the method source kind.
func TestStore_ApplyDimensionalMethod_ScopesEveryStatementToTheOrganizationAndTenant(t *testing.T) {
	ref, row := storedObservation("evt-frozen-1", "comp-r", "0.02", dimensions.LifecycleFinal)
	w := &methodStand{document: []byte(methodDocumentV1), observations: map[ObservationRef][]any{ref: row}}
	store := newMethodStore(t, w)

	_, err := store.ApplyDimensionalMethod(context.Background(), "{"+methodOrg+"}", methodTenant, methodV1Pin,
		[]MethodBinding{{Input: "fee", Refs: []ObservationRef{ref}}}, "")
	require.NoError(t, err)

	// In call order: the method version, then each observation by identity.
	require.Len(t, w.queries, 2)
	require.Equal(t, []any{methodOrg, "usage.credits", int32(1)}, w.queries[0].args)
	require.Equal(t, []any{methodOrg, methodTenant, "evt-frozen-1", "comp-r", "dimensional_method"}, w.queries[1].args)
	require.True(t, strings.HasSuffix(w.queries[1].sql, "AND method_inputs IS NULL AND source_kind <> $5"), "got %s", w.queries[1].sql)

	binds := methodExecs(w.tx, "UPDATE dimensional_components SET method_inputs")
	require.Len(t, binds, 1)
	require.Equal(t, []any{methodOrg, methodTenant, methodOneID, methodOneID, methodOneBindingJSON}, binds[0].args)
	require.True(t, strings.HasSuffix(binds[0].sql,
		"WHERE org_id = $1 AND tenant_id = $2 AND event_id = $3 AND component_id = $4 AND method_inputs IS NULL"), "got %s", binds[0].sql)
}

func TestStore_ApplyDimensionalMethod_IdentityIgnoresBindingOrder(t *testing.T) {
	a, rowA := storedObservation("evt-frozen-1", "comp-r", "0.02", dimensions.LifecycleFinal)
	b, rowB := storedObservation("evt-frozen-2", "comp-s", "0.03", dimensions.LifecycleFinal)
	rows := map[ObservationRef][]any{a: rowA, b: rowB}
	forward, reverse := []ObservationRef{a, b}, []ObservationRef{b, a}
	var ids []string
	for _, refs := range [][]ObservationRef{forward, reverse} {
		w := &methodStand{document: []byte(methodDocumentV1), observations: rows}
		store := newMethodStore(t, w)

		got, err := store.ApplyDimensionalMethod(context.Background(), methodOrg, methodTenant, methodV1Pin,
			[]MethodBinding{{Input: "fee", Refs: refs}}, "")
		require.NoError(t, err)
		// (0.02 + 0.03) USD * 3 = 0.15 credits; final observations make a final result.
		require.Equal(t, "0.15", got.Quantity.String())
		require.Equal(t, dimensions.LifecycleFinal, got.Lifecycle)
		ids = append(ids, got.ComponentID)

		binds := methodExecs(w.tx, "UPDATE dimensional_components SET method_inputs")
		require.Len(t, binds, 1)
		require.True(t, bytes.Equal([]byte(methodPairBinding), []byte(binds[0].args[4].(string))), "got %s", binds[0].args[4])
	}
	require.Equal(t, []string{methodPairID, methodPairID}, ids, "one observation set, one identity")
	require.Equal(t, []ObservationRef{b, a}, reverse, "the caller's order is left as given")
}

func TestStore_ApplyDimensionalMethod_ExactReplayWritesNothing(t *testing.T) {
	ref, row := storedObservation("evt-frozen-1", "comp-r", "0.02", dimensions.LifecycleProvisional)
	w := &methodStand{
		document: []byte(methodDocumentV1), observations: map[ObservationRef][]any{ref: row},
		resultTaken: true, stored: storedResultRow("0.06", "provisional", "", ""), sameBinding: true,
	}
	store := newMethodStore(t, w)

	got, err := store.ApplyDimensionalMethod(context.Background(), methodOrg, methodTenant, methodV1Pin,
		[]MethodBinding{{Input: "fee", Refs: []ObservationRef{ref}}}, "")
	require.NoError(t, err)
	require.True(t, w.tx.committed, "a replay is a successful no-op")
	require.Equal(t, methodOneID, got.ComponentID)
	require.Equal(t, "0.06", got.Quantity.String())
	require.Len(t, methodExecs(w.tx, "INSERT INTO dimensional_components"), 1, "the arbiter INSERT is issued")
	require.Empty(t, methodExecs(w.tx, "UPDATE"), "a replay writes nothing")

	// In call order: the method version, the observation, the stored winner, then its binding.
	require.Len(t, w.queries, 4)
	require.Equal(t, []any{methodOrg, methodTenant, methodOneID, methodOneID, methodOneBindingJSON}, w.queries[3].args)
	require.True(t, strings.HasSuffix(w.queries[3].sql, "WHERE org_id = $1 AND tenant_id = $2 AND event_id = $3 AND component_id = $4"), "got %s", w.queries[3].sql)
}

func TestStore_ApplyDimensionalMethod_OtherStoredPayloadIsAConflict(t *testing.T) {
	ref, row := storedObservation("evt-frozen-1", "comp-r", "0.02", dimensions.LifecycleProvisional)
	for name, tc := range map[string]struct {
		stored      []any
		sameBinding bool
		wantErr     string
	}{
		"another quantity":   {storedResultRow("0.05", "provisional", "", ""), true, ""},
		"another correction": {storedResultRow("0.06", "corrected", "calc:older", "evt-older"), true, ""},
		"another binding":    {storedResultRow("0.06", "provisional", "", ""), false, "another observation set"},
	} {
		w := &methodStand{
			document: []byte(methodDocumentV1), observations: map[ObservationRef][]any{ref: row},
			resultTaken: true, stored: tc.stored, sameBinding: tc.sameBinding,
		}
		store := newMethodStore(t, w)

		_, err := store.ApplyDimensionalMethod(context.Background(), methodOrg, methodTenant, methodV1Pin,
			[]MethodBinding{{Input: "fee", Refs: []ObservationRef{ref}}}, "")
		require.Error(t, err, name)
		require.True(t, w.tx.rolledBack, name)
		require.False(t, w.tx.committed, name)
		require.Empty(t, methodExecs(w.tx, "UPDATE"), name)
		var conflict *DimensionalReplayConflictError
		if tc.wantErr == "" {
			require.ErrorAs(t, err, &conflict, name)
			continue
		}
		require.ErrorContains(t, err, tc.wantErr, name)
	}
}

func TestStore_ApplyDimensionalMethod_CorrectionIsANewComponent(t *testing.T) {
	ref, row := storedObservation("evt-frozen-1", "comp-r", "0.02", dimensions.LifecycleFinal)
	// The predecessor resolves to one same-tenant row with the result's meter and unit.
	w := &methodStand{
		document: []byte(methodDocumentV1), observations: map[ObservationRef][]any{ref: row},
		predecessor: []any{int64(1), "evt-previous", "usage.credits", "credit"},
	}
	store := newMethodStore(t, w)

	got, err := store.ApplyDimensionalMethod(context.Background(), methodOrg, methodTenant, methodV1Pin,
		[]MethodBinding{{Input: "fee", Refs: []ObservationRef{ref}}}, "calc:previous")
	require.NoError(t, err)
	require.Equal(t, dimensions.LifecycleCorrected, got.Lifecycle)
	require.Equal(t, "calc:previous", got.CorrectsComponentID)
	require.Equal(t, []string{"usage.credits"}, got.CoverageMeters)
	insert := methodExecs(w.tx, "INSERT INTO dimensional_components")[0]
	require.Equal(t, []any{dimensions.LifecycleCorrected, "calc:previous", []string{"usage.credits"}}, insert.args[23:26])

	// The resolved predecessor event is bound on the new row, in the same transaction.
	binds := methodExecs(w.tx, "UPDATE dimensional_components\nSET corrects_event_id")
	require.Len(t, binds, 1)
	require.Equal(t, []any{methodOrg, methodTenant, methodOneID, methodOneID, "evt-previous"}, binds[0].args)
}

func TestStore_ApplyDimensionalMethod_CorrectionNeedsItsPredecessor(t *testing.T) {
	ref, row := storedObservation("evt-frozen-1", "comp-r", "0.02", dimensions.LifecycleFinal)
	// No stored component carries the referenced id in this tenant or any other.
	w := &methodStand{
		document: []byte(methodDocumentV1), observations: map[ObservationRef][]any{ref: row},
		predecessor: []any{int64(0), nil, nil, nil},
	}
	store := newMethodStore(t, w)

	_, err := store.ApplyDimensionalMethod(context.Background(), methodOrg, methodTenant, methodV1Pin,
		[]MethodBinding{{Input: "fee", Refs: []ObservationRef{ref}}}, "calc:nowhere")
	var target *DimensionalCorrectionTargetError
	require.ErrorAs(t, err, &target)
	require.Equal(t, CorrectionTargetMissing, target.Reason)
	require.True(t, w.tx.rolledBack, "the correction and its result roll back together")
	require.False(t, w.tx.committed)
}

// TestStore_ApplyDimensionalMethod_CorrectionOverAnAppliedSetIsAReplayConflict:
// the identity covers the method version and the observation set, not
// corrects. The same version over observations it already priced is the row
// that exists, whatever lifecycle the caller asks for; a correction binds
// another observation set or another version.
func TestStore_ApplyDimensionalMethod_CorrectionOverAnAppliedSetIsAReplayConflict(t *testing.T) {
	ref, row := storedObservation("evt-frozen-1", "comp-r", "0.02", dimensions.LifecycleFinal)
	w := &methodStand{
		document: []byte(methodDocumentV1), observations: map[ObservationRef][]any{ref: row},
		resultTaken: true, stored: storedResultRow("0.06", "final", "", ""), sameBinding: true,
		predecessor: []any{int64(1), "evt-previous", "usage.credits", "credit"},
	}
	store := newMethodStore(t, w)

	_, err := store.ApplyDimensionalMethod(context.Background(), methodOrg, methodTenant, methodV1Pin,
		[]MethodBinding{{Input: "fee", Refs: []ObservationRef{ref}}}, "calc:previous")
	var conflict *DimensionalReplayConflictError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "lifecycle", conflict.Field)
	require.True(t, w.tx.rolledBack)
	require.Empty(t, methodExecs(w.tx, "UPDATE"), "nothing is bound for a refused correction")
}

// TestStore_ApplyDimensionalMethod_BindMustTouchTheFreshRow: the write-once
// bind that reaches no row means the result is stored without the
// observation set that makes it verifiable, so the whole application rolls
// back.
func TestStore_ApplyDimensionalMethod_BindMustTouchTheFreshRow(t *testing.T) {
	ref, row := storedObservation("evt-frozen-1", "comp-r", "0.02", dimensions.LifecycleFinal)
	w := &methodStand{document: []byte(methodDocumentV1), observations: map[ObservationRef][]any{ref: row}, bindSkipped: true}
	store := newMethodStore(t, w)

	_, err := store.ApplyDimensionalMethod(context.Background(), methodOrg, methodTenant, methodV1Pin,
		[]MethodBinding{{Input: "fee", Refs: []ObservationRef{ref}}}, "")
	require.ErrorContains(t, err, fmt.Sprintf("bind method inputs of component %q: modified 0 rows", methodOneID))
	require.True(t, w.tx.rolledBack)
	require.False(t, w.tx.committed)
}

// TestStore_ApplyDimensionalMethod_ResultIsNotRegisteredAsAMeter: the
// registry's unit gate is for delivered observations. A result's meter is
// the method id and its unit is the one the immutable document declares, so
// the method registry is the result meter's registry; no application reads
// or writes dimensional_meters.
func TestStore_ApplyDimensionalMethod_ResultIsNotRegisteredAsAMeter(t *testing.T) {
	ref, row := storedObservation("evt-frozen-1", "comp-r", "0.02", dimensions.LifecycleFinal)
	w := &methodStand{document: []byte(methodDocumentV1), observations: map[ObservationRef][]any{ref: row}}
	store := newMethodStore(t, w)

	_, err := store.ApplyDimensionalMethod(context.Background(), methodOrg, methodTenant, methodV1Pin,
		[]MethodBinding{{Input: "fee", Refs: []ObservationRef{ref}}}, "")
	require.NoError(t, err)
	for _, stmt := range append(w.queries, execCalls(w.tx)...) {
		require.NotContains(t, stmt.sql, "dimensional_meters", "a result does not pass the meter registry")
	}
}

// execCalls are the recorded Execs as statements.
func execCalls(tx *policyTxDouble) []sqlCall {
	calls := make([]sqlCall, 0, len(tx.execs))
	for _, e := range tx.execs {
		calls = append(calls, sqlCall(e))
	}
	return calls
}

// TestStore_DeliveriesRefuseMethodProvenance: a delivery is an observation.
// The method source kind and the calc: identity are written only by applying
// a method, which computes its result from the registered document and the
// bound observation set; a delivered row carrying either would read as a
// result that was never computed, and could take a result's identity first.
// Every delivery path refuses such a row as a contract violation before any
// transaction opens.
func TestStore_DeliveriesRefuseMethodProvenance(t *testing.T) {
	observation := dimensionalFrozenComponents(t)[0]
	calcID := "calc:" + strings.Repeat("0", 64)
	for name, claim := range map[string]func(*dimensions.Component){
		"the method source kind": func(c *dimensions.Component) { c.SourceKind = "dimensional_method" },
		"a result event id":      func(c *dimensions.Component) { c.EventID = calcID },
		"a result component id":  func(c *dimensions.Component) { c.ComponentID = calcID },
	} {
		forged := observation
		claim(&forged)
		var invalid *dimensions.ValidationError
		require.ErrorAs(t, refuseMethodProvenance(forged), &invalid, name)
	}
	require.NoError(t, refuseMethodProvenance(observation), "a delivered observation claims neither")
	require.NoError(t, refuseMethodProvenance(dimensions.Component{EventID: "calculate:fee"}), "the prefix is exact")

	begun := 0
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		begun++
		return nil, errors.New("the transaction must not begin")
	}}, newTestLogger(), nil)
	forged := observation
	forged.SourceKind = "dimensional_method"
	var invalid *dimensions.ValidationError

	err := store.StoreDimensionalComponents(context.Background(), methodOrg, []dimensions.Component{observation, forged})
	require.ErrorContains(t, err, "component 1:", "the second row is named")
	require.ErrorAs(t, err, &invalid)

	_, err = store.IngestDimensionalObservations(context.Background(), methodOrg, []dimensions.Component{observation, forged})
	require.ErrorAs(t, err, &invalid)

	row := dimensionalCSVBatchRow("external-1")
	row.SourceKind = "dimensional_method"
	err = store.StoreDimensionalCSVBatch(context.Background(), methodOrg, row.TenantID, []DimensionalCSVRow{row})
	var batch *DimensionalCSVBatchError
	require.ErrorAs(t, err, &batch)
	require.Equal(t, "invalid_row", batch.Code)
	require.Equal(t, 1, batch.Row)
	require.ErrorAs(t, err, &invalid)
	require.Zero(t, begun, "no refused delivery opens a transaction")

	// The CSV writer keeps the rule even when called past the batch validation.
	err = insertCSVDimensionalComponent(context.Background(), &policyTxDouble{}, methodOrg,
		dimensionalCSVComponent(row), row.ExternalID)
	require.ErrorAs(t, err, &invalid)
}

func TestStore_ApplyDimensionalMethod_FailuresRollBack(t *testing.T) {
	ref, row := storedObservation("evt-frozen-1", "comp-r", "0.02", dimensions.LifecycleFinal)
	staged := dimensions.MethodPin{MethodID: "usage.credits", Version: 1, Digest: strings.Repeat("0", 64)}
	for name, tc := range map[string]struct {
		w       *methodStand
		pin     dimensions.MethodPin
		binding []MethodBinding
	}{
		"observation is missing": {&methodStand{document: []byte(methodDocumentV1)}, methodV1Pin, []MethodBinding{{Input: "fee", Refs: []ObservationRef{ref}}}},
		"method is not admitted": {&methodStand{observations: map[ObservationRef][]any{ref: row}}, methodV1Pin, []MethodBinding{{Input: "fee", Refs: []ObservationRef{ref}}}},
		"digest does not match":  {&methodStand{document: []byte(methodDocumentV1), observations: map[ObservationRef][]any{ref: row}}, staged, []MethodBinding{{Input: "fee", Refs: []ObservationRef{ref}}}},
		"input is not declared":  {&methodStand{document: []byte(methodDocumentV1), observations: map[ObservationRef][]any{ref: row}}, methodV1Pin, []MethodBinding{{Input: "tax", Refs: []ObservationRef{ref}}}},
	} {
		w, store := tc.w, newMethodStore(t, tc.w)
		_, err := store.ApplyDimensionalMethod(context.Background(), methodOrg, methodTenant, tc.pin, tc.binding, "")
		require.Error(t, err, name)
		require.True(t, w.tx.rolledBack, name)
		require.False(t, w.tx.committed, name)
		require.Empty(t, methodExecs(w.tx, "INSERT INTO dimensional_components"), name)
	}
}

func TestStore_ApplyDimensionalMethod_RefusesMalformedBindingsBeforeTheTransaction(t *testing.T) {
	a, _ := storedObservation("evt-frozen-1", "comp-r", "0.02", dimensions.LifecycleFinal)
	b, _ := storedObservation("evt-frozen-2", "comp-s", "0.03", dimensions.LifecycleFinal)
	unnamed := ObservationRef{EventID: "evt-frozen-1", ComponentID: ""}
	// Thirty-two and thirty-three distinct observations: each input obeys
	// the per-input bound, together they bind sixty-five, one above the total.
	distinct := func(prefix string, n int) []ObservationRef {
		refs := make([]ObservationRef, n)
		for i := range refs {
			refs[i] = ObservationRef{EventID: fmt.Sprintf("evt-%s-%02d", prefix, i), ComponentID: "comp"}
		}
		return refs
	}
	for name, tc := range map[string]struct {
		tenant   string
		bindings []MethodBinding
		want     string
	}{
		"no tenant":                        {"", []MethodBinding{{Input: "fee", Refs: []ObservationRef{a}}}, ""},
		"no observations":                  {methodTenant, []MethodBinding{{Input: "fee"}}, ""},
		"unnamed input":                    {methodTenant, []MethodBinding{{Refs: []ObservationRef{a}}}, ""},
		"unnamed observation":              {methodTenant, []MethodBinding{{Input: "fee", Refs: []ObservationRef{unnamed}}}, ""},
		"same observation twice":           {methodTenant, []MethodBinding{{Input: "fee", Refs: []ObservationRef{a, a}}}, "twice"},
		"same input twice":                 {methodTenant, []MethodBinding{{Input: "fee", Refs: []ObservationRef{a}}, {Input: "fee", Refs: []ObservationRef{b}}}, "bound twice"},
		"one observation under two inputs": {methodTenant, []MethodBinding{{Input: "fee", Refs: []ObservationRef{a}}, {Input: "tax", Refs: []ObservationRef{a}}}, "one observation feeds one input"},
		"sixty-five observations":          {methodTenant, []MethodBinding{{Input: "fee", Refs: distinct("a", 32)}, {Input: "tax", Refs: distinct("b", 33)}}, "at most 64 observations, got 65"},
		"one input above the bound":        {methodTenant, []MethodBinding{{Input: "fee", Refs: distinct("c", 65)}}, "one input binds 1..64"},
	} {
		begun := 0
		store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
			begun++
			return nil, errors.New("the transaction must not begin")
		}}, newTestLogger(), nil)
		_, err := store.ApplyDimensionalMethod(context.Background(), methodOrg, tc.tenant, methodV1Pin, tc.bindings, "")
		require.ErrorContains(t, err, tc.want, name)
		require.Zero(t, begun, name)
	}
}

// TestStore_ApplyDimensionalMethod_ResultInstantsAreTheLatestOfEveryObservation:
// the event and the effective instant are taken over every observation
// independently, and from whichever observation carries the latest one.
func TestStore_ApplyDimensionalMethod_ResultInstantsAreTheLatestOfEveryObservation(t *testing.T) {
	base := dimensionalFrozenInstant
	at := func(seconds int64) time.Time { return base.Add(time.Duration(seconds) * time.Second) }
	// Loaded in event order: evt-1 carries the latest effective instant only,
	// evt-2 the latest event instant only, evt-3 neither.
	first, rowFirst := storedObservationBetween("evt-1", "comp-1", "0.01", dimensions.LifecycleFinal, at(1), at(300))
	second, rowSecond := storedObservationBetween("evt-2", "comp-2", "0.02", dimensions.LifecycleFinal, at(200), at(2))
	third, rowThird := storedObservationBetween("evt-3", "comp-3", "0.03", dimensions.LifecycleFinal, at(100), at(100))
	w := &methodStand{document: []byte(methodDocumentV1), observations: map[ObservationRef][]any{
		first: rowFirst, second: rowSecond, third: rowThird,
	}}
	store := newMethodStore(t, w)

	got, err := store.ApplyDimensionalMethod(context.Background(), methodOrg, methodTenant, methodV1Pin,
		[]MethodBinding{{Input: "fee", Refs: []ObservationRef{first, second, third}}}, "")
	require.NoError(t, err)
	// (0.01 + 0.02 + 0.03) USD * 3 = 0.18 credits.
	require.Equal(t, "0.18", got.Quantity.String())
	require.Equal(t, at(200), got.EventTime, "the latest event instant is the second observation's")
	require.Equal(t, at(300), got.EffectiveTime, "the latest effective instant is the first observation's")
}

// indexOfExec is the position of one recorded statement in the transaction.
func indexOfExec(tx *policyTxDouble, want policyExecRecord) int {
	for i, e := range tx.execs {
		if e.sql == want.sql {
			return i
		}
	}
	return -1
}
