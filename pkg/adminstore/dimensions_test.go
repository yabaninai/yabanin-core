package adminstore

// Unit coverage for the CM-00-02 dimensional-component store
// (dimensions.go): no database — every call runs against the mock
// pgxdb/auditTx doubles (store_test.go, policystore_pins_test.go), so these
// tests survive shuffle and race runs.
//
// Behavior locked here:
//   - StoreDimensionalComponents validates the whole batch BEFORE opening
//     the tx; a malformed component refuses with the named problem and no
//     statement ever runs (malformed-refusal oracle).
//   - The INSERT binds the org scope first, canonical decimal text for
//     quantity/bounds (nil stays nil; explicit zero is "0"), and the empty
//     coverage array for non-coverage rows.
//   - Instants travel as (true second as numeric text, nanosecond
//     fraction) — an exact, unbounded, chronologically monotonic carrier:
//     the sub-microsecond fixture times bind and scan exactly, far-future
//     instants such as year 2300 store instead of wrapping, pre-epoch
//     instants roundtrip through the normalized split, and seconds below
//     the int64 floor store the true mathematical value instead of the
//     mod-2^64 Unix alias.
//   - The canonical-text oracle rejects a float-carried 2^53+1 literal;
//     every frozen fixture decimal survives a shortest-text float
//     roundtrip, so only this independent literal proves float rejection.
//   - A statement failure rolls back the whole batch. A replayed delivery
//     classifies on the INSERT's ON CONFLICT skip (DO NOTHING targets the
//     delivery-identity primary key): a byte-identical canonical carrier
//     deduplicates (success, no second write); any differing field is a
//     typed DimensionalReplayConflictError naming the first difference;
//     every other statement error stays a loud store error.
//   - A fresh corrected component resolves its predecessor inside the
//     insert's transaction: exactly one same-tenant candidate, else a typed
//     DimensionalCorrectionTargetError (ambiguous / cross-tenant / missing)
//     that rolls the batch back. Replayed corrections never re-resolve.
//   - ListDimensionalComponents requires org AND tenant, keeps the
//     "org_id = $1 AND tenant_id = $2" clause in the leading bound positions
//     (tenant-scope oracle), scans the explicit column list back into exact
//     decimals, and preserves absence (nil quantity/bounds, nil coverage).
//   - Known-red controls: the canonical-decimal oracle rejects the forbidden
//     float carrier, the tenant-scope oracle rejects a scope-less read
//     clause, the replay classifier detects what a silent-dedup or
//     in-place-update posture would accept, and the lineage gate detects
//     the orphan correction a permissive resolver would store.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	pgconn "github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

// dimensionaIsolationExec is the withPolicyTx GUC statement that always
// precedes the store's own statements in the recorded exec/query logs.
const dimensionaIsolationExec = "SELECT set_config('app.current_org', $1, true)"

// dimensionalFrozenJSON is the hand-written frozen fixture (independently
// constructed, no self-computed expected values): USD 0.02 exact, 3 internal
// credits exact, energy estimated bounds-only 0.4-0.6 Wh, emissions unknown,
// an estimated energy point inside its own bounds, and an explicit-zero
// credit — mixed precision in one batch.
const dimensionalFrozenJSON = `[
  {"component_id":"comp-usd-fee","event_id":"evt-frozen-1","request_id":"req-frozen-1",
   "tenant_id":"tenant-frozen","meter":"usage.cost","unit":"USD","quantity":"0.02",
   "source_kind":"gateway","source_ref":"resp-body","method":"provider-report",
   "factor_version":"tariff-2026-11","event_time":"2026-11-24T10:15:30.123456789Z",
   "effective_time":"2026-11-24T10:15:30.123456789Z","boundary":"measurement",
   "precision":"exact","lifecycle":"provisional"},
  {"component_id":"comp-credits-3","event_id":"evt-frozen-1","request_id":"req-frozen-1",
   "tenant_id":"tenant-frozen","meter":"usage.credits","unit":"credits","quantity":"3",
   "source_kind":"internal","source_ref":"credit-ledger","method":"internal-meter",
   "factor_version":"ledger-v1","event_time":"2026-11-24T10:15:30.123456789Z",
   "effective_time":"2026-11-24T10:15:30.123456789Z",
   "boundary":"measurement","precision":"exact","lifecycle":"provisional"},
  {"component_id":"comp-energy-range","event_id":"evt-frozen-1","request_id":"req-frozen-1",
   "tenant_id":"tenant-frozen","meter":"energy.grid","unit":"Wh",
   "bounds":{"lower":"0.4","upper":"0.6"},
   "source_kind":"estimate","source_ref":"cpu-seconds","method":"allocation-share",
   "formula":"cpu_seconds*0.8","factor_version":"ef-v4",
   "event_time":"2026-11-24T10:15:30.123456789Z","effective_time":"2026-11-24T10:15:30.123456789Z",
   "boundary":"allocation","allocation_basis":"cpu-seconds",
   "precision":"estimated","lifecycle":"provisional"},
  {"component_id":"comp-co2-unknown","event_id":"evt-frozen-1","request_id":"req-frozen-1",
   "tenant_id":"tenant-frozen","meter":"emissions.co2e","unit":"gCO2e",
   "source_kind":"estimate","source_ref":"grid-mix","method":"factor-lookup",
   "corrects_component_id":"comp-co2-prior","coverage_meters":["emissions.co2e"],
   "event_time":"2026-11-24T10:15:30.123456789Z","effective_time":"2026-11-24T10:15:30.123456789Z",
   "boundary":"allocation","precision":"unknown","lifecycle":"corrected"},
  {"component_id":"comp-energy-point","event_id":"evt-frozen-1","request_id":"req-frozen-1",
   "tenant_id":"tenant-frozen","meter":"energy.grid","unit":"Wh","quantity":"0.5",
   "bounds":{"lower":"0.4","upper":"0.6"},
   "source_kind":"estimate","source_ref":"cpu-seconds","method":"meter-interpolation",
   "factor_version":"ef-v4","event_time":"2026-11-24T10:15:30.123456789Z",
   "effective_time":"2026-11-24T10:15:30.123456789Z","boundary":"allocation",
   "allocation_basis":"cpu-seconds","precision":"estimated","lifecycle":"provisional"},
  {"component_id":"comp-credits-zero","event_id":"evt-frozen-1","request_id":"req-frozen-1",
   "tenant_id":"tenant-frozen","meter":"usage.credits","unit":"credits","quantity":"0",
   "source_kind":"internal","source_ref":"credit-ledger","method":"internal-meter",
   "factor_version":"ledger-v1","event_time":"2026-11-24T10:15:30.123456789Z",
   "effective_time":"2026-11-24T10:15:30.123456789Z",
   "boundary":"measurement","precision":"exact","lifecycle":"provisional"}
]`

