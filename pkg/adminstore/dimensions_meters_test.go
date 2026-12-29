package adminstore

// Store coverage without a database (tx double) for the meter registry,
// observation ingest and windowed read of dimensions_meters.go.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

const dimensionalTestOrg = "11111111-1111-1111-1111-111111111111"

func dimensionalEnergyMeter() DimensionalMeter {
	return DimensionalMeter{
		Meter: "energy.grid", Unit: "Wh", Description: "grid energy",
		SourceKind: "telemetry", SourceRef: "node-meter", Boundary: dimensions.BoundaryMeasurement,
	}
}

// meterRow is the latest-version read of one meter, in
// dimensionalMeterLatestSQL column order.
func meterRow(m DimensionalMeter) []any {
	return []any{m.Version, m.Unit, m.Description, m.SourceKind, m.SourceRef, string(m.Boundary)}
}

// meterLatestRow is the latest-version read of one meter as pgx hands it
// back; an err models the no-row / failure verdicts.
type meterLatestRow struct {
	row []any
	err error
}

func (r *meterLatestRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != len(r.row) {
		return fmt.Errorf("meter row scan wants %d destinations, got %d", len(r.row), len(dest))
	}
	for i, d := range dest {
		if v, ok := d.(*int); ok {
			*v = r.row[i].(int)
			continue
		}
		if err := dimensionalScanCell(d, r.row[i]); err != nil {
			return err
		}
	}
	return nil
}

// isMeterRead tells the registry's latest-version read from the component
// reads that share the tx.
func isMeterRead(sql string) bool { return strings.Contains(sql, "FROM dimensional_meters") }

func TestRegisterDimensionalMeter_NewMeterIsVersionOne(t *testing.T) {
	tx := &policyTxDouble{
		queryRowFn: func(_ context.Context, sql string, args ...any) pgx.Row {
			if isMeterRead(sql) {
				require.Equal(t, []any{dimensionalTestOrg, "energy.grid"}, args, "the latest read is org-scoped")
				return &meterLatestRow{err: pgx.ErrNoRows}
			}
			return &mockPGXRow{}
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)

	stored, created, err := store.RegisterDimensionalMeter(context.Background(), dimensionalTestOrg, dimensionalEnergyMeter())

	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 1, stored.Version)
	require.Equal(t, "Wh", stored.Unit, "the unit is carried verbatim")
	inserts, others := partitionDimensionalMetersExecs(tx)
	require.Len(t, inserts, 1)
	require.Empty(t, others, "a first registration is exactly one insert")
	require.Equal(t, []any{dimensionalTestOrg, "energy.grid", 1, "Wh", "grid energy", "telemetry", "node-meter", dimensions.BoundaryMeasurement},
		inserts[0].args, "the insert binds the org scope first and the registry-assigned version")
}

