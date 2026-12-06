package adminstore

// Database-gated coverage for the meter registry, the observation ingest and
// the windowed read of dimensions_meters.go: skipped in -short and serialized
// on the package mutex (openAdminTestPool). Row counts come from SQL oracles
// that bypass the store, which counts real rows only because the stand's
// login bypasses RLS.

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/stretchr/testify/require"
)

// meterRegistryCount is the SQL oracle for one org's registry rows.
func meterRegistryCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM dimensional_meters WHERE org_id = $1::uuid`, orgID).Scan(&n))
	return n
}

type dimensionalMeterSQLRow struct {
	OrgID       string
	Meter       string
	Version     int
	Unit        string
	Description string
	SourceKind  string
	SourceRef   string
	Boundary    string
	CreatedAt   time.Time
}

func dimensionalMeterRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID, meter string) []dimensionalMeterSQLRow {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT org_id::text, meter, version, unit, description,
		source_kind, source_ref, boundary, created_at
		FROM dimensional_meters WHERE org_id = $1::uuid AND meter = $2 ORDER BY version`, orgID, meter)
	require.NoError(t, err)
	defer rows.Close()

	var stored []dimensionalMeterSQLRow
	for rows.Next() {
		var row dimensionalMeterSQLRow
		require.NoError(t, rows.Scan(&row.OrgID, &row.Meter, &row.Version, &row.Unit,
			&row.Description, &row.SourceKind, &row.SourceRef, &row.Boundary, &row.CreatedAt))
		stored = append(stored, row)
	}
	require.NoError(t, rows.Err())
	return stored
}

func assertDimensionalMeterRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID, meter string, expected []dimensionalMeterSQLRow) {
	t.Helper()
	got := dimensionalMeterRows(t, ctx, pool, orgID, meter)
	require.Equal(t, expected, got, "raw SQL must observe every literal persisted field and creation time")
	require.EqualValues(t, len(expected), meterRegistryCount(t, ctx, pool, orgID), "the org has exactly the expected number of registry versions")
}