// dimensionalFrozenComponents decodes the frozen fixture (JSON decode, the
// independent construction path — no struct-literal shortcut).
func dimensionalFrozenComponents(t *testing.T) []dimensions.Component {
	t.Helper()
	var comps []dimensions.Component
	require.NoError(t, json.Unmarshal([]byte(dimensionalFrozenJSON), &comps))
	require.Len(t, comps, 6)
	return comps
}

// dimensionalInsertExecs returns the INSERT execs recorded by the tx double,
// skipping the leading withPolicyTx GUC exec.
func dimensionalInsertExecs(tx *policyTxDouble) []policyExecRecord {
	var inserts []policyExecRecord
	for _, e := range tx.execs {
		if e.sql != dimensionaIsolationExec {
			inserts = append(inserts, e)
		}
	}
	return inserts
}

// TestKnownRed_FloatCarriedLargeIntegerFailsCanonicalOracle: 2^53+1 has no
// exact float64 carrier — ParseFloat rounds it to 2^53 and the shortest
// float text differs from the canonical decimal. Every decimal in the
// frozen fixture survives a shortest-text float roundtrip ("0.02", "3",
// "0.5"), which is exactly why the store-level control needs this
// independent literal: the canonical-text oracle must reject a
// float-carried value, not only drifted float addition.
func TestKnownRed_FloatCarriedLargeIntegerFailsCanonicalOracle(t *testing.T) {
	for _, tc := range []struct {
		name         string
		want         string
		floatCarries string
	}{
		{"quantity 2^53+1", "9007199254740993", "9007199254740992"},
		{"bounds upper 2^53+3", "9007199254740995", "9007199254740996"},
	} {
		f, err := strconv.ParseFloat(tc.want, 64)
		require.NoError(t, err)
		require.Equal(t, tc.floatCarries, strconv.FormatFloat(f, 'f', -1, 64),
			"%s: pinned float64 carrier", tc.name)
		want, err := dimensions.ParseDecimal(tc.want)
		require.NoError(t, err)
		require.Equal(t, tc.want, want.String(),
			"%s: the store oracle roundtrips the canonical text", tc.name)
		carried, err := dimensions.ParseDecimal(tc.floatCarries)
		require.NoError(t, err)
		require.NotEqual(t, tc.want, carried.String(),
			"%s: the store oracle must reject the float-carried text", tc.name)
	}

	// Control: 2^53-1 is exactly representable, so this bound edge cannot
	// catch a float carrier by itself — it exists to keep the DB roundtrip
	// bounds valid around the breaking literals.
	f, err := strconv.ParseFloat("9007199254740991", 64)
	require.NoError(t, err)
	require.Equal(t, "9007199254740991", strconv.FormatFloat(f, 'f', -1, 64),
		"the float-exact bound edge must stay exact under the carrier")
}

// TestStoreDimensionalComponents_BindsFarFutureInstants: the r2-review
// control — a contract-valid year-2300 instant (which a single
// int64-nanosecond carrier would silently wrap) must store, binding as the
// exact (epoch seconds, nanosecond fraction) pair. No range guard exists:
// the split carrier accepts every validated component's instants.
func TestStoreDimensionalComponents_BindsFarFutureInstants(t *testing.T) {
	comps := dimensionalFrozenComponents(t)[:1]
	comps[0].EventTime = time.Date(2300, 1, 1, 0, 0, 0, 500000000, time.UTC)
	comps[0].EffectiveTime = comps[0].EventTime

	tx := &policyTxDouble{execFn: dimensionalFreshInsert}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return tx, nil
	}}, newTestLogger(), nil)

	require.NoError(t, store.StoreDimensionalComponents(context.Background(), "org-1", comps))

	inserts := dimensionalInsertExecs(tx)
	require.Len(t, inserts, 1, "a contract-valid far-future instant must store")
	require.Equal(t, "10413792000", inserts[0].args[16], "year-2300 seconds bind as exact numeric text")
	require.Equal(t, int32(500000000), inserts[0].args[17], "the nanosecond fraction binds exactly")
	require.Equal(t, "10413792000", inserts[0].args[18])
	require.Equal(t, int32(500000000), inserts[0].args[19])
}

// TestStoreDimensionalComponents_CorrectsWrappedSecondAlias: the r3-review
// control — time.Time.Unix silently wraps mod 2^64 below the int64 seconds
// floor: time.Unix(math.MinInt64, 0).Add(-time.Second) is one second OLDER
// than the floor, yet its raw Unix() alias reads math.MaxInt64, the key
// that would sort as the newest row. The store must persist the TRUE
// mathematical second as numeric text. (The instant itself roundtrips from
// the aliased second — time.Unix is exact mod 2^64 — so the aliasing is
// order-visible only; correcting the stored key is what keeps paging
// chronological.)
func TestStoreDimensionalComponents_CorrectsWrappedSecondAlias(t *testing.T) {
	wrapped := time.Unix(math.MinInt64, 0).Add(-time.Second)
	require.Equal(t, int64(math.MaxInt64), wrapped.Unix(),
		"premise: the raw Unix second of this instant aliases to the int64 maximum")
	require.True(t, wrapped.Before(time.Unix(math.MinInt64, 0)),
		"premise: the instant is chronologically below the int64 seconds floor")

	comps := dimensionalFrozenComponents(t)[:1]
	comps[0].EventTime = wrapped
	comps[0].EffectiveTime = wrapped

	tx := &policyTxDouble{execFn: dimensionalFreshInsert}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return tx, nil
	}}, newTestLogger(), nil)

	require.NoError(t, store.StoreDimensionalComponents(context.Background(), "org-1", comps))

	inserts := dimensionalInsertExecs(tx)
	require.Len(t, inserts, 1)
	require.Equal(t, "-9223372036854775809", inserts[0].args[16],
		"the stored event second must be the true mathematical value, not the MaxInt64 alias")
	require.Equal(t, int32(0), inserts[0].args[17])
	require.Equal(t, "-9223372036854775809", inserts[0].args[18],
		"the stored effective second must be the true mathematical value, not the MaxInt64 alias")
	require.Equal(t, int32(0), inserts[0].args[19])
}

// TestStoreDimensionalComponents_RefusesMalformedBeforeAnyStatement: the
// malformed-refusal oracle — one malformed component refuses the whole
// batch with the named problem and no transaction or statement runs.
func TestStoreDimensionalComponents_RefusesMalformedBeforeAnyStatement(t *testing.T) {
	comps := dimensionalFrozenComponents(t)
	comps[1].Quantity = nil // exact without a quantity is malformed

	var began bool
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		began = true
		return &policyTxDouble{}, nil
	}}, newTestLogger(), nil)

	err := store.StoreDimensionalComponents(context.Background(), "org-1", comps)

	require.Error(t, err)
	var verr *dimensions.ValidationError
	require.ErrorAs(t, err, &verr)
	require.Contains(t, err.Error(), "quantity is required")
	require.False(t, began, "validation must happen before the tx opens")
}

