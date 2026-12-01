package adminstore

// Write-side chain validation (server). These tests pin the create/update
// rejections and the currently-valid requests that must keep working over an
// in-memory registry double: the transaction's SQL trace, the locked names,
// the committed/rolled-back outcome and the registry state a write leaves
// behind are all observable without a database. The lock semantics
// themselves (concurrent partial updates, a target disabled mid-write) are
// exercised against Postgres in models_chain_int_test.go.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	pgconn "github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/reireirei/yabanin/pkg/encryption"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// memModel is one in-memory models_registry row of the chain test double.
type memModel struct {
	enabled  bool
	display  string
	fallback *string
	failover []string
	tierPool []string
	// nullFailoverMember marks a legacy row whose stored failover_models
	// holds a NULL element: NOT NULL constrains the array, not its members.
	nullFailoverMember bool
}

// chainTestStore wires a store over the registry double and records what
// the one model transaction ran, so tests can assert the persisted state
// and that a rejected call neither wrote nor committed.
type chainTestStore struct {
	t             *testing.T
	s             *Store
	registry      map[string]*memModel
	tx            *chainTx
	insertArgs    []interface{}
	updateArgs    []interface{}
	lockedNames   []string
	outsiderCall  string
	afterLockRead func()
}

// newChainTestStore builds the double over the given registry rows.
func newChainTestStore(t *testing.T, registry map[string]*memModel) *chainTestStore {
	t.Helper()
	c := &chainTestStore{t: t, registry: registry}
	if c.registry == nil {
		c.registry = map[string]*memModel{}
	}
	db := &mockDB{
		beginAuditTxFn: func(ctx context.Context) (auditTx, error) {
			c.tx = &chainTx{st: c}
			return c.tx, nil
		},
		queryFn: func(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
			c.outsideTx("Query", sql)
			return nil, errors.New("query outside the model transaction")
		},
		queryRowFn: func(ctx context.Context, sql string, args ...interface{}) pgx.Row {
			c.outsideTx("QueryRow", sql)
			return &mockPGXRow{err: errors.New("query row outside the model transaction")}
		},
		execFn: func(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
			c.outsideTx("Exec", sql)
			return pgconn.NewCommandTag(""), errors.New("exec outside the model transaction")
		},
	}
	c.s = newForTest(db, newTestLogger(), nil)
	return c
}

// outsideTx records a store call that bypassed the model transaction.
func (c *chainTestStore) outsideTx(kind, sql string) {
	c.t.Helper()
	c.outsiderCall = kind + ": " + sqlHead(sql)
}

func sqlHead(sql string) string {
	return strings.Join(strings.Fields(sql), " ")
}

// chainTx is the transaction double: it records the SQL in execution order
// and serves the lock read, the INSERT, the UPDATE and the existence probe
// against the registry.
type chainTx struct {
	st         *chainTestStore
	trace      []string
	committed  bool
	rolledBack bool
}

func (tx *chainTx) record(kind, sql string) {
	tx.trace = append(tx.trace, kind+": "+sqlHead(sql))
}

func (tx *chainTx) QueryRow(_ context.Context, sql string, args ...interface{}) pgx.Row {
	tx.record("QueryRow", sql)
	switch {
	case strings.Contains(sql, "INSERT INTO models_registry"):
		tx.st.insertArgs = args
		name := args[0].(string)
		// model_name is unique: like PostgreSQL, the double refuses a repeat.
		if _, exists := tx.st.registry[name]; exists {
			return &mockPGXRow{err: fmt.Errorf(`ERROR: duplicate key value violates unique constraint "models_registry_model_name_key" (SQLSTATE 23505)`)}
		}
		tx.st.registry[name] = &memModel{
			enabled: true, display: args[1].(string),
			fallback: stringArg(args[6]), failover: stringSliceArg(args[7]), tierPool: stringSliceArg(args[8]),
		}
		return &mockPGXRow{data: [][]interface{}{modelRow13("id-1", name, "")}}
	case strings.Contains(sql, "SELECT EXISTS"):
		_, ok := tx.st.registry[args[0].(string)]
		return &mockPGXRow{data: [][]interface{}{{ok}}}
	}
	return &mockPGXRow{err: fmt.Errorf("unexpected QueryRow: %s", sql)}
}