func TestDimensionalMeters_RegistrySQLRowsAreAppendOnlyAndOrgScoped_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore disposable database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx := context.Background()
	orgA, orgB := dimensionalTestOrgs(t, ctx, pool)
	const meter = "usage.shared"
	aFirst := DimensionalMeter{
		Meter: meter, Unit: "events", Description: "literal org A original",
		SourceKind: "telemetry", SourceRef: "node-a-counter", Boundary: dimensions.BoundaryMeasurement,
	}
	aSecond := DimensionalMeter{
		Meter: meter, Unit: "kilo-events", Description: "literal org A revised",
		SourceKind: "batch", SourceRef: "archive-a-rollup", Boundary: dimensions.BoundaryAllocation,
	}
	bFirst := DimensionalMeter{
		Meter: meter, Unit: "EUR", Description: "literal org B independent",
		SourceKind: "billing", SourceRef: "invoice-b-net", Boundary: dimensions.BoundaryMeasurement,
	}

	first, created, err := store.RegisterDimensionalMeter(ctx, orgA, aFirst)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 1, first.Version)
	aRows := []dimensionalMeterSQLRow{{
		OrgID: orgA, Meter: meter, Version: 1, Unit: "events", Description: "literal org A original",
		SourceKind: "telemetry", SourceRef: "node-a-counter", Boundary: "measurement",
	}}
	aStored := dimensionalMeterRows(t, ctx, pool, orgA, meter)
	require.Len(t, aStored, 1, "the first registration persisted exactly one raw SQL row")
	aRows[0].CreatedAt = aStored[0].CreatedAt
	require.False(t, aRows[0].CreatedAt.IsZero(), "the persisted creation time is observed from the independent SQL path")
	assertDimensionalMeterRows(t, ctx, pool, orgA, meter, aRows)
	firstSnapshot := append([]dimensionalMeterSQLRow(nil), aRows...)

	replay, created, err := store.RegisterDimensionalMeter(ctx, orgA, aFirst)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first, replay)
	assertDimensionalMeterRows(t, ctx, pool, orgA, meter, aRows)
	require.Equal(t, firstSnapshot, aRows, "replay must not alter the captured original row")

	second, created, err := store.RegisterDimensionalMeter(ctx, orgA, aSecond)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 2, second.Version)
	aRows = append(aRows, dimensionalMeterSQLRow{
		OrgID: orgA, Meter: meter, Version: 2, Unit: "kilo-events", Description: "literal org A revised",
		SourceKind: "batch", SourceRef: "archive-a-rollup", Boundary: "allocation",
	})
	aStored = dimensionalMeterRows(t, ctx, pool, orgA, meter)
	require.Len(t, aStored, 2, "the changed definition appended exactly one raw SQL row")
	aRows[1].CreatedAt = aStored[1].CreatedAt
	require.False(t, aRows[1].CreatedAt.IsZero())
	assertDimensionalMeterRows(t, ctx, pool, orgA, meter, aRows)
	require.Equal(t, firstSnapshot[0], aRows[0], "appending version 2 must leave all version-1 fields and creation time unchanged")

	replay, created, err = store.RegisterDimensionalMeter(ctx, orgA, aSecond)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, second, replay)
	assertDimensionalMeterRows(t, ctx, pool, orgA, meter, aRows)
	require.Equal(t, firstSnapshot[0], dimensionalMeterRows(t, ctx, pool, orgA, meter)[0], "replaying version 2 must not rewrite version 1")

	bFirstStored, created, err := store.RegisterDimensionalMeter(ctx, orgB, bFirst)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 1, bFirstStored.Version, "the same meter name starts at version 1 in a different org")
	bRows := []dimensionalMeterSQLRow{{
		OrgID: orgB, Meter: meter, Version: 1, Unit: "EUR", Description: "literal org B independent",
		SourceKind: "billing", SourceRef: "invoice-b-net", Boundary: "measurement",
	}}
	bStored := dimensionalMeterRows(t, ctx, pool, orgB, meter)
	require.Len(t, bStored, 1, "org B registration persisted one independent raw SQL row")
	bRows[0].CreatedAt = bStored[0].CreatedAt
	require.False(t, bRows[0].CreatedAt.IsZero())
	assertDimensionalMeterRows(t, ctx, pool, orgB, meter, bRows)
	require.Equal(t, aRows, dimensionalMeterRows(t, ctx, pool, orgA, meter), "org B registration must not change org A rows")

	bReplay, created, err := store.RegisterDimensionalMeter(ctx, orgB, bFirst)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, bFirstStored, bReplay)
	assertDimensionalMeterRows(t, ctx, pool, orgA, meter, aRows)
	assertDimensionalMeterRows(t, ctx, pool, orgB, meter, bRows)

	visibleA, err := store.ListDimensionalMeters(ctx, orgA)
	require.NoError(t, err)
	require.Len(t, visibleA, 2, "org A positive visibility control reads both stored versions")
	require.Equal(t, []string{"events", "kilo-events"}, []string{visibleA[0].Unit, visibleA[1].Unit})
	visibleB, err := store.ListDimensionalMeters(ctx, orgB)
	require.NoError(t, err)
	require.Len(t, visibleB, 1, "org B positive visibility control reads its conflicting definition")
	require.Equal(t, "EUR", visibleB[0].Unit)

	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer func() {
		_, _ = conn.Exec(context.Background(), "RESET ROLE")
		_, _ = conn.Exec(context.Background(), "SELECT set_config('app.current_org', '', false)")
		conn.Release()
	}()
	require.NoError(t, withYabaninAppRole(t, ctx, conn))
	for _, scoped := range []struct {
		orgID   string
		foreign string
		count   int64
	}{{orgA, orgB, 2}, {orgB, orgA, 1}} {
		_, err = conn.Exec(ctx, "SELECT set_config('app.current_org', $1, false)", scoped.orgID)
		require.NoError(t, err)
		var seen int64
		require.NoError(t, conn.QueryRow(ctx,
			`SELECT count(*) FROM dimensional_meters WHERE org_id = $1::uuid AND meter = $2`, scoped.orgID, meter).Scan(&seen))
		require.Equal(t, scoped.count, seen, "application-role scoped positive visibility for org %s", scoped.orgID)
		require.NoError(t, conn.QueryRow(ctx,
			`SELECT count(*) FROM dimensional_meters WHERE org_id = $1::uuid AND meter = $2`, scoped.foreign, meter).Scan(&seen))
		require.Zero(t, seen, "application role scoped to %s cannot see org %s", scoped.orgID, scoped.foreign)
	}
}