// TestStoreDimensionalComponents_RefusesEmptyOrg: the org scope is
// server-selected; an absent org id refuses before anything runs.
func TestStoreDimensionalComponents_RefusesEmptyOrg(t *testing.T) {
	var began bool
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		began = true
		return &policyTxDouble{}, nil
	}}, newTestLogger(), nil)

	err := store.StoreDimensionalComponents(context.Background(), "", dimensionalFrozenComponents(t))

	require.Error(t, err)
	require.Contains(t, err.Error(), "org id is required")
	require.False(t, began)
}

// TestStoreDimensionalComponents_BindsOrgScopeAndCanonicalDecimals: the
// org scope binds first, every decimal travels as canonical text, absence
// stays NULL, and the closed-set precision kinds bind as plain text.
func TestStoreDimensionalComponents_BindsOrgScopeAndCanonicalDecimals(t *testing.T) {
	comps := dimensionalFrozenComponents(t)
	var lineageArgs []any
	tx := &policyTxDouble{
		execFn: dimensionalFreshInsert,
		// The fixture's one corrected component resolves its predecessor
		// before the batch commits; the six provisional inserts never do.
		queryRowFn: func(_ context.Context, sql string, args ...any) pgx.Row {
			require.Contains(t, sql, "count(*)", "a fresh batch only reads lineage candidate counts")
			lineageArgs = args
			return &mockPGXRow{data: [][]interface{}{{int64(1)}}}
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return tx, nil
	}}, newTestLogger(), nil)

	require.NoError(t, store.StoreDimensionalComponents(context.Background(), "11111111-1111-1111-1111-111111111111", comps))

	require.Equal(t,
		[]any{"11111111-1111-1111-1111-111111111111", "tenant-frozen", "comp-co2-prior"},
		lineageArgs,
		"the lineage count keys the org scope, the correction's tenant and the referenced component id")

	inserts := dimensionalInsertExecs(tx)
	require.Len(t, inserts, 6)
	for i, e := range inserts {
		require.Contains(t, e.sql, "INSERT INTO dimensional_components", "exec %d", i)
		require.Contains(t, e.sql, "org_id, tenant_id, event_id, component_id", "explicit columns, exec %d", i)
		require.Equal(t, "11111111-1111-1111-1111-111111111111", e.args[0], "org scope binds first, exec %d", i)
	}

	// Frozen decimal carriers, in fixture order: 0.02 / 3 / nil / nil / 0.5 / 0.
	require.Equal(t, "0.02", *inserts[0].args[8].(*string))
	require.Equal(t, "3", *inserts[1].args[8].(*string))
	require.Nil(t, inserts[2].args[8])
	require.Nil(t, inserts[3].args[8])
	require.Equal(t, "0.5", *inserts[4].args[8].(*string))
	require.Equal(t, "0", *inserts[5].args[8].(*string), "explicit zero is stored, never nil")

	// Estimated bounds-only row: both sides bound, unknown row: both NULL.
	require.Equal(t, "0.4", *inserts[2].args[9].(*string))
	require.Equal(t, "0.6", *inserts[2].args[10].(*string))
	require.Nil(t, inserts[3].args[9])
	require.Nil(t, inserts[3].args[10])

	// Non-coverage rows carry the empty array; the coverage row binds meters.
	require.Equal(t, []string{}, inserts[0].args[25], "absent coverage binds the empty array, never nil")
	require.Equal(t, []string{"emissions.co2e"}, inserts[3].args[25].([]string))

	// Instant carrier regression guard: (true second as numeric text,
	// nanosecond fraction) pairs bind exactly — no truncating timestamptz,
	// no wrapping int64, no mod-2^64 aliasing — so the sub-microsecond
	// fixture instants reach the statement untouched.
	require.Equal(t, strconv.FormatInt(comps[0].EventTime.Unix(), 10), inserts[0].args[16])
	require.Equal(t, dimensionalFractionNanos(comps[0].EventTime), inserts[0].args[17])
	require.Equal(t, strconv.FormatInt(comps[0].EffectiveTime.Unix(), 10), inserts[0].args[18])
	require.Equal(t, dimensionalFractionNanos(comps[0].EffectiveTime), inserts[0].args[19])
}

// TestStoreDimensionalComponents_StatementFailureRollsBackBatch: a failure
// on any insert rolls the whole batch back.
func TestStoreDimensionalComponents_StatementFailureRollsBackBatch(t *testing.T) {
	comps := dimensionalFrozenComponents(t)[:2]
	tx := &policyTxDouble{execFn: func(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
		if sql != dimensionaIsolationExec && len(args) > 3 && args[3] == "comp-credits-3" { // args: 0=org, 1=tenant, 2=event, 3=component
			return pgconn.NewCommandTag(""), errors.New("boom")
		}
		return pgconn.NewCommandTag("INSERT 0 1"), nil
	}}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return tx, nil
	}}, newTestLogger(), nil)

	err := store.StoreDimensionalComponents(context.Background(), "org-1", comps)

	require.Error(t, err)
	require.Contains(t, err.Error(), "comp-credits-3")
	require.True(t, tx.rolledBack)
	require.False(t, tx.committed)
}

// --- CM-00-03 replay classification -----------------------------------------
//
// dimensionalRowFake is a single-row pgx.Row double for the replay
// classification SELECT; Scan reuses dimensionalScanCell, which covers
// every carrier destination shape (nullable text, coverage array, closed
// enums, int32 second fractions).
type dimensionalRowFake struct{ row []any }

func (r *dimensionalRowFake) Scan(dest ...any) error {
	if len(dest) != len(r.row) {
		return fmt.Errorf("carrier row scan wants %d destinations, got %d", len(r.row), len(dest))
	}
	for i, d := range dest {
		if err := dimensionalScanCell(d, r.row[i]); err != nil {
			return err
		}
	}
	return nil
}

// dimensionalStoredRowFor builds the fake classification row for the stored
// comp-usd-fee component (hand-written literals, independent of the write
// path), in the carrier SELECT's column order. quantity/bounds/coverage
// parameterize the drift surface; the identity cell names the stored
// component so the identity-keyed SELECT reads plausibly.
func dimensionalStoredRowFor(componentID string, quantity, lower, upper *string, precision dimensions.Precision, lifecycle dimensions.Lifecycle, corrects string, coverage []string) []any {
	text := func(s *string) any {
		if s == nil {
			return nil
		}
		return *s
	}
	return []any{
		"tenant-frozen", "evt-frozen-1", componentID, "req-frozen-1", "",
		"usage.cost", "USD", text(quantity), text(lower), text(upper),
		"gateway", "resp-body", "provider-report", "", "tariff-2026-11",
		strconv.FormatInt(dimensionalFrozenInstant.Unix(), 10), dimensionalFractionNanos(dimensionalFrozenInstant),
		strconv.FormatInt(dimensionalFrozenInstant.Unix(), 10), dimensionalFractionNanos(dimensionalFrozenInstant),
		"measurement", "", string(precision), string(lifecycle), corrects, coverage,
	}
}