func (tx *chainTx) Query(_ context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
	tx.record("Query", sql)
	if !strings.Contains(sql, "FOR UPDATE") {
		return nil, fmt.Errorf("unexpected Query: %s", sql)
	}
	tx.st.lockedNames = args[0].([]string)
	if err := refuseUnstorable(tx.st.lockedNames); err != nil {
		return nil, err
	}
	var rows [][]interface{}
	for _, name := range tx.st.lockedNames {
		if m, ok := tx.st.registry[name]; ok {
			rows = append(rows, []interface{}{name, m.enabled, m.fallback, encodedFailover(m)})
		}
	}
	// The lock read's result is fixed here; a later statement would take a
	// newer snapshot, which afterLockRead models by changing the registry.
	if tx.st.afterLockRead != nil {
		tx.st.afterLockRead()
	}
	return &chainLockRows{rows: rows}, nil
}

// refuseUnstorable models the server's answer to a text parameter holding
// a NUL byte or a sequence that is not UTF-8, neither of which PostgreSQL
// text can represent.
func refuseUnstorable(names []string) error {
	for _, name := range names {
		if strings.ContainsRune(name, 0) || !utf8.ValidString(name) {
			return errors.New(`ERROR: invalid byte sequence for encoding "UTF8" (SQLSTATE 22021)`)
		}
	}
	return nil
}