// registerFrozenMeters registers the four frozen-fixture meters of one org.
func registerFrozenMeters(t *testing.T, store *Store, orgID string) {
	t.Helper()
	for _, m := range []DimensionalMeter{
		{Meter: "usage.cost", Unit: "USD", SourceKind: "gateway", SourceRef: "resp-body", Boundary: dimensions.BoundaryMeasurement},
		{Meter: "usage.credits", Unit: "credits", SourceKind: "internal", SourceRef: "credit-ledger", Boundary: dimensions.BoundaryMeasurement},
		{Meter: "energy.grid", Unit: "Wh", SourceKind: "estimate", SourceRef: "cpu-seconds", Boundary: dimensions.BoundaryAllocation},
		{Meter: "emissions.co2e", Unit: "gCO2e", SourceKind: "estimate", SourceRef: "grid-mix", Boundary: dimensions.BoundaryAllocation},
	} {
		_, created, err := store.RegisterDimensionalMeter(context.Background(), orgID, m)
		require.NoError(t, err)
		require.True(t, created)
	}
}

func TestDimensionalMeters_RegistryIsAppendOnlyAndOrgScoped_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx := context.Background()
	orgA, orgB := dimensionalTestOrgs(t, ctx, pool)
	energy := DimensionalMeter{Meter: "energy.grid", Unit: "Wh", SourceKind: "telemetry", SourceRef: "node-meter", Boundary: dimensions.BoundaryMeasurement}

	first, created, err := store.RegisterDimensionalMeter(ctx, orgA, energy)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 1, first.Version)

	replay, created, err := store.RegisterDimensionalMeter(ctx, orgA, energy)
	require.NoError(t, err)
	require.False(t, created, "an exact replay returns the stored row")
	require.Equal(t, first, replay)
	require.EqualValues(t, 1, meterRegistryCount(t, ctx, pool, orgA), "a replay writes nothing")

	changed := energy
	changed.Unit = "kWh"
	second, created, err := store.RegisterDimensionalMeter(ctx, orgA, changed)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 2, second.Version, "a changed unit appends a version; it never converts")
	require.Equal(t, "Wh", first.Unit, "the earlier version keeps its unit")

	meters, err := store.ListDimensionalMeters(ctx, orgA)
	require.NoError(t, err)
	require.Len(t, meters, 2)
	require.Equal(t, "Wh", meters[0].Unit)
	require.Equal(t, 1, meters[0].Version)
	require.Equal(t, "kWh", meters[1].Unit)

	foreign, err := store.ListDimensionalMeters(ctx, orgB)
	require.NoError(t, err)
	require.Empty(t, foreign, "another organization's registry is invisible")
	require.Zero(t, meterRegistryCount(t, ctx, pool, orgB))
}