// dimensionalStoredRowMutate replaces one named cell of a fake stored row;
// the index comments pin the carrier column order.
func dimensionalStoredRowMutate(row []any, idx int, cell any) []any {
	row[idx] = cell
	return row
}

// dimensionalFreshInsert is the exec posture of an insert that stored a
// new row (RowsAffected 1): the tx double's default tag ("OK") reports zero
// affected rows, which under the ON CONFLICT protocol would read as a
// replay skip, so every fresh-admission test pins this posture explicitly.
func dimensionalFreshInsert(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if sql == dimensionaIsolationExec {
		return pgconn.NewCommandTag("SET 1"), nil
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

// dimensionalIdentitySkip is the exec posture of an INSERT whose
// delivery-identity primary key already holds the identity: the ON CONFLICT
// DO NOTHING skip fires (a no-op that leaves the transaction usable — a
// plain failed INSERT would abort it with SQLSTATE 25P02 and make any
// same-transaction classification read impossible), RowsAffected reports 0,
// and the store classifies against the committed winner.
func dimensionalIdentitySkip(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if sql == dimensionaIsolationExec {
		return pgconn.NewCommandTag("SET 1"), nil
	}
	return pgconn.NewCommandTag("INSERT 0 0"), nil
}

// TestStoreDimensionalComponents_IdenticalReplayDedups: a replayed delivery
// whose stored row matches the incoming canonical carrier byte-for-byte
// deduplicates — success, the transaction commits, and no second write is
// attempted; the classification read keyed the full delivery identity.
func TestStoreDimensionalComponents_IdenticalReplayDedups(t *testing.T) {
	comps := dimensionalFrozenComponents(t)[:1]
	var insertSQL, identityArgs = "", []any(nil)
	tx := &policyTxDouble{
		execFn: func(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
			if sql != dimensionaIsolationExec {
				insertSQL = sql
			}
			return dimensionalIdentitySkip(context.Background(), sql)
		},
		queryRowFn: func(_ context.Context, sql string, args ...any) pgx.Row {
			require.Contains(t, sql, "FROM dimensional_components", "the skip classifies through the identity SELECT")
			identityArgs = args
			return &dimensionalRowFake{row: dimensionalStoredRowFor("comp-usd-fee",
				ptrString("0.02"), nil, nil, dimensions.PrecisionExact, dimensions.LifecycleProvisional, "", []string{})}
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return tx, nil
	}}, newTestLogger(), nil)

	require.NoError(t, store.StoreDimensionalComponents(context.Background(), "org-1", comps),
		"an exact replay deduplicates: no error, no second row")

	require.Contains(t, insertSQL, "ON CONFLICT ON CONSTRAINT dimensional_components_pkey DO NOTHING",
		"the replay arbiter targets the delivery-identity key by constraint name")
	require.True(t, tx.committed)
	require.False(t, tx.rolledBack)
	require.Len(t, dimensionalInsertExecs(tx), 1, "a deduplicated replay never issues a second write")
	require.Equal(t,
		[]any{"org-1", "tenant-frozen", "evt-frozen-1", "comp-usd-fee"},
		identityArgs,
		"the classification read keys the full delivery identity")
}

// TestStoreDimensionalComponents_ConflictingReplayRejects: a replayed
// identity whose payload differs from the committed winner is a typed
// conflict naming the FIRST differing immutable field, and the batch rolls
// back — stored rows are immutable, never silently updated.
func TestStoreDimensionalComponents_ConflictingReplayRejects(t *testing.T) {
	provisional := func() (dimensions.Precision, dimensions.Lifecycle) {
		return dimensions.PrecisionExact, dimensions.LifecycleProvisional
	}
	precision, lifecycle := provisional()
	quantity := ptrString("0.02")
	var lower, upper *string
	cases := []struct {
		name   string
		stored []any
		field  string
	}{
		{"quantity drifts",
			dimensionalStoredRowFor("comp-usd-fee", ptrString("0.03"), lower, upper, precision, lifecycle, "", []string{}), "quantity"},
		{"quantity presence drifts",
			dimensionalStoredRowFor("comp-usd-fee", nil, lower, upper, precision, lifecycle, "", []string{}), "quantity"},
		{"absent bounds appear",
			dimensionalStoredRowFor("comp-usd-fee", quantity, ptrString("0.4"), upper, precision, lifecycle, "", []string{}), "bounds_lower"},
		{"meter drifts",
			dimensionalStoredRowMutate(dimensionalStoredRowFor("comp-usd-fee", quantity, lower, upper, precision, lifecycle, "", []string{}), 5, "energy.grid"), "meter"},
		{"factor version drifts",
			dimensionalStoredRowMutate(dimensionalStoredRowFor("comp-usd-fee", quantity, lower, upper, precision, lifecycle, "", []string{}), 14, "tariff-2026-12"), "factor_version"},
		{"event fraction drifts",
			dimensionalStoredRowMutate(dimensionalStoredRowFor("comp-usd-fee", quantity, lower, upper, precision, lifecycle, "", []string{}), 16, int32(123456790)), "event_time"},
		{"coverage appears",
			dimensionalStoredRowFor("comp-usd-fee", quantity, lower, upper, precision, lifecycle, "", []string{"emissions.co2e"}), "coverage_meters"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			comps := dimensionalFrozenComponents(t)[:1]
			tx := &policyTxDouble{
				execFn: dimensionalIdentitySkip,
				queryRowFn: func(context.Context, string, ...any) pgx.Row {
					return &dimensionalRowFake{row: tc.stored}
				},
			}
			store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
				return tx, nil
			}}, newTestLogger(), nil)

			err := store.StoreDimensionalComponents(context.Background(), "org-1", comps)

			var conflict *DimensionalReplayConflictError
			require.Error(t, err)
			require.ErrorAs(t, err, &conflict)
			require.Equal(t, tc.field, conflict.Field, "the conflict names the first differing immutable field")
			require.Equal(t, "tenant-frozen", conflict.TenantID)
			require.Equal(t, "evt-frozen-1", conflict.EventID)
			require.Equal(t, "comp-usd-fee", conflict.ComponentID)
			require.Contains(t, err.Error(), tc.field, "the message names the drift for operators")
			require.True(t, tx.rolledBack, "a conflicting replay never stores as an update")
			require.False(t, tx.committed)
			require.Len(t, dimensionalInsertExecs(tx), 1, "the conflicting payload is never written")
		})
	}
}