func (tx *chainTx) Exec(_ context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	tx.record("Exec", sql)
	if !strings.HasPrefix(sql, "UPDATE models_registry SET ") {
		return pgconn.NewCommandTag(""), fmt.Errorf("unexpected Exec: %s", sql)
	}
	tx.st.updateArgs = args
	name := args[len(args)-1].(string)
	if m, ok := tx.st.registry[name]; ok {
		applySetClauses(m, sql, args)
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func (tx *chainTx) Commit(context.Context) error   { tx.committed = true; return nil }
func (tx *chainTx) Rollback(context.Context) error { tx.rolledBack = true; return nil }

// stringArg reads a *string argument (nil stays nil).
func stringArg(v interface{}) *string {
	s, _ := v.(*string)
	return s
}

// stringSliceArg reads a []string argument (nil stays nil).
func stringSliceArg(v interface{}) []string {
	s, _ := v.([]string)
	return s
}

var setClauseRe = regexp.MustCompile(`(\w+) = \$(\d+)`)

// applySetClauses applies the positional SET clause of an UPDATE to the
// in-memory row, so a test reads the state the update left behind.
func applySetClauses(m *memModel, sql string, args []interface{}) {
	for _, c := range setClauseRe.FindAllStringSubmatch(sql, -1) {
		// The pattern only matches "$<digits>", which is always a valid,
		// in-range positional argument of the store's UPDATE statements.
		pos, _ := strconv.Atoi(c[2])
		v := args[pos-1]
		switch c[1] {
		case "fallback_model":
			// The store binds the dereferenced string; the column keeps "".
			value := v.(string)
			m.fallback = &value
		case "failover_models":
			m.failover = v.([]string)
		case "tier_pool":
			m.tierPool = v.([]string)
		case "enabled":
			m.enabled = v.(bool)
		case "display_name":
			m.display = v.(string)
		}
	}
}

// chainCodec decodes the lock read's failover list exactly as pgx does
// against PostgreSQL, a NULL member included.
var chainCodec = pgtype.NewMap()

// encodedFailover is the wire form of a stored failover list as the lock
// read hands it to the scanner.
func encodedFailover(m *memModel) []byte {
	var texts []pgtype.Text
	for _, f := range m.failover {
		texts = append(texts, pgtype.Text{String: f, Valid: true})
	}
	if m.nullFailoverMember {
		texts = append(texts, pgtype.Text{})
	}
	buf, err := chainCodec.Encode(pgtype.TextArrayOID, pgtype.BinaryFormatCode, texts, nil)
	if err != nil {
		panic(err)
	}
	return buf
}

// chainLockRows serves the lock read's (name, enabled, fallback, failover)
// columns; the array column goes through pgx's codec instead of a plain
// assignment so the destination type decides whether a NULL member scans.
type chainLockRows struct {
	rows [][]interface{}
	idx  int
}

func (r *chainLockRows) Next() bool                                   { r.idx++; return r.idx <= len(r.rows) }
func (r *chainLockRows) Err() error                                   { return nil }
func (r *chainLockRows) Close()                                       {}
func (r *chainLockRows) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("") }
func (r *chainLockRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *chainLockRows) Conn() *pgx.Conn                              { return nil }
func (r *chainLockRows) TypeMap() *pgtype.Map                         { return nil }
func (r *chainLockRows) RawValues() [][]byte                          { return nil }
func (r *chainLockRows) Values() ([]any, error)                       { return nil, nil }
func (r *chainLockRows) Scan(dest ...interface{}) error {
	row := r.rows[r.idx-1]
	*dest[0].(*string) = row[0].(string)
	*dest[1].(*bool) = row[1].(bool)
	*dest[2].(**string) = row[2].(*string)
	return chainCodec.Scan(pgtype.TextArrayOID, pgtype.BinaryFormatCode, row[3].([]byte), dest[3])
}

// snapshot copies the registry so a test can prove a rejected call changed
// nothing.
func (c *chainTestStore) snapshot() map[string]memModel {
	out := make(map[string]memModel, len(c.registry))
	for name, m := range c.registry {
		out[name] = *m
	}
	return out
}

// traceWith returns the recorded statements containing every given token.
func (c *chainTestStore) traceWith(tokens ...string) []string {
	var out []string
	for _, line := range c.tx.trace {
		if containsAll(line, tokens) {
			out = append(out, line)
		}
	}
	return out
}

func containsAll(s string, tokens []string) bool {
	for _, t := range tokens {
		if !strings.Contains(s, t) {
			return false
		}
	}
	return true
}

// requireChainError asserts err is a ChainValidationError carrying exactly
// the reason, field and offending entries the test names.
func requireChainError(t *testing.T, err error, reason, field string, targets ...string) {
	t.Helper()
	if targets == nil {
		targets = []string{}
	}
	require.Error(t, err)
	var cv *ChainValidationError
	require.ErrorAs(t, err, &cv, "expected *ChainValidationError, got %T: %v", err, err)
	assert.Equal(t, reason, cv.Reason)
	assert.Equal(t, field, cv.Field)
	assert.Equal(t, targets, cv.Targets)
}

// requireRefused asserts the call ran no INSERT/UPDATE, rolled back and
// left the registry exactly as it was.
func (c *chainTestStore) requireRefused(before map[string]memModel) {
	c.t.Helper()
	assert.Empty(c.t, c.traceWith("INSERT INTO models_registry"), "a refused call must not INSERT")
	assert.Empty(c.t, c.traceWith("UPDATE models_registry SET"), "a refused call must not UPDATE")
	assert.False(c.t, c.tx.committed, "a refused call must not commit")
	assert.True(c.t, c.tx.rolledBack, "a refused call must roll back")
	assert.Equal(c.t, before, c.snapshot(), "a refused call must leave the registry unchanged")
	assert.Empty(c.t, c.outsiderCall, "every statement must run inside the model transaction")
}

// requireCommitted asserts the call committed inside the transaction.
func (c *chainTestStore) requireCommitted() {
	c.t.Helper()
	assert.True(c.t, c.tx.committed, "an accepted call must commit")
	assert.False(c.t, c.tx.rolledBack, "an accepted call must not roll back")
	assert.Empty(c.t, c.outsiderCall, "every statement must run inside the model transaction")
}

// requireLockReadBeforeWrite asserts the lock read precedes the write in the
// recorded transaction.
func (c *chainTestStore) requireLockReadBeforeWrite(write string) {
	c.t.Helper()
	lock := c.traceWith("SELECT model_name, enabled, fallback_model, failover_models", "FOR UPDATE")
	require.Len(c.t, lock, 1, "exactly one lock read per chain write")
	require.Len(c.t, c.traceWith(write), 1, "exactly one %s", write)
	lockAt, writeAt := -1, -1
	for i, line := range c.tx.trace {
		switch {
		case strings.Contains(line, "FOR UPDATE"):
			lockAt = i
		case strings.Contains(line, write):
			writeAt = i
		}
	}
	assert.Less(c.t, lockAt, writeAt, "the lock read must precede the write it guards")
}

// chainRegistry seeds two enabled targets and nothing else: the model every
// create test writes is m-x, and the double refuses a duplicate model_name.
func chainRegistry() map[string]*memModel {
	return map[string]*memModel{
		"m-1": {enabled: true},
		"m-2": {enabled: true},
	}
}

func TestCreateModelWithParams_RejectsUnknownFallbackTarget(t *testing.T) {
	c := newChainTestStore(t, chainRegistry())
	before := c.snapshot()
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FallbackModel: strPtr("ghost"),
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "fallback_model", "ghost")
	assert.Contains(t, err.Error(), "ghost")
	c.requireRefused(before)
}

func TestCreateModelWithParams_RejectsDisabledFailoverTarget(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{"m-1": {enabled: true}, "m-2": {enabled: false}})
	before := c.snapshot()
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FailoverModels: []string{"m-2"},
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "failover_models", "m-2")
	assert.Contains(t, err.Error(), "m-2")
	c.requireRefused(before)
}