func TestIngestDimensionalObservations_DedupConflictAndUnitGate_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx := context.Background()
	orgA, _ := dimensionalTestOrgs(t, ctx, pool)
	const tenant = "tenant-frozen"
	registerFrozenMeters(t, store, orgA)
	dimensionalSeedPredecessor(t, ctx, pool, orgA, tenant)

	result, err := store.IngestDimensionalObservations(ctx, orgA, dimensionalFrozenComponents(t))
	require.NoError(t, err)
	require.Equal(t, DimensionalIngestResult{Received: 6, Stored: 6}, result)
	require.EqualValues(t, 7, dimensionalCount(t, ctx, pool, orgA, tenant), "six rows plus the seeded predecessor")

	replay, err := store.IngestDimensionalObservations(ctx, orgA, dimensionalFrozenComponents(t))
	require.NoError(t, err)
	require.Equal(t, DimensionalIngestResult{Received: 6, Deduplicated: 6}, replay, "an exact replay deduplicates")
	require.EqualValues(t, 7, dimensionalCount(t, ctx, pool, orgA, tenant), "the replay adds nothing")

	altered := dimensionalFrozenComponents(t)[:1]
	changed := mustDimensionalDecimal(t, "0.03")
	altered[0].Quantity = &changed
	_, err = store.IngestDimensionalObservations(ctx, orgA, altered)
	var conflict *DimensionalReplayConflictError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "quantity", conflict.Field)
	require.EqualValues(t, 7, dimensionalCount(t, ctx, pool, orgA, tenant), "a conflicting replay persists nothing")

	var carrier *string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT quantity_text FROM dimensional_components
		 WHERE org_id = $1::uuid AND tenant_id = $2 AND component_id = 'comp-co2-unknown'`,
		orgA, tenant).Scan(&carrier))
	require.Nil(t, carrier, "an unknown observation is SQL NULL through the ingest path, never zero")
}

func TestIngestDimensionalObservations_UnitGateRefusesFreshRows_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx := context.Background()
	orgA, _ := dimensionalTestOrgs(t, ctx, pool)
	const tenant = "tenant-frozen"
	registerFrozenMeters(t, store, orgA)

	// A batch whose first row is admissible and whose second row carries a
	// unit the meter never registered: the refusal rolls the first row back.
	batch := dimensionalFrozenComponents(t)[:2]
	batch[1].Unit = "kWh"
	_, err := store.IngestDimensionalObservations(ctx, orgA, batch)
	var unit *DimensionalMeterUnitError
	require.ErrorAs(t, err, &unit)
	require.Equal(t, DimensionalMeterUnitError{Meter: "usage.credits", Unit: "kWh", RegisteredUnit: "credits"}, *unit)
	require.Zero(t, dimensionalCount(t, ctx, pool, orgA, tenant), "the admissible row rolled back with the refused one")

	unregistered := dimensionalFrozenComponents(t)[:1]
	unregistered[0].Meter = "water.usage"
	_, err = store.IngestDimensionalObservations(ctx, orgA, unregistered)
	require.ErrorAs(t, err, &unit)
	require.Empty(t, unit.RegisteredUnit, "an unregistered meter is refused, never auto-registered")
	require.Zero(t, dimensionalCount(t, ctx, pool, orgA, tenant))
}

func TestIngestDimensionalObservations_OlderVersionReplayStillDedups_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx := context.Background()
	orgA, _ := dimensionalTestOrgs(t, ctx, pool)
	const tenant = "tenant-frozen"
	registerFrozenMeters(t, store, orgA)
	dimensionalSeedPredecessor(t, ctx, pool, orgA, tenant)
	fixture := dimensionalFrozenComponents(t)
	_, err := store.IngestDimensionalObservations(ctx, orgA, fixture)
	require.NoError(t, err)

	// The meter's unit changes after admission: the stored Wh observations
	// keep their meaning, and their exact replay is still a dedup.
	_, _, err = store.RegisterDimensionalMeter(ctx, orgA, DimensionalMeter{
		Meter: "energy.grid", Unit: "kWh", SourceKind: "estimate", SourceRef: "cpu-seconds", Boundary: dimensions.BoundaryAllocation})
	require.NoError(t, err)
	result, err := store.IngestDimensionalObservations(ctx, orgA, fixture)
	require.NoError(t, err, "a replay is classified against its stored row, never re-gated")
	require.Equal(t, DimensionalIngestResult{Received: 6, Deduplicated: 6}, result)
	require.EqualValues(t, 7, dimensionalCount(t, ctx, pool, orgA, tenant))

	// A FRESH old-unit observation of the same meter is refused.
	fresh := dimensionalFrozenComponents(t)[4:5]
	fresh[0].EventID, fresh[0].RequestID = "evt-old-unit", "req-old-unit"
	_, err = store.IngestDimensionalObservations(ctx, orgA, fresh)
	var unit *DimensionalMeterUnitError
	require.ErrorAs(t, err, &unit)
	require.Equal(t, "kWh", unit.RegisteredUnit)
	require.EqualValues(t, 7, dimensionalCount(t, ctx, pool, orgA, tenant))
}

func TestQueryDimensionalComponents_HalfOpenWindow_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx := context.Background()
	orgA, orgB := dimensionalTestOrgs(t, ctx, pool)
	const tenant = "tenant-frozen"
	registerFrozenMeters(t, store, orgA)
	dimensionalSeedPredecessor(t, ctx, pool, orgA, tenant)
	_, err := store.IngestDimensionalObservations(ctx, orgA, dimensionalFrozenComponents(t))
	require.NoError(t, err)

	// A second tenant of the same org holds rows at the same instant: only
	// the tenant filter keeps them out of the frozen tenant's window.
	const canary = "tenant-canary"
	canaryBatch := dimensionalFrozenComponents(t)[:3]
	for i := range canaryBatch {
		canaryBatch[i].TenantID = canary
	}
	_, err = store.IngestDimensionalObservations(ctx, orgA, canaryBatch)
	require.NoError(t, err)
	require.EqualValues(t, 3, dimensionalCount(t, ctx, pool, orgA, canary), "the canary rows exist, so their absence below is the store's doing")

	event := dimensionalFrozenInstant
	total := func(q DimensionalComponentQuery) int64 {
		t.Helper()
		_, n, err := store.QueryDimensionalComponents(ctx, orgA, q)
		require.NoError(t, err)
		return n
	}
	window := func(from, to time.Time) DimensionalComponentQuery {
		return DimensionalComponentQuery{TenantID: tenant, From: from, To: to}
	}
	// The seeded predecessor shares the fixture instant, so the instant
	// window holds all seven rows; every neighbor window is empty.
	require.EqualValues(t, 7, total(window(event, event.Add(time.Nanosecond))), "the [event, event+1ns) window holds exactly the rows at that instant")
	require.EqualValues(t, 7, total(window(event.Add(-time.Nanosecond), event.Add(time.Nanosecond))))
	require.Zero(t, total(window(event.Add(time.Nanosecond), event.Add(time.Second))), "the fixture instant is excluded one nanosecond past it")
	require.Zero(t, total(window(event.Add(-time.Hour), event)), "the upper bound is exclusive: an event exactly at the upper bound is out")
	scoped := DimensionalComponentQuery{TenantID: tenant, From: event, To: event.Add(time.Nanosecond)}
	scoped.RequestID = "req-frozen-1"
	require.EqualValues(t, 6, total(scoped), "the request filter keeps the seeded predecessor's request out")
	scoped.RequestID = "req-no-such"
	require.Zero(t, total(scoped))

	foreign, n, err := store.QueryDimensionalComponents(ctx, orgB, window(event.Add(-time.Hour), event.Add(time.Hour)))
	require.NoError(t, err)
	require.Zero(t, n, "the same tenant literal under another org reads nothing")
	require.Empty(t, foreign)
	_, n, err = store.QueryDimensionalComponents(ctx, orgA, DimensionalComponentQuery{TenantID: "tenant-no-such"})
	require.NoError(t, err)
	require.Zero(t, n)

	canaryRows, canaryTotal, err := store.QueryDimensionalComponents(ctx, orgA, DimensionalComponentQuery{TenantID: canary, From: event, To: event.Add(time.Nanosecond)})
	require.NoError(t, err)
	require.EqualValues(t, 3, canaryTotal)
	require.Len(t, canaryRows, 3, "the canary tenant reads its own rows under the same window")

	components, pageTotal, err := store.QueryDimensionalComponents(ctx, orgA, window(event, event.Add(time.Nanosecond)))
	require.NoError(t, err)
	require.EqualValues(t, 7, pageTotal)
	require.Len(t, components, 7, "the page holds every row of the window: an empty page would leave the loop below vacuous")
	// Hand-counted oracle: the six fixture ids with their quantities plus
	// the seeded predecessor, and nothing of the canary tenant.
	wantQuantity := map[string]string{
		"comp-usd-fee": "0.02", "comp-credits-3": "3", "comp-credits-zero": "0", "comp-energy-point": "0.5",
		"comp-energy-range": "", "comp-co2-unknown": "", "comp-co2-prior": "",
	}
	seen := map[string]bool{}
	for _, c := range components {
		want, known := wantQuantity[c.ComponentID]
		require.True(t, known, "component %q is not part of the frozen tenant's window", c.ComponentID)
		require.Equal(t, want, quantityText(c.Quantity), "component %q", c.ComponentID)
		require.Equal(t, tenant, c.TenantID)
		require.True(t, c.EventTime.Equal(event), "window members read back at their exact instant")
		seen[c.ComponentID] = true
	}
	require.Len(t, seen, len(wantQuantity), "every expected component appears exactly once")
}

// quantityText is the decimal a row read back carries, "" when absent.
func quantityText(q *dimensions.Decimal) string {
	if q == nil {
		return ""
	}
	return q.String()
}

// runTogether releases every function from one barrier and returns each
// result in input order. The calls start together; whether they then
// interleave is up to the scheduler, so a test built on it can pass
// without the serialization it is meant to observe.
func runTogether[T any](funcs []func() T) []T {
	results := make([]T, len(funcs))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, fn := range funcs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i] = fn()
		}()
	}
	close(start)
	wg.Wait()
	return results
}

// registrationOutcome carries one registration verdict back to the test
// goroutine, the only goroutine allowed to assert.
type registrationOutcome struct {
	stored  DimensionalMeter
	created bool
	err     error
}

func registerAsync(store *Store, ctx context.Context, orgID string, m DimensionalMeter) func() registrationOutcome {
	return func() registrationOutcome {
		stored, created, err := store.RegisterDimensionalMeter(ctx, orgID, m)
		return registrationOutcome{stored: stored, created: created, err: err}
	}
}

// TestDimensionalMeters_ConcurrentFirstRegistrations_Integration: two first
// registrations of one meter released together end with one version-1 row.
// One call stores it and the other is its idempotent replay; neither fails
// on the primary key, which the HTTP layer would have to answer 500.
func TestDimensionalMeters_ConcurrentFirstRegistrations_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx, cancel := context.WithTimeout(context.Background(), acceptanceDeadline)
	defer cancel()
	orgA, _ := dimensionalTestOrgs(t, ctx, pool)
	meter := dimensionalEnergyMeter()

	outcomes := runTogether([]func() registrationOutcome{
		registerAsync(store, ctx, orgA, meter),
		registerAsync(store, ctx, orgA, meter),
	})

	created := 0
	for _, o := range outcomes {
		require.NoError(t, o.err, "a first registration must never fail on the primary key")
		require.Equal(t, 1, o.stored.Version)
		if o.created {
			created++
		}
	}
	require.Equal(t, 1, created, "one call stores version 1 and the other replays it")
	require.EqualValues(t, 1, meterRegistryCount(t, ctx, pool, orgA), "exactly one version-1 row")
}

// meterLockWaitersSQL counts the sessions waiting on the advisory lock the
// holder backend (pid) holds: the waiter and holder rows of one advisory
// lock share classid, objid and objsubid.
const meterLockWaitersSQL = `SELECT count(DISTINCT w.pid) FROM pg_locks h
	JOIN pg_locks w ON w.locktype = 'advisory' AND NOT w.granted
	 AND w.classid = h.classid AND w.objid = h.objid AND w.objsubid = h.objsubid
	WHERE h.locktype = 'advisory' AND h.granted AND h.pid = $1`

// requireMeterLockWaiter polls pg_locks until a session waits on the held
// advisory lock. It fails when the deadline passes first, and reports a
// registration that returned early — one that failed before it reached the
// lock — instead of letting that error sit unread behind a wait timeout.
func requireMeterLockWaiter(t *testing.T, ctx context.Context, pool *pgxpool.Pool, holderPID int32, done <-chan registrationOutcome) {
	t.Helper()
	deadline := time.Now().Add(acceptanceReachDeadline)
	for {
		select {
		case o := <-done:
			t.Fatalf("the registration returned before it queued on the held meter lock: %+v", o)
		default:
		}
		var waiting int64
		require.NoError(t, pool.QueryRow(ctx, meterLockWaitersSQL, holderPID).Scan(&waiting))
		if waiting > 0 {
			return
		}
		require.True(t, time.Now().Before(deadline), "no registration queued on the held meter lock within %s", acceptanceReachDeadline)
		time.Sleep(20 * time.Millisecond)
	}
}

// TestDimensionalMeters_RegistrationWaitsForTheMeterLock_Integration proves
// the serialization instead of assuming it. While an open transaction holds
// the (org, meter) advisory lock, a registration of that meter queues on the
// lock and writes nothing, and completes once the holder commits. A store
// that skipped the lock returns at once and fails here; the barrier test
// above cannot tell, because the two calls may simply not interleave. The
// registration spells the org in upper case while the holder locks the
// canonical id: the lock follows the organization's identity, not the text.
func TestDimensionalMeters_RegistrationWaitsForTheMeterLock_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx, cancel := context.WithTimeout(context.Background(), acceptanceDeadline)
	defer cancel()
	orgA, _ := dimensionalTestOrgs(t, ctx, pool)
	orgAlias := strings.ToUpper(orgA)
	require.NotEqual(t, orgA, orgAlias, "the alias case needs an org id with letters")
	meter := dimensionalEnergyMeter()

	holder, err := pool.Acquire(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		// A fresh bounded context: the test's own is cancelled by now.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), acceptanceDeadline)
		defer cancel()
		_, _ = holder.Exec(cleanupCtx, "ROLLBACK")
		holder.Release()
	})
	_, err = holder.Exec(ctx, "BEGIN")
	require.NoError(t, err)
	_, err = holder.Exec(ctx, dimensionalMeterLockSQL, orgA, meter.Meter)
	require.NoError(t, err, "the holder runs the store's own lock statement")
	var holderPID int32
	require.NoError(t, holder.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&holderPID))

	done := make(chan registrationOutcome, 1)
	go func() { done <- registerAsync(store, ctx, orgAlias, meter)() }()
	requireMeterLockWaiter(t, ctx, pool, holderPID, done)
	require.Zero(t, meterRegistryCount(t, ctx, pool, orgA), "nothing is written while the lock is held")
	select {
	case o := <-done:
		t.Fatalf("the registration returned while the lock was still held: %+v", o)
	default:
	}
	_, err = holder.Exec(ctx, "COMMIT")
	require.NoError(t, err)

	var outcome registrationOutcome
	select {
	case outcome = <-done:
	case <-time.After(acceptanceDeadline):
		t.Fatalf("the registration did not return within %s of the holder's COMMIT", acceptanceDeadline)
	}
	require.NoError(t, outcome.err)
	require.True(t, outcome.created)
	require.Equal(t, 1, outcome.stored.Version)
	require.EqualValues(t, 1, meterRegistryCount(t, ctx, pool, orgA))
}

// deliveryVerdict carries one ingest verdict back to the test goroutine.
type deliveryVerdict struct {
	quantity string
	result   DimensionalIngestResult
	err      error
}

func ingestAsync(store *Store, ctx context.Context, orgID, quantity string, components []dimensions.Component) func() deliveryVerdict {
	return func() deliveryVerdict {
		result, err := store.IngestDimensionalObservations(ctx, orgID, components)
		return deliveryVerdict{quantity: quantity, result: result, err: err}
	}
}

// storedQuantity is the SQL oracle for the one fixture row's quantity text.
func storedQuantity(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID, tenant string) string {
	t.Helper()
	var carrier string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT quantity_text FROM dimensional_components
		 WHERE org_id = $1::uuid AND tenant_id = $2 AND component_id = 'comp-usd-fee'`,
		orgID, tenant).Scan(&carrier))
	return carrier
}