// TestStoreDimensionalComponents_OtherInsertFailuresStayLoud: the ON
// CONFLICT clause targets the delivery-identity primary key only — a
// different constraint's unique violation, or any other SQLSTATE, surfaces
// as the original statement error and rolls the batch back; no
// classification read runs. A skip whose winner is unreadable by
// classification time (e.g. the org scope was cascade-deleted in between)
// stays loud too — never a silent dedup.
func TestStoreDimensionalComponents_OtherInsertFailuresStayLoud(t *testing.T) {
	cases := []struct {
		name  string
		pgErr *pgconn.PgError
	}{
		{"another constraint's unique violation", &pgconn.PgError{
			Code: "23505", Message: "duplicate key", ConstraintName: "dimensional_components_scope_key",
		}},
		{"a non-unique SQLSTATE on the identity constraint", &pgconn.PgError{
			Code: "23514", Message: "check violation", ConstraintName: "dimensional_components_pkey",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			comps := dimensionalFrozenComponents(t)[:1]
			classificationReads := 0
			tx := &policyTxDouble{
				execFn: func(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
					if sql == dimensionaIsolationExec {
						return pgconn.NewCommandTag("SET 1"), nil
					}
					return pgconn.NewCommandTag(""), tc.pgErr
				},
				queryRowFn: func(context.Context, string, ...any) pgx.Row {
					classificationReads++
					return &mockPGXRow{err: errors.New("no classification read expected")}
				},
			}
			store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
				return tx, nil
			}}, newTestLogger(), nil)

			err := store.StoreDimensionalComponents(context.Background(), "org-1", comps)

			var pgErr *pgconn.PgError
			require.Error(t, err)
			require.ErrorAs(t, err, &pgErr, "the original statement error stays loud")
			require.Equal(t, tc.pgErr.Code, pgErr.Code)
			var conflict *DimensionalReplayConflictError
			require.NotErrorAs(t, err, &conflict, "only the DO NOTHING skip classifies as a replay")
			require.Zero(t, classificationReads, "a failed statement never reads the stored row")
			require.True(t, tx.rolledBack)
		})
	}

	t.Run("vanished winner stays loud", func(t *testing.T) {
		comps := dimensionalFrozenComponents(t)[:1]
		tx := &policyTxDouble{
			execFn: dimensionalIdentitySkip,
			queryRowFn: func(context.Context, string, ...any) pgx.Row {
				return &mockPGXRow{err: pgx.ErrNoRows}
			},
		}
		store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
			return tx, nil
		}}, newTestLogger(), nil)

		err := store.StoreDimensionalComponents(context.Background(), "org-1", comps)

		require.Error(t, err)
		require.ErrorIs(t, err, pgx.ErrNoRows, "a skip without a readable winner is a store error, not a dedup")
		var conflict *DimensionalReplayConflictError
		require.NotErrorAs(t, err, &conflict)
		require.True(t, tx.rolledBack)
	})
}

// TestStoreDimensionalComponents_ReplayedCorrectionNeverReResolves: replay
// classification happens BEFORE lineage resolution — a deduplicated
// correction keeps its originally accepted verdict and runs no lineage
// count. (The stored-row literal is hand-written for the corrected fixture
// component, independent of the write path.)
func TestStoreDimensionalComponents_ReplayedCorrectionNeverReResolves(t *testing.T) {
	comps := dimensionalFrozenComponents(t)[3:4]
	stored := []any{
		"tenant-frozen", "evt-frozen-1", "comp-co2-unknown", "req-frozen-1", "",
		"emissions.co2e", "gCO2e", nil, nil, nil,
		"estimate", "grid-mix", "factor-lookup", "", "",
		strconv.FormatInt(dimensionalFrozenInstant.Unix(), 10), dimensionalFractionNanos(dimensionalFrozenInstant),
		strconv.FormatInt(dimensionalFrozenInstant.Unix(), 10), dimensionalFractionNanos(dimensionalFrozenInstant),
		"allocation", "", "unknown", "corrected", "comp-co2-prior",
		[]string{"emissions.co2e"},
	}
	lineageCounts := 0
	tx := &policyTxDouble{
		execFn: dimensionalIdentitySkip,
		queryRowFn: func(_ context.Context, sql string, _ ...any) pgx.Row {
			if strings.Contains(sql, "count(*)") {
				lineageCounts++
				return &mockPGXRow{err: errors.New("a deduplicated correction must not re-resolve lineage")}
			}
			return &dimensionalRowFake{row: stored}
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return tx, nil
	}}, newTestLogger(), nil)

	require.NoError(t, store.StoreDimensionalComponents(context.Background(), "org-1", comps),
		"the exact correction replay deduplicates on its stored verdict")

	require.Zero(t, lineageCounts, "replays never re-resolve lineage")
	require.True(t, tx.committed)
}

// --- CM-00-03 correction lineage ---------------------------------------------

// TestStoreDimensionalComponents_CorrectionLineageResolution: a FRESH
// corrected component must reference exactly one stored predecessor in its
// own tenant, org-scoped. Two same-tenant candidates are ambiguous; only
// other-tenant candidates are cross-tenant; none anywhere is missing. Every
// rejection is typed and rolls the batch back — nothing partial stores.
func TestStoreDimensionalComponents_CorrectionLineageResolution(t *testing.T) {
	comps := dimensionalFrozenComponents(t)[3:4]
	cases := []struct {
		name         string
		sameTenant   int64
		otherTenants int64
		wantErr      DimensionalCorrectionTargetReason // "" accepts
		wantMatches  int64
		wantPhrase   string // the stable phrase the typed message uses for the reason
	}{
		{"single same-tenant predecessor resolves", 1, 0, "", 0, ""},
		{"two same-tenant candidates are ambiguous", 2, 0, CorrectionTargetAmbiguous, 2, "is ambiguous"},
		{"only other-tenant candidates are cross-tenant", 0, 3, CorrectionTargetCrossTenant, 3, "never cross tenants"},
		{"no candidates anywhere are missing", 0, 0, CorrectionTargetMissing, 0, "never invent predecessors"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sameArgs, otherArgs []any
			tx := &policyTxDouble{
				execFn: dimensionalFreshInsert,
				queryRowFn: func(_ context.Context, sql string, args ...any) pgx.Row {
					require.Contains(t, sql, "count(*)", "lineage resolution counts candidates")
					if strings.Contains(sql, "tenant_id <> $2") {
						otherArgs = args
						return &mockPGXRow{data: [][]interface{}{{tc.otherTenants}}}
					}
					sameArgs = args
					return &mockPGXRow{data: [][]interface{}{{tc.sameTenant}}}
				},
			}
			store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
				return tx, nil
			}}, newTestLogger(), nil)

			err := store.StoreDimensionalComponents(context.Background(), "org-1", comps)

			scope := []any{"org-1", "tenant-frozen", "comp-co2-prior"}
			if tc.wantErr == "" {
				require.NoError(t, err)
				require.True(t, tx.committed)
				require.False(t, tx.rolledBack)
				require.Equal(t, scope, sameArgs, "the same-tenant count keys org, tenant and referenced component")
				require.Nil(t, otherArgs, "a resolved predecessor never probes other tenants")
				return
			}
			var target *DimensionalCorrectionTargetError
			require.Error(t, err)
			require.ErrorAs(t, err, &target)
			require.Equal(t, tc.wantErr, target.Reason)
			require.Equal(t, tc.wantMatches, target.Matches)
			require.Equal(t, "tenant-frozen", target.TenantID)
			require.Equal(t, "evt-frozen-1", target.EventID)
			require.Equal(t, "comp-co2-unknown", target.ComponentID)
			require.Equal(t, "comp-co2-prior", target.CorrectsComponentID)
			require.Contains(t, err.Error(), tc.wantPhrase, "the message names the lineage failure")
			require.True(t, tx.rolledBack, "an unresolved lineage rolls the whole batch back")
			require.False(t, tx.committed)
			require.Equal(t, scope, sameArgs)
		})
	}
}