func TestCreateModelWithParams_RejectsSelfReferencingFallback(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{"m-1": {enabled: true}})
	before := c.snapshot()
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FallbackModel: strPtr("m-x"),
	})
	requireChainError(t, err, ChainReasonCycle, "fallback_model", "m-x")
	c.requireRefused(before)
	assert.Empty(t, c.traceWith("FOR UPDATE"), "cycle fires before the registry lock read")
}

func TestCreateModelWithParams_RejectsDuplicateFailoverEntries(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{"m-1": {enabled: true}})
	before := c.snapshot()
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FailoverModels: []string{"m-1", "m-1"},
	})
	requireChainError(t, err, ChainReasonCycle, "failover_models", "m-1")
	c.requireRefused(before)
}

func TestCreateModelWithParams_RejectsTierPoolOutsideVocabulary(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{"m-1": {enabled: true}})
	before := c.snapshot()
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		TierPool: []string{"easy", "ultra"},
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "tier_pool", "ultra")
	assert.Contains(t, err.Error(), "ultra")
	c.requireRefused(before)
	assert.Empty(t, c.traceWith("FOR UPDATE"), "tier vocabulary needs no registry lock read")
}

func TestCreateModelWithParams_RejectsEmptyFailoverMember(t *testing.T) {
	// An empty member is not a model, yet the router resolves "" as the
	// default candidate: it is not an inert entry.
	c := newChainTestStore(t, map[string]*memModel{"m-1": {enabled: true}})
	before := c.snapshot()
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FailoverModels: []string{"m-1", ""},
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "failover_models")
	c.requireRefused(before)
	assert.Empty(t, c.traceWith("FOR UPDATE"), "a malformed member is refused before the registry lock read")
}

func TestCreateModelWithParams_RejectsEmptyTierPoolMember(t *testing.T) {
	c := newChainTestStore(t, nil)
	before := c.snapshot()
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		TierPool: []string{""},
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "tier_pool")
	c.requireRefused(before)
}

// A JSON \u0000 in a target name reaches the store as a NUL byte, which
// PostgreSQL text cannot hold: the name is a client error before any SQL,
// not the driver's encoding error on the lock read's parameter.
func TestCreateModelWithParams_RejectsUnstorableTargetNames(t *testing.T) {
	cases := []struct {
		name   string
		create CreateModelParams
		field  string
		target string
	}{
		{"fallback", CreateModelParams{FallbackModel: strPtr("g\x00ost")}, "fallback_model", "g\x00ost"},
		{"failover member", CreateModelParams{FailoverModels: []string{"m-1", "m\x002"}}, "failover_models", "m\x002"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newChainTestStore(t, chainRegistry())
			before := c.snapshot()
			tc.create.ModelName, tc.create.DisplayName, tc.create.Tier = "m-x", "X", "smart"
			_, err := c.s.CreateModelWithParams(context.Background(), tc.create)
			requireChainError(t, err, ChainReasonInvalidTargets, tc.field, tc.target)
			assert.Empty(t, c.traceWith("FOR UPDATE"), "an unstorable name is refused before the registry lock read")
			c.requireRefused(before)
		})
	}
}

func TestCreateModelWithParams_AcceptsValidChain(t *testing.T) {
	c := newChainTestStore(t, chainRegistry())
	m, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FallbackModel:  strPtr("m-1"),
		FailoverModels: []string{"m-2"},
		TierPool:       []string{"easy", "premium"},
	})
	require.NoError(t, err)
	require.NotNil(t, m)
	c.requireCommitted()
	c.requireLockReadBeforeWrite("INSERT INTO models_registry")
	assert.Equal(t, []string{"m-1", "m-2"}, c.lockedNames, "the create locks exactly its targets")
	require.Len(t, c.insertArgs, 10)
	assert.Equal(t, strPtr("m-1"), c.insertArgs[6], "INSERT fallback arg")
	assert.Equal(t, []string{"m-2"}, c.insertArgs[7], "INSERT failover arg")
	assert.Equal(t, []string{"easy", "premium"}, c.insertArgs[8], "INSERT tier_pool arg")
	stored := c.registry["m-x"]
	require.NotNil(t, stored, "a valid chain must persist")
	assert.Equal(t, "m-1", *stored.fallback)
	assert.Equal(t, []string{"m-2"}, stored.failover)
	assert.Equal(t, []string{"easy", "premium"}, stored.tierPool)
}