func TestRegisterDimensionalMeter_ExactReplayReturnsStored(t *testing.T) {
	latest := dimensionalEnergyMeter()
	latest.Version = 3
	tx := &policyTxDouble{
		queryRowFn: func(_ context.Context, sql string, _ ...any) pgx.Row {
			return &meterLatestRow{row: meterRow(latest)}
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)

	stored, created, err := store.RegisterDimensionalMeter(context.Background(), dimensionalTestOrg, dimensionalEnergyMeter())

	require.NoError(t, err)
	require.False(t, created, "an identical definition is an idempotent replay")
	require.Equal(t, latest, stored, "the stored row, not the request, is returned")
	inserts, others := partitionDimensionalMetersExecs(tx)
	require.Empty(t, inserts, "a replay inserts nothing")
	require.Empty(t, others, "a replay writes nothing")
	// The exclusions above must not hide the statement count: a replay is
	// the isolation GUC and the lock, nothing more.
	require.Len(t, tx.execs, 2, "a replay executes only the GUC and the advisory lock")
	require.True(t, tx.committed)
}

func TestRegisterDimensionalMeter_ChangedDefinitionAppendsVersion(t *testing.T) {
	latest := dimensionalEnergyMeter()
	latest.Version = 2
	tx := &policyTxDouble{
		queryRowFn: func(_ context.Context, sql string, _ ...any) pgx.Row {
			return &meterLatestRow{row: meterRow(latest)}
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)

	changed := dimensionalEnergyMeter()
	changed.Unit = "kWh"
	stored, created, err := store.RegisterDimensionalMeter(context.Background(), dimensionalTestOrg, changed)

	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 3, stored.Version, "a changed unit is a new version, never a conversion")
	require.Equal(t, "kWh", stored.Unit)
	inserts, others := partitionDimensionalMetersExecs(tx)
	require.Len(t, inserts, 1)
	require.Empty(t, others, "a new version is exactly one insert")
	require.Equal(t, 3, inserts[0].args[2])
}

// sqlCall is one statement a tx double received, in call order across Exec
// and QueryRow.
type sqlCall struct {
	sql  string
	args []any
}

// recordingMeterTx records every statement and answers each row read with
// latest.
func recordingMeterTx(calls *[]sqlCall, latest pgx.Row) *policyTxDouble {
	return &policyTxDouble{
		execFn: func(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
			*calls = append(*calls, sqlCall{sql: sql, args: args})
			return pgconn.NewCommandTag("OK"), nil
		},
		queryRowFn: func(_ context.Context, sql string, args ...any) pgx.Row {
			*calls = append(*calls, sqlCall{sql: sql, args: args})
			return latest
		},
	}
}

// firstSQLCall returns the position of the first recorded statement that
// carries fragment, or -1 when none does.
func firstSQLCall(calls []sqlCall, fragment string) int {
	for i, c := range calls {
		if strings.Contains(c.sql, fragment) {
			return i
		}
	}
	return -1
}

func TestRegisterDimensionalMeter_LocksTheMeterBeforeReadingItsLatestVersion(t *testing.T) {
	var calls []sqlCall
	tx := recordingMeterTx(&calls, &meterLatestRow{err: pgx.ErrNoRows})
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)

	_, created, err := store.RegisterDimensionalMeter(context.Background(), dimensionalTestOrg, dimensionalEnergyMeter())

	require.NoError(t, err)
	require.True(t, created)
	lock := firstSQLCall(calls, "pg_advisory_xact_lock")
	read := firstSQLCall(calls, "FROM dimensional_meters")
	insert := firstSQLCall(calls, "INSERT INTO dimensional_meters")
	require.NotEqual(t, -1, lock, "the (org, meter) advisory lock must be taken")
	require.NotEqual(t, -1, read)
	require.NotEqual(t, -1, insert)
	require.Equal(t, []any{dimensionalTestOrg, "energy.grid"}, calls[lock].args, "the lock is keyed by the org and the meter")
	require.Less(t, lock, read, "the lock must precede the latest-version read, or two first registrations both compute version 1")
	require.Less(t, read, insert)
}

func TestRegisterDimensionalMeter_RefusesBeforeTransaction(t *testing.T) {
	var began bool
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		began = true
		return &policyTxDouble{}, nil
	}}, newTestLogger(), nil)

	_, _, emptyOrg := store.RegisterDimensionalMeter(context.Background(), "", dimensionalEnergyMeter())
	bad := dimensionalEnergyMeter()
	bad.Unit = ""
	_, _, badUnit := store.RegisterDimensionalMeter(context.Background(), dimensionalTestOrg, bad)
	bad = dimensionalEnergyMeter()
	bad.Boundary = "guess"
	_, _, badBoundary := store.RegisterDimensionalMeter(context.Background(), dimensionalTestOrg, bad)
	bad = dimensionalEnergyMeter()
	bad.Unit = " Wh"
	_, _, paddedUnit := store.RegisterDimensionalMeter(context.Background(), dimensionalTestOrg, bad)

	require.Error(t, emptyOrg)
	require.Error(t, badUnit)
	require.Error(t, badBoundary)
	require.Error(t, paddedUnit, "a padded unit could only ever be replayed by the same typo")
	require.False(t, began, "an invalid registration never opens a transaction")
}