// TestKnownRed_ReplayClassifierDetectsSilentDedup: the control variant —
// the pre-CM-00-03 postures this classifier replaces (silent dedup: every
// identity collision accepted; in-place update: the existing row wins)
// both accept a replay whose quantity drifted; the CM-00-03 classifier
// must name the drift instead.
func TestKnownRed_ReplayClassifierDetectsSilentDedup(t *testing.T) {
	incoming := dimensionalCarrierFromComponent(dimensionalFrozenComponents(t)[0])
	stored, err := scanDimensionalCarrier(&dimensionalRowFake{row: dimensionalStoredRowFor("comp-usd-fee",
		ptrString("0.03"), nil, nil, dimensions.PrecisionExact, dimensions.LifecycleProvisional, "", []string{})})
	require.NoError(t, err)
	require.NotNil(t, incoming.quantity)
	require.NotEqual(t, *incoming.quantity, *stored.quantity, "premise: the replayed quantity drifted")

	silentDedup := func(incoming, stored *dimensionalComponentCarrier) string { return "" }
	inPlaceUpdate := func(incoming, stored *dimensionalComponentCarrier) string { return "" }
	require.Empty(t, silentDedup(&incoming, &stored), "premise: the silent-dedup posture accepts the drifted replay")
	require.Empty(t, inPlaceUpdate(&incoming, &stored), "premise: the in-place-update posture accepts the drifted replay")
	require.Equal(t, "quantity", dimensionalCarrierDifference(&incoming, &stored),
		"the CM-00-03 classifier must classify what the broken postures accept")
}

// TestKnownRed_LineageOracleRejectsPermissiveVariant: the control variant —
// a resolver that stores any correction whose reference merely resolves
// SOMEWHERE (or nowhere, trusting a later reconciliation) accepts an orphan
// correction; the CM-00-03 gate must reject it with the typed reason.
func TestKnownRed_LineageOracleRejectsPermissiveVariant(t *testing.T) {
	comps := dimensionalFrozenComponents(t)[3:4]
	tx := &policyTxDouble{
		queryRowFn: func(_ context.Context, sql string, _ ...any) pgx.Row {
			require.Contains(t, sql, "count(*)", "lineage resolution counts candidates")
			return &mockPGXRow{data: [][]interface{}{{int64(0)}}}
		},
	}

	permissive := func(rejection error) error { return nil } // the trust-the-reference posture
	require.NoError(t, permissive(nil), "premise: the permissive resolver stores the orphan correction")

	err := resolveDimensionalCorrectionLineage(context.Background(), tx, "org-1", comps[0])
	var target *DimensionalCorrectionTargetError
	require.Error(t, err)
	require.ErrorAs(t, err, &target)
	require.Equal(t, CorrectionTargetMissing, target.Reason)
	require.EqualValues(t, 0, target.Matches)
}

// TestListDimensionalComponents_RequiresOrgAndTenant: neither id is
// optional; a read without both refuses before anything runs.
func TestListDimensionalComponents_RequiresOrgAndTenant(t *testing.T) {
	var began bool
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		began = true
		return &policyTxDouble{}, nil
	}}, newTestLogger(), nil)

	_, _, err := store.ListDimensionalComponents(context.Background(), "org-1", "", DimensionalComponentFilters{})
	require.Error(t, err)
	require.False(t, began)
}

// dimensionalTenantScopeOracle is the read-scope oracle: a dimensional read
// clause must filter org_id = $1 AND tenant_id = $2 with exactly those bound
// values in the leading positions, and every optional filter must come
// behind them.
func dimensionalTenantScopeOracle(clause string, args []any, orgID, tenantID string) error {
	if len(args) < 2 {
		return fmt.Errorf("read clause binds %d args, want at least the org and tenant scope", len(args))
	}
	if args[0] != orgID || args[1] != tenantID {
		return fmt.Errorf("leading bound args %v/%v are not the org %q and tenant %q scope", args[0], args[1], orgID, tenantID)
	}
	if !strings.Contains(clause, "org_id = $1") || !strings.Contains(clause, "tenant_id = $2") {
		return fmt.Errorf("read clause %q drops the org or tenant predicate", clause)
	}
	return nil
}

// TestListDimensionalComponents_WhereAlwaysScoped: the tenant-scope oracle
// passes the production clause with and without optional filters.
func TestListDimensionalComponents_WhereAlwaysScoped(t *testing.T) {
	var countSQL string
	var countArgs []any
	tx := &policyTxDouble{
		queryRowFn: func(_ context.Context, sql string, args ...any) pgx.Row {
			countSQL, countArgs = sql, args
			return &mockPGXRow{data: [][]interface{}{{int64(6)}}}
		},
		queryFn: func(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
			require.NoError(t, dimensionalTenantScopeOracle(sql, args, "org-1", "tenant-frozen"))
			return &dimensionalRowsFake{}, nil
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return tx, nil
	}}, newTestLogger(), nil)

	filters := DimensionalComponentFilters{RequestID: "req-frozen-1", Meter: "usage.cost"}
	comps, total, err := store.ListDimensionalComponents(context.Background(), "org-1", "tenant-frozen", filters)

	require.NoError(t, err)
	require.EqualValues(t, 6, total)
	require.NotNil(t, comps)
	require.NoError(t, dimensionalTenantScopeOracle(countSQL, countArgs, "org-1", "tenant-frozen"))
	require.Contains(t, countSQL, "org_id = $1 AND tenant_id = $2")
	require.Contains(t, countSQL, "request_id = $3")
	require.Contains(t, countSQL, "meter = $4")
	require.Len(t, countArgs, 4)
}