func TestCreateModelWithParams_EmptyChainSkipsRegistrySnapshot(t *testing.T) {
	c := newChainTestStore(t, nil)
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
	})
	require.NoError(t, err)
	c.requireCommitted()
	assert.Contains(c.t, c.registry, "m-x")
	assert.Empty(t, c.traceWith("FOR UPDATE"), "no chain fields means no lock read")
}

func TestUpdateModelWithParams_RejectsUnknownWrittenFallback(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{
		"m-x": {enabled: true, failover: []string{"b"}},
		"b":   {enabled: true},
	})
	before := c.snapshot()
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr("ghost"),
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "fallback_model", "ghost")
	assert.Equal(t, []string{"m-x", "ghost"}, c.lockedNames, "written chain merges over the locked stored row")
	c.requireRefused(before)
}

func TestUpdateModelWithParams_RejectsSelfReferencingFallback(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{
		"m-x": {enabled: true, failover: []string{"b"}},
		"b":   {enabled: true},
	})
	before := c.snapshot()
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr("m-x"),
	})
	requireChainError(t, err, ChainReasonCycle, "fallback_model", "m-x")
	c.requireRefused(before)
}

func TestUpdateModelWithParams_RejectsFallbackDuplicatingRetainedFailover(t *testing.T) {
	// Effective chain becomes [m-x, b, b]: a repeated hop is dead
	// configuration the gateway never tries.
	c := newChainTestStore(t, map[string]*memModel{
		"m-x": {enabled: true, failover: []string{"b"}},
		"b":   {enabled: true},
	})
	before := c.snapshot()
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr("b"),
	})
	requireChainError(t, err, ChainReasonCycle, "fallback_model", "b")
	c.requireRefused(before)
}

func TestUpdateModelWithParams_RejectsTierPoolOutsideVocabulary(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{"m-x": {enabled: true}})
	before := c.snapshot()
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName: "m-x",
		TierPool:  []string{"ultra"},
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "tier_pool", "ultra")
	assert.Empty(t, c.traceWith("FOR UPDATE"), "tier-only write never loads the stored chain")
	c.requireRefused(before)
}

func TestUpdateModelWithParams_RejectsEmptyFailoverMember(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{
		"m-x": {enabled: true, failover: []string{"b"}},
		"b":   {enabled: true},
	})
	before := c.snapshot()
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:      "m-x",
		FailoverModels: []string{"b", ""},
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "failover_models")
	assert.Empty(t, c.traceWith("FOR UPDATE"), "a malformed member is refused before the registry lock read")
	c.requireRefused(before)
}

func TestUpdateModelWithParams_RejectsEmptyTierPoolMember(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{"m-x": {enabled: true}})
	before := c.snapshot()
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName: "m-x",
		TierPool:  []string{"easy", ""},
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "tier_pool")
	c.requireRefused(before)
}

// A written target name carrying a NUL byte is refused before any SQL (see
// TestCreateModelWithParams_RejectsUnstorableTargetNames).
func TestUpdateModelWithParams_RejectsUnstorableTargetNames(t *testing.T) {
	cases := []struct {
		name   string
		update UpdateModelParams
		field  string
		target string
	}{
		{"fallback", UpdateModelParams{FallbackModel: strPtr("g\x00ost")}, "fallback_model", "g\x00ost"},
		{"failover member", UpdateModelParams{FailoverModels: []string{"b", "m\x002"}}, "failover_models", "m\x002"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newChainTestStore(t, map[string]*memModel{
				"m-x": {enabled: true, failover: []string{"b"}},
				"b":   {enabled: true},
			})
			before := c.snapshot()
			tc.update.ModelName = "m-x"
			err := c.s.UpdateModelWithParams(context.Background(), tc.update)
			requireChainError(t, err, ChainReasonInvalidTargets, tc.field, tc.target)
			assert.Empty(t, c.traceWith("FOR UPDATE"), "an unstorable name is refused before the registry lock read")
			c.requireRefused(before)
		})
	}
}