// TestIngestDimensionalObservations_ConcurrentDuplicateDeliveries_Integration:
// two identical deliveries released together both succeed (200 at the API),
// exactly one stores the row and the other deduplicates against the
// committed winner; one row, so a quantity is never double-counted.
func TestIngestDimensionalObservations_ConcurrentDuplicateDeliveries_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx, cancel := context.WithTimeout(context.Background(), acceptanceDeadline)
	defer cancel()
	orgA, _ := dimensionalTestOrgs(t, ctx, pool)
	const tenant = "tenant-frozen"
	registerFrozenMeters(t, store, orgA)

	verdicts := runTogether([]func() deliveryVerdict{
		ingestAsync(store, ctx, orgA, "0.02", dimensionalFrozenComponents(t)[:1]),
		ingestAsync(store, ctx, orgA, "0.02", dimensionalFrozenComponents(t)[:1]),
	})

	stored, deduplicated := 0, 0
	for _, v := range verdicts {
		require.NoError(t, v.err, "both deliveries succeed: the loser dedups through the identity skip")
		require.Equal(t, 1, v.result.Received)
		stored += v.result.Stored
		deduplicated += v.result.Deduplicated
	}
	require.Equal(t, 1, stored, "exactly one delivery stores the row")
	require.Equal(t, 1, deduplicated, "the other delivery is its deduplicated replay")
	require.EqualValues(t, 1, dimensionalCount(t, ctx, pool, orgA, tenant), "one row: a quantity is never double-counted")
	require.Equal(t, "0.02", storedQuantity(t, ctx, pool, orgA, tenant))
}