// TestKnownRed_ScopelessReaderFailsTenantOracle: known-red control — a
// reader that regresses to org-only scoping fails the tenant-scope oracle,
// proving the oracle detects scope removal rather than rubber-stamping.
func TestKnownRed_ScopelessReaderFailsTenantOracle(t *testing.T) {
	err := dimensionalTenantScopeOracle(" WHERE org_id = $1", []any{"org-1"}, "org-1", "tenant-frozen")
	require.Error(t, err, "scope-less clause must fail the tenant-scope oracle")
	require.Error(t, dimensionalTenantScopeOracle(" WHERE tenant_id = $1", []any{"tenant-frozen"}, "org-1", "tenant-frozen"),
		"tenant-only scoping must also fail: the org scope is mandatory")

	// The production builder itself stays green under the same oracle.
	where, args := dimensionalWhere("org-1", "tenant-frozen", DimensionalComponentFilters{})
	require.NoError(t, dimensionalTenantScopeOracle(where, args, "org-1", "tenant-frozen"))
}

// dimensionalRowsFake is a standalone pgx.Rows double for the List scan
// tests. Unlike mockPGXRows it supports *[]string dests (coverage_meters)
// and injectable scan failures (failingScanRows pattern).
type dimensionalRowsFake struct {
	rows    [][]any
	scanErr error
	idx     int
}

func (r *dimensionalRowsFake) Next() bool { r.idx++; return r.idx <= len(r.rows) }
func (r *dimensionalRowsFake) Err() error { return nil }
func (r *dimensionalRowsFake) Close()     {}

func (r *dimensionalRowsFake) CommandTag() pgconn.CommandTag                { return pgconn.NewCommandTag("") }
func (r *dimensionalRowsFake) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *dimensionalRowsFake) Conn() *pgx.Conn                              { return nil }
func (r *dimensionalRowsFake) RawValues() [][]byte                          { return nil }
func (r *dimensionalRowsFake) Values() ([]any, error)                       { return nil, nil }
func (r *dimensionalRowsFake) TypeMap() *pgtype.Map                         { return nil }

func (r *dimensionalRowsFake) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	if r.idx == 0 || r.idx > len(r.rows) {
		return errors.New("no row")
	}
	row := r.rows[r.idx-1]
	if len(dest) != len(row) {
		return fmt.Errorf("scan dests %d != columns %d", len(dest), len(row))
	}
	for i, d := range dest {
		if err := dimensionalScanCell(d, row[i]); err != nil {
			return fmt.Errorf("column %d: %w", i, err)
		}
	}
	return nil
}

// dimensionalScanCell assigns one fake cell to one scan destination, in the
// shapes pgx hands each destination type (raw string/nil, never pointers).
func dimensionalScanCell(dest, cell any) error {
	if dimensionalEnumScan(dest, cell) {
		return nil
	}
	switch d := dest.(type) {
	case *string:
		*d = cell.(string)
	case **string:
		text, _, err := dimensionalCellText(cell)
		if err != nil {
			return err
		}
		*d = text
	case *[]string:
		coverage, err := dimensionalCellCoverage(cell)
		if err != nil {
			return err
		}
		*d = coverage
	case *int64:
		*d = cell.(int64)
	case *int32:
		*d = cell.(int32)
	default:
		return fmt.Errorf("unsupported scan dest %T", dest)
	}
	return nil
}

// dimensionalEnumScan assigns the closed-set enum destinations from their
// raw string cells; it reports whether dest was one of them.
func dimensionalEnumScan(dest, cell any) bool {
	switch d := dest.(type) {
	case *dimensions.Precision:
		*d = dimensions.Precision(cell.(string))
	case *dimensions.Lifecycle:
		*d = dimensions.Lifecycle(cell.(string))
	case *dimensions.Boundary:
		*d = dimensions.Boundary(cell.(string))
	default:
		return false
	}
	return true
}

// dimensionalCellText maps a nullable text cell (nil or string); the bool
// reports presence — an absent cell is (nil, false, nil), never an error.
func dimensionalCellText(cell any) (*string, bool, error) {
	if cell == nil {
		return nil, false, nil
	}
	s, ok := cell.(string)
	if !ok {
		return nil, false, fmt.Errorf("nullable text cell %v is not a string", cell)
	}
	return &s, true, nil
}

// dimensionalCellCoverage maps a nullable coverage cell (nil or []string).
func dimensionalCellCoverage(cell any) ([]string, error) {
	if cell == nil {
		return nil, nil
	}
	m, ok := cell.([]string)
	if !ok {
		return nil, fmt.Errorf("coverage cell %v is not []string", cell)
	}
	return m, nil
}

// dimensionalFrozenInstant is the fake rows' shared instant, deliberately
// non-microsecond-aligned so a truncating carrier cannot pass by accident.
var dimensionalFrozenInstant = time.Date(2026, 11, 24, 10, 15, 30, 123456789, time.UTC)

// dimensionalFakeRow builds one fake result row in the explicit
// dimensionalComponentColumns order (hand-written literals, no fixtures
// shared with the write path). lifecycle/corrects/coverage shape the row's
// correction state so every row this helper builds can itself pass the
// component contract unless a test deliberately corrupts a cell.
func dimensionalFakeRow(quantity, lower, upper *string, precision dimensions.Precision, lifecycle dimensions.Lifecycle, corrects string, coverage []string) []any {
	// Nullable text cells hold nil or the raw string, the shape pgx hands a
	// **string dest (the *string here is the builder's option carrier).
	text := func(s *string) any {
		if s == nil {
			return nil
		}
		return *s
	}
	return []any{
		"tenant-frozen", "evt-frozen-1", "comp-r", "req-frozen-1", "",
		"usage.cost", "USD", text(quantity), text(lower), text(upper),
		"gateway", "resp-body", "provider-report", "", "tariff-2026-11",
		strconv.FormatInt(dimensionalFrozenInstant.Unix(), 10), dimensionalFractionNanos(dimensionalFrozenInstant),
		strconv.FormatInt(dimensionalFrozenInstant.Unix(), 10), dimensionalFractionNanos(dimensionalFrozenInstant),
		"measurement", "", string(precision), string(lifecycle), corrects, coverage,
	}
}