// A target name that is not valid UTF-8 is refused before any SQL like a
// NUL byte: PostgreSQL UTF8 text cannot hold it. The JSON decoder already
// turns such bytes into U+FFFD, so only a direct Go caller can send one.
func TestChainWrites_RejectNonUTF8TargetNames(t *testing.T) {
	c := newChainTestStore(t, chainRegistry())
	before := c.snapshot()
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FallbackModel: strPtr("g\xffost"),
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "fallback_model", "g\xffost")
	assert.Empty(t, c.traceWith("FOR UPDATE"), "an unstorable name is refused before the registry lock read")
	c.requireRefused(before)

	c = newChainTestStore(t, map[string]*memModel{
		"m-x": {enabled: true, failover: []string{"b"}},
		"b":   {enabled: true},
	})
	before = c.snapshot()
	err = c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:      "m-x",
		FailoverModels: []string{"b", "m\xc3\x28"},
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "failover_models", "m\xc3\x28")
	assert.Empty(t, c.traceWith("FOR UPDATE"), "an unstorable name is refused before the registry lock read")
	c.requireRefused(before)
}

// U+FFFD is what the JSON decoder writes for undecodable bytes: a
// registered model named with it is a valid target, not an encoding error.
func TestCreateModelWithParams_AcceptsReplacementCharacterTarget(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{"\uFFFD": {enabled: true}})
	m, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FallbackModel: strPtr("\uFFFD"),
	})
	require.NoError(t, err)
	require.NotNil(t, m)
	c.requireCommitted()
	stored := c.registry["m-x"]
	require.NotNil(t, stored, "a valid chain must persist")
	assert.Equal(t, "\uFFFD", *stored.fallback)
}

func TestUpdateModelWithParams_CycleNamesTheWrittenField(t *testing.T) {
	// Whichever field the update writes is the one reported: it is the only
	// one the caller can change to resolve the repeat.
	cases := []struct {
		name   string
		update UpdateModelParams
		field  string
	}{
		{"written fallback repeating a retained failover entry",
			UpdateModelParams{FallbackModel: strPtr("b")}, "fallback_model"},
		{"written failover repeating a retained fallback",
			UpdateModelParams{FailoverModels: []string{"b"}}, "failover_models"},
		{"both fields written name the second occurrence",
			UpdateModelParams{FallbackModel: strPtr("b"), FailoverModels: []string{"b"}}, "failover_models"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newChainTestStore(t, map[string]*memModel{
				"m-x": {enabled: true, fallback: strPtr("b"), failover: []string{"b"}},
				"b":   {enabled: true},
			})
			tc.update.ModelName = "m-x"
			before := c.snapshot()
			err := c.s.UpdateModelWithParams(context.Background(), tc.update)
			requireChainError(t, err, ChainReasonCycle, tc.field, "b")
			c.requireRefused(before)
		})
	}
}

func TestUpdateModelWithParams_UnrelatedFieldsKeepLegacyChain(t *testing.T) {
	// A display-name change on a model whose stored chain names a model that
	// no longer exists stays valid: retained targets are not re-checked.
	c := newChainTestStore(t, map[string]*memModel{
		"m-x": {enabled: true, fallback: strPtr("ghost"), failover: []string{"ghost2"}},
	})
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:   "m-x",
		DisplayName: strPtr("Renamed"),
	})
	require.NoError(t, err)
	c.requireCommitted()
	assert.Empty(t, c.traceWith("FOR UPDATE"), "no chain fields written means no chain query")
	stored := c.registry["m-x"]
	assert.Equal(t, "Renamed", stored.display, "the written field must be applied")
	assert.Equal(t, "ghost", *stored.fallback, "the retained legacy chain must not be rewritten")
}

func TestUpdateModelWithParams_ClearingLegacyChainAllowed(t *testing.T) {
	// Clearing is a cleanup write: a legacy unknown target can be removed
	// without tripping the gate, and the clear must actually be stored.
	c := newChainTestStore(t, map[string]*memModel{
		"m-x": {enabled: true, fallback: strPtr("ghost"), failover: []string{"ghost2"}},
	})
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:      "m-x",
		FallbackModel:  strPtr(""),
		FailoverModels: []string{},
	})
	require.NoError(t, err)
	c.requireCommitted()
	assert.Empty(t, c.traceWith("FOR UPDATE"), "a clear naming no target needs no registry lock read")
	stored := c.registry["m-x"]
	require.NotNil(t, stored.fallback)
	assert.Empty(t, *stored.fallback)
	assert.Empty(t, stored.failover)
}

func TestUpdateModelWithParams_ClearingFallbackKeepsStoredFailover(t *testing.T) {
	// Clearing the scalar fallback alone keeps the failover list.
	c := newChainTestStore(t, map[string]*memModel{
		"m-x": {enabled: true, fallback: strPtr("b"), failover: []string{"b"}},
		"b":   {enabled: true},
	})
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr(""),
	})
	require.NoError(t, err)
	c.requireCommitted()
	assert.Equal(t, []string{"m-x"}, c.lockedNames, "only the model's own row is locked")
	stored := c.registry["m-x"]
	require.NotNil(t, stored.fallback)
	assert.Empty(t, *stored.fallback)
	assert.Equal(t, []string{"b"}, stored.failover)
}