func TestListDimensionalMeters_ReadsOnlyTheOrgScope(t *testing.T) {
	tx := &policyTxDouble{
		queryFn: func(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
			require.Contains(t, sql, "WHERE org_id = $1")
			require.Equal(t, []any{dimensionalTestOrg}, args)
			return &dimensionalRowsFake{}, nil
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)

	meters, err := store.ListDimensionalMeters(context.Background(), dimensionalTestOrg)

	require.NoError(t, err)
	require.NotNil(t, meters)
	require.Empty(t, meters)
}

// partitionDimensionalMetersExecs returns the registry INSERTs recorded by
// the tx double and every other statement except the two the store declares
// without writing data, the isolation GUC and the advisory lock. The second
// slice is what a "writes nothing" assertion has to see empty.
func partitionDimensionalMetersExecs(tx *policyTxDouble) (inserts, others []policyExecRecord) {
	for _, e := range tx.execs {
		switch {
		case e.sql == dimensionaIsolationExec || strings.Contains(e.sql, "pg_advisory_xact_lock"):
		case strings.Contains(e.sql, "INSERT INTO dimensional_meters"):
			inserts = append(inserts, e)
		default:
			others = append(others, e)
		}
	}
	return inserts, others
}

// meterUnits serves the registry's latest-version read for the frozen
// fixture meters; lineageRow serves the corrected fixture component's
// candidate read.
func meterUnits(t *testing.T, lookups *[]string) func(context.Context, string, ...any) pgx.Row {
	t.Helper()
	return func(_ context.Context, sql string, args ...any) pgx.Row {
		switch {
		case isMeterRead(sql):
			require.Equal(t, dimensionalTestOrg, args[0], "the unit gate reads inside the org scope")
			*lookups = append(*lookups, args[1].(string))
			unit := map[string]string{
				"usage.cost": "USD", "usage.credits": "credits", "energy.grid": "Wh", "emissions.co2e": "gCO2e",
			}[args[1].(string)]
			return &meterLatestRow{row: []any{1, unit, "", "", "", "measurement"}}
		case strings.Contains(sql, "count(*), min(event_id)"):
			return &mockPGXRow{data: [][]interface{}{{int64(1), "evt-frozen-0", "emissions.co2e", "gCO2e"}}}
		}
		return &mockPGXRow{err: errors.New("unexpected read: " + sql)}
	}
}

func TestIngestDimensionalObservations_FreshDeliveryStoresEveryComponent(t *testing.T) {
	var lookups []string
	tx := &policyTxDouble{execFn: dimensionalFreshInsert, queryRowFn: meterUnits(t, &lookups)}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)

	result, err := store.IngestDimensionalObservations(context.Background(), dimensionalTestOrg, dimensionalFrozenComponents(t))

	require.NoError(t, err)
	require.Equal(t, DimensionalIngestResult{Received: 6, Stored: 6, Deduplicated: 0}, result)
	require.Equal(t, []string{"usage.cost", "usage.credits", "energy.grid", "emissions.co2e"}, lookups,
		"each meter is read once per delivery, in first-occurrence order")
	inserts, _ := partitionDimensionalExecs(tx)
	require.Len(t, inserts, 6)
	require.Nil(t, inserts[3].args[8], "the unknown component binds a NULL quantity, never zero")
	require.True(t, tx.committed)
}