// TestIngestDimensionalObservations_ConcurrentConflictingDeliveries_Integration:
// two deliveries of one identity with different quantities released
// together end with one accepted (200) and one typed conflict (409), one
// row, and the stored row is whichever delivery landed first.
func TestIngestDimensionalObservations_ConcurrentConflictingDeliveries_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx, cancel := context.WithTimeout(context.Background(), acceptanceDeadline)
	defer cancel()
	orgA, _ := dimensionalTestOrgs(t, ctx, pool)
	const tenant = "tenant-frozen"
	registerFrozenMeters(t, store, orgA)
	altered := dimensionalFrozenComponents(t)[:1]
	changed := mustDimensionalDecimal(t, "0.03")
	altered[0].Quantity = &changed

	verdicts := runTogether([]func() deliveryVerdict{
		ingestAsync(store, ctx, orgA, "0.02", dimensionalFrozenComponents(t)[:1]),
		ingestAsync(store, ctx, orgA, "0.03", altered),
	})

	accepted, winner := 0, ""
	for _, v := range verdicts {
		if v.err == nil {
			accepted++
			winner = v.quantity
			continue
		}
		var conflict *DimensionalReplayConflictError
		require.ErrorAs(t, v.err, &conflict, "the loser is the typed conflict, never a statement error")
		require.Equal(t, "quantity", conflict.Field)
		require.Equal(t, DimensionalIngestResult{}, v.result, "a conflicting replay reports no partial counts")
	}
	require.Equal(t, 1, accepted, "exactly one delivery is stored and the other conflicts")
	require.EqualValues(t, 1, dimensionalCount(t, ctx, pool, orgA, tenant), "one row either way")
	require.Equal(t, winner, storedQuantity(t, ctx, pool, orgA, tenant), "the stored row is the accepted delivery's, whichever landed first")
}