// A stored failover list may hold a NULL element (NOT NULL constrains the
// array, not its members), and the lock read decodes it the way pgx does.
// A registered, enabled target carrying one is a valid target like any
// other: the create names the target, not the target's own chain.
func TestCreateModelWithParams_TargetWithLegacyNullFailoverMember(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{
		"m-1": {enabled: true, failover: []string{"m-2"}, nullFailoverMember: true},
		"m-2": {enabled: true},
	})
	m, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FallbackModel: strPtr("m-1"), FailoverModels: []string{"m-2"},
	})
	require.NoError(t, err)
	require.NotNil(t, m)
	c.requireCommitted()
	c.requireLockReadBeforeWrite("INSERT INTO models_registry")
	assert.Equal(t, []string{"m-1", "m-2"}, c.lockedNames, "the create locks exactly its targets")
	stored := c.registry["m-x"]
	require.NotNil(t, stored, "a valid chain must persist")
	assert.Equal(t, "m-1", *stored.fallback)
	assert.Equal(t, []string{"m-2"}, stored.failover)
}

// Replacing a stored list that holds a NULL element with a valid one is a
// repair: the merge reads the malformed stored chain without failing on it.
func TestUpdateModelWithParams_RepairsLegacyNullFailoverMember(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{
		"m-x": {enabled: true, nullFailoverMember: true},
		"m-1": {enabled: true},
	})
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:      "m-x",
		FailoverModels: []string{"m-1"},
	})
	require.NoError(t, err)
	c.requireCommitted()
	stored := c.registry["m-x"]
	assert.Equal(t, []string{"m-1"}, stored.failover, "the written list must replace the malformed one")
}

// The stored NULL element is no hop: a written fallback merges with the
// named stored hops only, so one that repeats them is still a cycle and one
// that names another enabled model is still stored.
func TestUpdateModelWithParams_LegacyNullFailoverMemberMergesNamedHops(t *testing.T) {
	legacy := func() map[string]*memModel {
		return map[string]*memModel{
			"m-x": {enabled: true, failover: []string{"m-1"}, nullFailoverMember: true},
			"m-1": {enabled: true},
			"m-2": {enabled: true},
		}
	}
	t.Run("written fallback repeating a named hop is a cycle", func(t *testing.T) {
		c := newChainTestStore(t, legacy())
		before := c.snapshot()
		err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
			ModelName: "m-x", FallbackModel: strPtr("m-1"),
		})
		requireChainError(t, err, ChainReasonCycle, "fallback_model", "m-1")
		c.requireRefused(before)
	})
	t.Run("written fallback naming another model is stored over the malformed list", func(t *testing.T) {
		c := newChainTestStore(t, legacy())
		err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
			ModelName: "m-x", FallbackModel: strPtr("m-2"),
		})
		require.NoError(t, err)
		c.requireCommitted()
		stored := c.registry["m-x"]
		assert.Equal(t, "m-2", *stored.fallback, "the written fallback must be stored")
		assert.Equal(t, []string{"m-1"}, stored.failover, "the retained list is not rewritten")
	})
}

func TestUpdateModelWithParams_AcceptsValidChainUpdate(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{
		"m-x": {enabled: true, failover: []string{"c"}},
		"b":   {enabled: true},
		"c":   {enabled: true},
	})
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr("b"),
	})
	require.NoError(t, err)
	c.requireCommitted()
	c.requireLockReadBeforeWrite("UPDATE models_registry SET")
	assert.Equal(t, []string{"m-x", "b"}, c.lockedNames, "the update locks its row and its written targets")
	assert.Equal(t, []interface{}{"b", "m-x"}, c.updateArgs, "UPDATE binds the written fallback and the model name")
	stored := c.registry["m-x"]
	require.NotNil(t, stored.fallback)
	assert.Equal(t, "b", *stored.fallback, "the written fallback must be stored")
	assert.Equal(t, []string{"c"}, stored.failover, "the retained failover must not be rewritten")
}

func TestUpdateModelWithParams_MissingRowValidatesWrittenValuesOnly(t *testing.T) {
	// No stored row: the merge treats the stored chain as empty and the
	// written values still go through the gate.
	c := newChainTestStore(t, map[string]*memModel{"b": {enabled: true}})
	before := c.snapshot()
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr("ghost"),
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "fallback_model", "ghost")
	c.requireRefused(before)
}