func TestIngestDimensionalObservations_ExactReplayDedupsWithoutRegating(t *testing.T) {
	var lookups []string
	// The stored winner carries a unit the registry no longer serves: a
	// replay is classified against the stored row and never re-gated.
	stored := dimensionalStoredRowFor("comp-usd-fee", ptrString("0.02"), nil, nil,
		dimensions.PrecisionExact, dimensions.LifecycleProvisional, "", []string{}, "")
	tx := &policyTxDouble{
		execFn: dimensionalIdentitySkip,
		queryRowFn: func(_ context.Context, sql string, _ ...any) pgx.Row {
			if isMeterRead(sql) {
				lookups = append(lookups, "regated")
			}
			return &dimensionalRowFake{row: stored}
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)

	result, err := store.IngestDimensionalObservations(context.Background(), dimensionalTestOrg, dimensionalFrozenComponents(t)[:1])

	require.NoError(t, err)
	require.Equal(t, DimensionalIngestResult{Received: 1, Stored: 0, Deduplicated: 1}, result)
	require.Empty(t, lookups, "an exact replay is not re-gated against the registry")
	_, writes := partitionDimensionalExecs(tx)
	require.Empty(t, writes, "a deduplicated replay writes nothing")
}

func TestIngestDimensionalObservations_ConflictingReplayIsTypedAndPersistsNothing(t *testing.T) {
	altered := dimensionalStoredRowFor("comp-usd-fee", ptrString("0.03"), nil, nil,
		dimensions.PrecisionExact, dimensions.LifecycleProvisional, "", []string{}, "")
	tx := &policyTxDouble{
		execFn: dimensionalIdentitySkip,
		queryRowFn: func(_ context.Context, _ string, _ ...any) pgx.Row {
			return &dimensionalRowFake{row: altered}
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)

	result, err := store.IngestDimensionalObservations(context.Background(), dimensionalTestOrg, dimensionalFrozenComponents(t)[:1])

	require.Error(t, err)
	var conflict *DimensionalReplayConflictError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "quantity", conflict.Field)
	require.Equal(t, DimensionalIngestResult{}, result, "a refused delivery reports no partial counts")
	require.True(t, tx.rolledBack)
	require.False(t, tx.committed)
}

func TestIngestDimensionalObservations_UnitMismatchRollsBack(t *testing.T) {
	tx := &policyTxDouble{
		execFn: dimensionalFreshInsert,
		queryRowFn: func(_ context.Context, sql string, _ ...any) pgx.Row {
			require.True(t, isMeterRead(sql), "the first component is a fresh admission, so the registry is read")
			return &meterLatestRow{row: []any{1, "EUR", "", "", "", "measurement"}}
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)

	result, err := store.IngestDimensionalObservations(context.Background(), dimensionalTestOrg, dimensionalFrozenComponents(t))

	require.Error(t, err)
	var unit *DimensionalMeterUnitError
	require.ErrorAs(t, err, &unit)
	require.Equal(t, DimensionalMeterUnitError{Meter: "usage.cost", Unit: "USD", RegisteredUnit: "EUR"}, *unit)
	require.Contains(t, err.Error(), "units are never converted")
	require.Equal(t, DimensionalIngestResult{}, result)
	require.True(t, tx.rolledBack, "the already-inserted row is rolled back with the delivery")
}

func TestIngestDimensionalObservations_UnregisteredMeterRefused(t *testing.T) {
	tx := &policyTxDouble{
		execFn:     dimensionalFreshInsert,
		queryRowFn: func(_ context.Context, _ string, _ ...any) pgx.Row { return &meterLatestRow{err: pgx.ErrNoRows} },
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)

	_, err := store.IngestDimensionalObservations(context.Background(), dimensionalTestOrg, dimensionalFrozenComponents(t)[:1])

	require.Error(t, err)
	var unit *DimensionalMeterUnitError
	require.ErrorAs(t, err, &unit)
	require.Empty(t, unit.RegisteredUnit)
	require.Contains(t, err.Error(), "not registered")
	require.True(t, tx.rolledBack)
}

func TestIngestDimensionalObservations_RefusesBeforeTransaction(t *testing.T) {
	var began bool
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		began = true
		return &policyTxDouble{}, nil
	}}, newTestLogger(), nil)
	malformed := dimensionalFrozenComponents(t)[:1]
	malformed[0].Quantity = nil

	_, emptyOrg := store.IngestDimensionalObservations(context.Background(), "", nil)
	_, bad := store.IngestDimensionalObservations(context.Background(), dimensionalTestOrg, malformed)

	require.Error(t, emptyOrg)
	require.Error(t, bad)
	require.False(t, began)
}