// TestIngestDimensionalObservations_OrgSpellingIsOneIdentity_Integration:
// the org column is a UUID, so one delivery repeated under another
// spelling of the org id is the same identity and deduplicates, as long as
// the tenant text is the same. The tenant column is text: a tenant spelled
// like the alias would be a second identity, which is why the HTTP default
// tenant is the canonical org id.
func TestIngestDimensionalObservations_OrgSpellingIsOneIdentity_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx := context.Background()
	orgA, _ := dimensionalTestOrgs(t, ctx, pool)
	orgAlias := strings.ToUpper(orgA)
	require.NotEqual(t, orgA, orgAlias, "the alias case needs an org id with letters")
	registerFrozenMeters(t, store, orgA)
	defaulted := dimensionalFrozenComponents(t)[:1]
	defaulted[0].TenantID = orgA

	_, err := store.IngestDimensionalObservations(ctx, orgA, defaulted)
	require.NoError(t, err)
	replay, err := store.IngestDimensionalObservations(ctx, orgAlias, defaulted)
	require.NoError(t, err)
	require.Equal(t, DimensionalIngestResult{Received: 1, Deduplicated: 1}, replay, "the same delivery under another spelling of the org id is a replay")
	require.EqualValues(t, 1, dimensionalCount(t, ctx, pool, orgA, orgA))

	spelled := dimensionalFrozenComponents(t)[:1]
	spelled[0].TenantID = orgAlias
	second, err := store.IngestDimensionalObservations(ctx, orgA, spelled)
	require.NoError(t, err)
	require.Equal(t, DimensionalIngestResult{Received: 1, Stored: 1}, second, "a tenant spelled like the alias is another identity, and so another row")
	require.EqualValues(t, 1, dimensionalCount(t, ctx, pool, orgA, orgAlias))
	var all int64
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM dimensional_components WHERE org_id = $1::uuid`, orgA).Scan(&all))
	require.EqualValues(t, 2, all, "the org is one scope; the two tenant spellings doubled the row")
}

// TestDimensionalMeters_RegistryIsOrgScoped_Integration: the same meter
// name is a different meter in another organization. It registers, replays
// and gates per org, with its own unit.
func TestDimensionalMeters_RegistryIsOrgScoped_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration: requires the adminstore database")
	}
	pool := openAdminTestPool(t)
	store := New(pool, slog.New(slog.DiscardHandler), nil)
	ctx := context.Background()
	orgA, orgB := dimensionalTestOrgs(t, ctx, pool)
	registerFrozenMeters(t, store, orgA)
	foreign := DimensionalMeter{Meter: "usage.cost", Unit: "EUR", SourceKind: "gateway", SourceRef: "resp-body", Boundary: dimensions.BoundaryMeasurement}

	first, created, err := store.RegisterDimensionalMeter(ctx, orgB, foreign)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 1, first.Version, "the other org's registry starts at version 1 although this meter already exists elsewhere")

	replay, created, err := store.RegisterDimensionalMeter(ctx, orgB, foreign)
	require.NoError(t, err)
	require.False(t, created, "the replay is answered from the delivery's own org")
	require.Equal(t, "EUR", replay.Unit)

	// The fixture's USD observation of usage.cost is refused in the org
	// whose registry carries EUR, and stored in the org whose carries USD.
	var unit *DimensionalMeterUnitError
	_, err = store.IngestDimensionalObservations(ctx, orgB, dimensionalFrozenComponents(t)[:1])
	require.ErrorAs(t, err, &unit)
	require.Equal(t, DimensionalMeterUnitError{Meter: "usage.cost", Unit: "USD", RegisteredUnit: "EUR"}, *unit)
	result, err := store.IngestDimensionalObservations(ctx, orgA, dimensionalFrozenComponents(t)[:1])
	require.NoError(t, err)
	require.Equal(t, DimensionalIngestResult{Received: 1, Stored: 1}, result)

	meters, err := store.ListDimensionalMeters(ctx, orgB)
	require.NoError(t, err)
	require.Len(t, meters, 1)
	require.Equal(t, "EUR", meters[0].Unit)
	require.EqualValues(t, 1, meterRegistryCount(t, ctx, pool, orgB))
}