func TestUpdateModelWithParams_MissingRowWithValidTargetIsNoOp(t *testing.T) {
	// Updating a model that does not exist stays the historical no-op: the
	// written values are validated, nothing is written and the call succeeds.
	c := newChainTestStore(t, map[string]*memModel{"b": {enabled: true}})
	before := c.snapshot()
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr("b"),
	})
	require.NoError(t, err)
	assert.Empty(t, c.traceWith("UPDATE models_registry SET"), "a missing model has no row to update")
	c.requireCommitted()
	assert.Equal(t, before, c.snapshot())
}

// The credential checks preceded every UPDATE before chain validation
// existed, so the missing-row no-op must not skip them: a key that cannot
// be stored, or two conflicting key flags, is refused exactly as it is for
// an existing row.
func TestUpdateModelWithParams_MissingRowStillRunsCredentialChecks(t *testing.T) {
	cases := []struct {
		name    string
		update  UpdateModelParams
		wantErr string
	}{
		{"key that cannot be stored",
			UpdateModelParams{UpstreamAPIKey: strPtr("sk-plain")},
			"refusing to store provider API key as plaintext"},
		{"conflicting key flags",
			UpdateModelParams{ClearUpstreamKey: true, UpstreamAPIKey: strPtr("k")},
			"clear_upstream_key and upstream_api_key are mutually exclusive"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restore := encryption.SetPlaintextPolicyForTest(func() bool { return false })
			defer restore()
			c := newChainTestStore(t, map[string]*memModel{"b": {enabled: true}})
			before := c.snapshot()
			tc.update.ModelName, tc.update.FallbackModel = "m-x", strPtr("b")
			err := c.s.UpdateModelWithParams(context.Background(), tc.update)
			require.Error(t, err)
			var cv *ChainValidationError
			assert.False(t, errors.As(err, &cv), "the refusal is the credential error, not a chain rejection: %v", err)
			assert.Contains(t, err.Error(), tc.wantErr)
			c.requireRefused(before)
		})
	}
}

// A storable key on the missing-row path changes nothing: it is prepared,
// nothing is written and the call stays the historical no-op.
func TestUpdateModelWithParams_MissingRowWithStorableKeyIsNoOp(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{"b": {enabled: true}})
	c.s.enc = encryption.MustNew(encryption.EncodeKey())
	before := c.snapshot()
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName: "m-x", FallbackModel: strPtr("b"), UpstreamAPIKey: strPtr("sk-live"),
	})
	require.NoError(t, err)
	assert.Empty(t, c.traceWith("UPDATE models_registry SET"), "a missing model has no row to update")
	c.requireCommitted()
	assert.Equal(t, before, c.snapshot())
}

// A create of m-x with failover [b] commits between this update's lock read
// and its UPDATE: the read's snapshot cannot see m-x, so it validates the
// written fallback b against an empty stored chain, while the UPDATE would
// take a newer snapshot and find the new row. Storing b over [b] is a repeat
// no single write accepts, so the update must stay the no-op it is for a
// missing model and leave the created row exactly as the create wrote it.
func TestUpdateModelWithParams_RowCreatedAfterLockReadIsNotWritten(t *testing.T) {
	c := newChainTestStore(t, map[string]*memModel{"b": {enabled: true}})
	c.afterLockRead = func() {
		c.registry["m-x"] = &memModel{enabled: true, display: "X", failover: []string{"b"}}
	}
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr("b"),
	})
	require.NoError(t, err)
	assert.Empty(t, c.traceWith("UPDATE models_registry SET"), "a row the lock read never saw must not be written against an empty snapshot")
	c.requireCommitted()
	created := c.registry["m-x"]
	require.NotNil(t, created)
	assert.Equal(t, "X", created.display)
	assert.Nil(t, created.fallback, "the created row's fallback must stay as the create wrote it")
	assert.Equal(t, []string{"b"}, created.failover)
}

func TestChainValidationError_Reasons(t *testing.T) {
	assert.Equal(t, "invalid_chain_targets", ChainReasonInvalidTargets)
	assert.Equal(t, "chain_cycle", ChainReasonCycle)
	err := &ChainValidationError{Reason: ChainReasonCycle, Field: "fallback_model", Targets: []string{"m"}}
	assert.Equal(t, "chain_cycle: fallback_model: m", err.Error(), "reason, field and targets form the error text")
	assert.Equal(t, []string{}, chainError(ChainReasonCycle, "failover_models", nil).Targets, "targets are never null")
}