func TestQueryDimensionalComponents_WindowIsHalfOpenAndScoped(t *testing.T) {
	var countSQL, listSQL string
	var countArgs, listArgs []any
	tx := &policyTxDouble{
		queryRowFn: func(_ context.Context, sql string, args ...any) pgx.Row {
			countSQL, countArgs = sql, args
			return &mockPGXRow{data: [][]interface{}{{int64(0)}}}
		},
		queryFn: func(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
			listSQL, listArgs = sql, args
			return &dimensionalRowsFake{}, nil
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)
	from := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	to := from.Add(24 * time.Hour)

	components, total, err := store.QueryDimensionalComponents(context.Background(), dimensionalTestOrg,
		DimensionalComponentQuery{TenantID: "team-a", RequestID: "req-1", From: from, To: to, PageFilter: NewPageFilter(2, 50)})

	require.NoError(t, err)
	require.Zero(t, total)
	require.NotNil(t, components)
	require.NoError(t, dimensionalTenantScopeOracle(countSQL, countArgs, dimensionalTestOrg, "team-a"))
	require.Contains(t, countSQL, "request_id = $3")
	require.Contains(t, countSQL, "(event_time_unix_i, event_time_nanos) >= ($4::bigint, $5::int)",
		"the window seeks the leakproof int64 carrier, not the numeric column the RLS barrier demotes to a filter")
	require.Contains(t, countSQL, "(event_time_unix_i, event_time_nanos) < ($6::bigint, $7::int)",
		"the window is half-open: an event exactly at `to` is excluded")
	require.NotContains(t, countSQL, "<=")
	require.NotContains(t, countSQL, "(event_time_unix, event_time_nanos)",
		"known-red control: the non-leakproof numeric row compare must never come back")
	wantBounds := []any{from.Unix(), int32(0), to.Unix(), int32(0)}
	require.Equal(t, wantBounds, countArgs[3:7], "the bounds bind the exact instant carrier")
	require.Equal(t, []any{50, 50}, listArgs[len(listArgs)-2:], "LIMIT/OFFSET follow the bound filters")
	require.Contains(t, listSQL, "(event_time_unix_i, event_time_nanos) < ($6::bigint, $7::int)",
		"the page query carries the same half-open window as the count")
	assert.Equal(t, countArgs, listArgs[:len(listArgs)-2])
}

// TestQueryDimensionalComponents_ExternalIDFilterIsBoundBehindTheScope: the
// read behind GET /dimensions/components selects the rows a CSV import
// filed under one external ID with a bound placeholder behind the mandatory
// org and tenant scope; an absent filter adds no predicate.
func TestQueryDimensionalComponents_ExternalIDFilterIsBoundBehindTheScope(t *testing.T) {
	var countSQL, listSQL string
	var countArgs, listArgs []any
	tx := &policyTxDouble{
		queryRowFn: func(_ context.Context, sql string, args ...any) pgx.Row {
			countSQL, countArgs = sql, args
			return &mockPGXRow{data: [][]interface{}{{int64(0)}}}
		},
		queryFn: func(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
			listSQL, listArgs = sql, args
			return &dimensionalRowsFake{}, nil
		},
	}
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil)

	_, _, err := store.QueryDimensionalComponents(context.Background(), dimensionalTestOrg,
		DimensionalComponentQuery{TenantID: "team-a", RequestID: "req-1", CSVExternalID: "csv-ext-41"})

	require.NoError(t, err)
	require.NoError(t, dimensionalTenantScopeOracle(countSQL, countArgs, dimensionalTestOrg, "team-a"))
	require.Contains(t, countSQL, "request_id = $3")
	require.Contains(t, countSQL, "csv_external_id = $4")
	require.Equal(t, []any{dimensionalTestOrg, "team-a", "req-1", "csv-ext-41"}, countArgs)
	require.Contains(t, listSQL, "csv_external_id = $4", "the page query carries the same filter as the count")
	require.Equal(t, []any{dimensionalTestOrg, "team-a", "req-1", "csv-ext-41", 50, 0}, listArgs,
		"LIMIT/OFFSET follow the bound filters")

	where, args, err := dimensionalWindowWhere(dimensionalTestOrg, DimensionalComponentQuery{TenantID: "team-a"})
	require.NoError(t, err)
	require.NotContains(t, where, "csv_external_id")
	require.Len(t, args, 2)
}