// TestListDimensionalComponents_ScanRoundtripPreservesAbsence: nil
// quantity/bounds read back as nil; canonical text reads back as the exact
// same decimal; empty coverage normalizes to nil. Two rows in one page —
// the absent one first to prove row state does not leak across scans.
func TestListDimensionalComponents_ScanRoundtripPreservesAbsence(t *testing.T) {
	tx := &policyTxDouble{
		queryRowFn: func(context.Context, string, ...any) pgx.Row {
			return &mockPGXRow{data: [][]interface{}{{int64(4)}}}
		},
		queryFn: func(context.Context, string, ...any) (pgx.Rows, error) {
			return &dimensionalRowsFake{rows: [][]any{
				dimensionalFakeRow(nil, nil, nil, dimensions.PrecisionUnknown, dimensions.LifecycleProvisional, "", []string{}),
				dimensionalFakeRow(nil, ptrString("0.4"), ptrString("0.6"), dimensions.PrecisionEstimated, dimensions.LifecycleProvisional, "", nil),
				dimensionalFakeRow(ptrString("0.02"), nil, nil, dimensions.PrecisionExact, dimensions.LifecycleProvisional, "", nil),
				dimensionalFakeRow(nil, nil, nil, dimensions.PrecisionUnknown, dimensions.LifecycleCorrected, "comp-co2-prior", []string{"usage.cost"}),
			}}, nil
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return tx, nil
	}}, newTestLogger(), nil)

	comps, total, err := store.ListDimensionalComponents(context.Background(), "org-1", "tenant-frozen", DimensionalComponentFilters{})

	require.NoError(t, err)
	require.EqualValues(t, 4, total)
	require.Len(t, comps, 4)

	absent, ranged, exact, corrected := comps[0], comps[1], comps[2], comps[3]
	require.Nil(t, absent.Quantity, "unknown stays unknown, never zero")
	require.Nil(t, absent.Bounds)
	require.Nil(t, absent.CoverageMeters, "empty coverage reads back absent")
	require.Equal(t, dimensions.PrecisionUnknown, absent.Precision)
	require.True(t, absent.EventTime.Equal(dimensionalFrozenInstant),
		"the seconds+fraction instant cells reconstruct the exact instant")
	require.True(t, absent.EffectiveTime.Equal(dimensionalFrozenInstant))

	require.Nil(t, ranged.Quantity, "bounds-only stays quantity-absent")
	require.NotNil(t, ranged.Bounds)
	require.NotNil(t, ranged.Bounds.Lower)
	require.Equal(t, "0.4", ranged.Bounds.Lower.String())
	require.Equal(t, "0.6", ranged.Bounds.Upper.String())

	require.NotNil(t, exact.Quantity)
	require.Equal(t, "0.02", exact.Quantity.String(), "canonical text roundtrips exactly")
	require.Nil(t, exact.Bounds)
	require.Equal(t, dimensions.PrecisionExact, exact.Precision)

	require.Equal(t, []string{"usage.cost"}, corrected.CoverageMeters)
	require.Equal(t, "comp-co2-prior", corrected.CorrectsComponentID)
	require.Equal(t, dimensions.LifecycleCorrected, corrected.Lifecycle)
}

// TestListDimensionalComponents_CorruptStoredRowFailsValidation: the
// read-side integrity oracle — a row whose stored fields contradict the
// component contract (unknown precision with a quantity) surfaces as a
// named validation error, never as a plausible component.
func TestListDimensionalComponents_CorruptStoredRowFailsValidation(t *testing.T) {
	tx := &policyTxDouble{
		queryRowFn: func(context.Context, string, ...any) pgx.Row {
			return &mockPGXRow{data: [][]interface{}{{int64(1)}}}
		},
		queryFn: func(context.Context, string, ...any) (pgx.Rows, error) {
			return &dimensionalRowsFake{rows: [][]any{
				dimensionalFakeRow(ptrString("0.02"), nil, nil, dimensions.PrecisionUnknown, dimensions.LifecycleProvisional, "", nil),
			}}, nil
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return tx, nil
	}}, newTestLogger(), nil)

	_, _, err := store.ListDimensionalComponents(context.Background(), "org-1", "tenant-frozen", DimensionalComponentFilters{})

	require.Error(t, err)
	require.Contains(t, err.Error(), "stored row fails the component contract")
	require.True(t, tx.rolledBack)
}

// TestListDimensionalComponents_ScanFailureRollsBack: a row-level scan
// failure aborts the read and rolls the tx back — no partial page.
func TestListDimensionalComponents_ScanFailureRollsBack(t *testing.T) {
	tx := &policyTxDouble{
		queryRowFn: func(context.Context, string, ...any) pgx.Row {
			return &mockPGXRow{data: [][]interface{}{{int64(1)}}}
		},
		queryFn: func(context.Context, string, ...any) (pgx.Rows, error) {
			return &dimensionalRowsFake{
				rows:    [][]any{dimensionalFakeRow(nil, nil, nil, dimensions.PrecisionUnknown, dimensions.LifecycleProvisional, "", nil)},
				scanErr: errors.New("corrupted payload"),
			}, nil
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return tx, nil
	}}, newTestLogger(), nil)

	_, _, err := store.ListDimensionalComponents(context.Background(), "org-1", "tenant-frozen", DimensionalComponentFilters{})

	require.Error(t, err)
	require.Contains(t, err.Error(), "scan dimensional component")
	require.True(t, tx.rolledBack)
}

// TestListDimensionalComponents_EmptyPageIsNonNil: an empty tenant reads
// back as an empty slice, never nil (JSON contract hygiene).
func TestListDimensionalComponents_EmptyPageIsNonNil(t *testing.T) {
	tx := &policyTxDouble{
		queryRowFn: func(context.Context, string, ...any) pgx.Row {
			return &mockPGXRow{data: [][]interface{}{{int64(0)}}}
		},
		queryFn: func(context.Context, string, ...any) (pgx.Rows, error) {
			return &dimensionalRowsFake{}, nil
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		return tx, nil
	}}, newTestLogger(), nil)

	comps, total, err := store.ListDimensionalComponents(context.Background(), "org-1", "tenant-frozen", DimensionalComponentFilters{})

	require.NoError(t, err)
	require.EqualValues(t, 0, total)
	require.NotNil(t, comps)
	require.Empty(t, comps)
}

// TestKnownRed_FloatCarrierFailsCanonicalOracle: known-red control — the
// forbidden float64 carrier survives parsing but fails canonical equality:
// 0.1+0.2 in float64 formats back with the 17th-digit drift, while the
// exact decimal path reads "0.3". This is why ParseDecimal alone is not the
// decimal oracle and why no float ever touches the persistence path.
func TestKnownRed_FloatCarrierFailsCanonicalOracle(t *testing.T) {
	a, b := 0.1, 0.2 // runtime floats: constant folding would keep 0.1+0.2 exact
	floatCarried := strconv.FormatFloat(a+b, 'f', -1, 64)
	require.Equal(t, "0.30000000000000004", floatCarried, "the float carrier drifts at the 17th digit")

	parsed, err := dimensions.ParseDecimal(floatCarried)
	require.NoError(t, err, "parsing alone does not reject a drifted value")

	exactSum, err := dimensions.Add(mustDimensionalDecimal(t, "0.1"), mustDimensionalDecimal(t, "0.2"))
	require.NoError(t, err)
	require.Equal(t, "0.3", exactSum.String())
	require.NotEqual(t, "0.3", parsed.String(),
		"the canonical-equality oracle must reject the float-carried value")
}

// mustDimensionalDecimal parses a literal in tests, failing the test on a
// malformed literal (fixtures never self-compute values).
func mustDimensionalDecimal(t *testing.T, s string) dimensions.Decimal {
	t.Helper()
	d, err := dimensions.ParseDecimal(s)
	require.NoError(t, err)
	return d
}

// ptrString is the fixture helper for nullable text carriers.
func ptrString(s string) *string { return &s }