func TestQueryDimensionalComponents_RejectsEmptyWindowBeforeTransaction(t *testing.T) {
	var began bool
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		began = true
		return &policyTxDouble{}, nil
	}}, newTestLogger(), nil)
	at := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)

	_, _, noTenant := store.QueryDimensionalComponents(context.Background(), dimensionalTestOrg, DimensionalComponentQuery{})
	_, _, empty := store.QueryDimensionalComponents(context.Background(), dimensionalTestOrg,
		DimensionalComponentQuery{TenantID: "team-a", From: at, To: at})
	_, _, inverted := store.QueryDimensionalComponents(context.Background(), dimensionalTestOrg,
		DimensionalComponentQuery{TenantID: "team-a", From: at.Add(time.Hour), To: at})

	require.Error(t, noTenant)
	var refused *DimensionalWindowError
	require.NotErrorAs(t, noTenant, &refused, "a missing scope is a server-side contract breach, not a client window")
	for _, err := range []error{empty, inverted} {
		require.ErrorAs(t, err, &refused, "an empty or inverted window is the typed refusal a caller can answer 400")
		require.Contains(t, err.Error(), "must be before to")
	}
	require.Equal(t, at.Add(time.Hour), refused.From)
	require.Equal(t, at, refused.To)
	require.False(t, began)
}

// TestQueryDimensionalComponents_RefusesPreFloorWindowBound: an instant
// below the int64 window-second floor carries no event_time_unix_i carrier
// (its stored rows have a NULL carrier and no int64-bounded window can
// address them), so the bound is refused before the snapshot opens — the
// convention the dimensional report path applies. The wire can never
// produce such an instant (RFC3339 years all fit int64); this is the net for
// programmatic callers.
func TestQueryDimensionalComponents_RefusesPreFloorWindowBound(t *testing.T) {
	var began bool
	store := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		began = true
		return &policyTxDouble{}, nil
	}}, newTestLogger(), nil)
	preFloor := dimensionalSecondFloor.Add(-time.Second)
	at := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)

	_, _, fromRefused := store.QueryDimensionalComponents(context.Background(), dimensionalTestOrg,
		DimensionalComponentQuery{TenantID: "team-a", From: preFloor, To: at})
	_, _, toRefused := store.QueryDimensionalComponents(context.Background(), dimensionalTestOrg,
		DimensionalComponentQuery{TenantID: "team-a", To: preFloor})

	for _, err := range []error{fromRefused, toRefused} {
		require.ErrorContains(t, err, "below the int64 window-second floor")
		var empty *DimensionalWindowError
		require.NotErrorAs(t, err, &empty, "the carrier range is a binding refusal, not the empty-window contract")
	}
	require.False(t, began)
}

// TestDimensionalWindowWhere_BindsCarrierBounds: each set bound binds as the
// (int64 second, int nanos) carrier pair the window index seeks, keeping the
// report path's arg order; an open bound adds no window predicate and a
// pre-floor bound is refused.
func TestDimensionalWindowWhere_BindsCarrierBounds(t *testing.T) {
	from := time.Date(2026, 11, 24, 3, 4, 5, 123456789, time.UTC)
	to := from.Add(time.Second)

	where, args, err := dimensionalWindowWhere(dimensionalTestOrg,
		DimensionalComponentQuery{TenantID: "team-a", From: from, To: to})
	require.NoError(t, err)
	require.Contains(t, where, "(event_time_unix_i, event_time_nanos) >= ($3::bigint, $4::int)")
	require.Contains(t, where, "(event_time_unix_i, event_time_nanos) < ($5::bigint, $6::int)")
	require.Equal(t, []any{dimensionalTestOrg, "team-a", from.Unix(), int32(123456789), to.Unix(), int32(123456789)}, args)

	_, _, preFloor := dimensionalWindowWhere(dimensionalTestOrg,
		DimensionalComponentQuery{TenantID: "team-a", From: dimensionalSecondFloor.Add(-time.Second)})
	require.ErrorContains(t, preFloor, "below the int64 window-second floor")

	where, args, err = dimensionalWindowWhere(dimensionalTestOrg, DimensionalComponentQuery{TenantID: "team-a"})
	require.NoError(t, err)
	require.NotContains(t, where, "event_time_unix_i", "an open bound adds no window predicate")
	require.Len(t, args, 2)
}
