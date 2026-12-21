package adminstore

// The eco unit store paths run against the tx doubles: every statement an
// operation issues is recorded, and each row the database would return is a
// hand-written fake. Scope predicates are checked as statement text, so a
// statement that drops one fails every path, and a statement fails when its
// argument count differs from its highest $n placeholder. The ledgers share
// the frozen scope literals of the method suite so scopeRefusal and
// arityRefusal apply to them unchanged.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

const (
	ledgerOrg    = methodOrg
	ledgerTenant = methodTenant
)

// ledgerPack is a hand-written pack: one modeled and one measured version of
// a grid factor, and a factor the pack declares without a value.
const ledgerPack = `{"schema_version":"emission.factors.v1","pack_id":"ledger.factors","factors":[
{"factor_id":"grid.eu","version":1,"region":"EU","provider":"grid","valid_from":"2025-01-01","valid_to":"2025-12-31","value":"0.276","unit":"kWh","uncertainty":{"class":"modeled","lower":"0.2","upper":"0.4"}},
{"factor_id":"grid.eu","version":2,"region":"EU","provider":"grid","valid_from":"2026-01-01","valid_to":"2026-12-31","value":"0.25","unit":"kWh","uncertainty":{"class":"measured"}},
{"factor_id":"grid.apac","version":1,"region":"APAC","provider":"grid","valid_from":"2026-01-01","valid_to":"2026-12-31","unit":"kWh","uncertainty":{"class":"unknown"}}
]}`

func mustLedgerPack(t *testing.T) dimensions.EmissionPack {
	t.Helper()
	pack, err := dimensions.ParseEmissionPack([]byte(ledgerPack))
	require.NoError(t, err)
	return pack
}

// ledgerCredit is the unit under test: 276 gCO2e per 1000 eco.credit,
// citing the modeled 2025 grid factor.
func ledgerCredit(t *testing.T) dimensions.EcoUnitDefinition {
	t.Helper()
	quantity, per := mustLedgerDecimal(t, "276"), mustLedgerDecimal(t, "1000")
	return dimensions.EcoUnitDefinition{
		Unit: "eco.credit", Version: 1, CO2eUnit: dimensions.GramsCO2e,
		CO2eQuantity: quantity, Per: per,
		Factor: dimensions.FactorReference{ID: "grid.eu", Version: 1},
	}
}

func mustLedgerDecimal(t *testing.T, s string) dimensions.Decimal {
	t.Helper()
	d, err := dimensions.ParseDecimal(s)
	require.NoError(t, err)
	return d
}

func decPtrLedger(t *testing.T, s string) *dimensions.Decimal {
	t.Helper()
	d := mustLedgerDecimal(t, s)
	return &d
}

// ledgerStore wires one tx double to the statement handlers a stand exposes.
func ledgerStore(execFn func(context.Context, string, ...any) (pgconn.CommandTag, error),
	queryRowFn func(context.Context, string, ...any) pgx.Row,
	queryFn func(context.Context, string, ...any) (pgx.Rows, error)) (*Store, *policyTxDouble) {
	tx := &policyTxDouble{execFn: execFn, queryRowFn: queryRowFn, queryFn: queryFn}
	return newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) { return tx, nil }},
		newTestLogger(), nil), tx
}

// ecoUnitStand is the database posture of one eco unit operation.
type ecoUnitStand struct {
	// unit answers the version load; nil answers "not registered".
	unit []any
	// unitTaken makes the version INSERT skip as when the version is stored.
	unitTaken bool
	// results are the stored emission rows a balance read returns.
	results [][]any
	// queries are the statements read through QueryRow or Query, in call order.
	queries []sqlCall
}

func (w *ecoUnitStand) exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if sql == dimensionaIsolationExec {
		return pgconn.NewCommandTag("SET 1"), nil
	}
	if err := arityRefusal(sql, args); err != nil {
		return pgconn.CommandTag{}, err
	}
	// An INSERT has no predicate: the organization is its first column.
	if !strings.HasPrefix(sql, "INSERT INTO eco_units (org_id, unit, version, co2e_unit,") || args[0] != ledgerOrg {
		return pgconn.CommandTag{}, errors.New("the unit insert does not scope the organization first")
	}
	return pgconn.NewCommandTag(fmt.Sprintf("INSERT %d", oneUnless(w.unitTaken))), nil
}

func (w *ecoUnitStand) queryRow(_ context.Context, sql string, args ...any) pgx.Row {
	w.queries = append(w.queries, sqlCall{sql: sql, args: args})
	if err := arityRefusal(sql, args); err != nil {
		return &mockPGXRow{err: err}
	}
	if sql != ecoUnitLoadSQL {
		return &mockPGXRow{err: fmt.Errorf("unexpected query: %s", sql)}
	}
	if err := scopeRefusal(sql, args, false); err != nil {
		return &mockPGXRow{err: err}
	}
	if w.unit == nil {
		return &mockPGXRow{err: pgx.ErrNoRows}
	}
	return &ledgerRowFake{row: w.unit}
}

func (w *ecoUnitStand) query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	w.queries = append(w.queries, sqlCall{sql: sql, args: args})
	if err := arityRefusal(sql, args); err != nil {
		return nil, err
	}
	// The read is scoped to the organization and the tenant, and selects the
	// unit the stored version declares: money never matches the predicate.
	if err := scopeRefusal(sql, args, true); err != nil {
		return nil, err
	}
	if !strings.Contains(sql, "AND c.unit = $3") || args[2] != dimensions.GramsCO2e {
		return nil, fmt.Errorf("the emission result read does not select the declared CO2e unit: %s %v", sql, args)
	}
	if !strings.Contains(sql, "AND s.corrects_event_id = c.event_id AND s.corrects_component_id = c.component_id)") {
		return nil, fmt.Errorf("the emission result read does not leave superseded results out: %s", sql)
	}
	return &dimensionalRowsFake{rows: w.results}, nil
}

// ledgerRowFake hands one stored row back; every cell is scanned by
// ledgerScanCell.
type ledgerRowFake struct{ row []any }

func (r *ledgerRowFake) Scan(dest ...any) error {
	if len(dest) != len(r.row) {
		return fmt.Errorf("row scan wants %d destinations, got %d", len(r.row), len(dest))
	}
	for i, d := range dest {
		if err := ledgerScanCell(d, r.row[i]); err != nil {
			return fmt.Errorf("column %d: %w", i, err)
		}
	}
	return nil
}

// ledgerScanCell covers the cell shapes the ledger rows carry.
func ledgerScanCell(dest, cell any) error {
	switch d := dest.(type) {
	case *string:
		*d = cell.(string)
	case *int32:
		*d = cell.(int32)
	case **string:
		return ledgerTextCell(d, cell)
	case *time.Time:
		*d = cell.(time.Time)
	case **time.Time:
		return ledgerInstantCell(d, cell)
	case *dimensions.Uncertainty:
		*d = dimensions.Uncertainty(cell.(string))
	case *dimensions.CarbonCreditStatus:
		*d = dimensions.CarbonCreditStatus(cell.(string))
	default:
		return fmt.Errorf("unsupported scan dest %T", dest)
	}
	return nil
}

// ledgerTextCell scans a nullable text cell; a nil cell leaves *dest nil.
func ledgerTextCell(dest **string, cell any) error {
	*dest = nil
	if cell == nil {
		return nil
	}
	s, ok := cell.(string)
	if !ok {
		return fmt.Errorf("nullable text cell %v is not a string", cell)
	}
	*dest = &s
	return nil
}

// ledgerInstantCell scans a nullable instant cell; a nil cell leaves *dest nil.
func ledgerInstantCell(dest **time.Time, cell any) error {
	*dest = nil
	if cell == nil {
		return nil
	}
	at, ok := cell.(time.Time)
	if !ok {
		return fmt.Errorf("nullable instant cell %v is not a time", cell)
	}
	*dest = &at
	return nil
}

// storedCreditRow is the committed version 1 of eco.credit, in the explicit
// ecoUnitColumns order.
func storedCreditRow(quantity, per, class string) []any {
	return []any{"eco.credit", int32(1), "gCO2e", quantity, per, "grid.eu", int32(1), class}
}

// emissionResultRow is one stored emission result in the explicit
// dimensionalComponentColumns order: the frozen row under the emissions
// meter and the grams-CO2e unit. An estimated result carries its range.
func emissionResultRow(quantity *string, precision dimensions.Precision) []any {
	var lower, upper *string
	if precision == dimensions.PrecisionEstimated {
		lower, upper = ptrString("0.7"), ptrString("1.4")
	}
	row := dimensionalFakeRow(quantity, lower, upper, precision, dimensions.LifecycleFinal, "", nil, nil)
	row[5], row[6] = "emissions.operational", "gCO2e"
	return row
}

func newEcoUnitStore(t *testing.T, w *ecoUnitStand) (*Store, *policyTxDouble) {
	t.Helper()
	return ledgerStore(w.exec, w.queryRow, w.query)
}

func TestStore_RegisterEcoUnit_StoresTheDefinitionWithTheInheritedClass(t *testing.T) {
	w := &ecoUnitStand{}
	store, tx := newEcoUnitStore(t, w)

	stored, created, err := store.RegisterEcoUnit(context.Background(), "{"+ledgerOrg+"}", ledgerCredit(t), mustLedgerPack(t))
	require.NoError(t, err)
	require.True(t, created)
	require.True(t, tx.committed, "a braced organization id is the same identity")
	require.Equal(t, dimensions.UncertaintyModeled, stored.Uncertainty, "the class is the cited factor's")

	inserts := methodExecs(tx, "INSERT INTO eco_units")
	require.Len(t, inserts, 1)
	require.Equal(t, []any{ledgerOrg, "eco.credit", int32(1), "gCO2e", "276", "1000", "grid.eu", int32(1), dimensions.UncertaintyModeled}, inserts[0].args)
	require.Contains(t, inserts[0].sql, "ON CONFLICT (org_id, unit, version) DO NOTHING")
	require.Empty(t, w.queries, "a fresh version is stored without a read")

	measured := ledgerCredit(t)
	measured.Factor.Version = 2
	stored, _, err = store.RegisterEcoUnit(context.Background(), ledgerOrg, measured, mustLedgerPack(t))
	require.NoError(t, err)
	require.Equal(t, dimensions.UncertaintyMeasured, stored.Uncertainty)
}

func TestStore_RegisterEcoUnit_StoredVersionIsImmutable(t *testing.T) {
	for name, tc := range map[string]struct {
		stored  []any
		refused string
	}{
		"the same definition again": {storedCreditRow("276", "1000", "modeled"), ""},
		"another ratio":             {storedCreditRow("276", "500", "modeled"), "is immutable"},
		"another factor":            {[]any{"eco.credit", int32(1), "gCO2e", "276", "1000", "grid.apac", int32(1), "modeled"}, "is immutable"},
		"another class":             {storedCreditRow("276", "1000", "measured"), "is immutable"},
	} {
		w := &ecoUnitStand{unit: tc.stored, unitTaken: true}
		store, tx := newEcoUnitStore(t, w)
		stored, created, err := store.RegisterEcoUnit(context.Background(), ledgerOrg, ledgerCredit(t), mustLedgerPack(t))
		if tc.refused != "" {
			require.ErrorContains(t, err, tc.refused, name)
			require.True(t, tx.rolledBack, name)
			require.False(t, tx.committed, name)
			continue
		}
		require.NoError(t, err, name)
		require.False(t, created, name)
		require.Equal(t, ledgerCredit(t), stored.EcoUnitDefinition, name)
		require.True(t, tx.committed, name)
		// The stored version is re-read inside the organization that holds it.
		require.Equal(t, []any{ledgerOrg, "eco.credit", int32(1)}, w.queries[0].args, name)
		require.Contains(t, w.queries[0].sql, "FROM eco_units WHERE org_id = $1 AND unit = $2 AND version = $3", name)
	}
}

func TestStore_RegisterEcoUnit_RefusesBeforeTheTransaction(t *testing.T) {
	begun := 0
	refusing := func(context.Context) (auditTx, error) {
		begun++
		return nil, errors.New("the transaction must not begin")
	}
	store := newForTest(&mockDB{beginAuditTxFn: refusing}, newTestLogger(), nil)
	pack := mustLedgerPack(t)

	_, _, err := store.RegisterEcoUnit(context.Background(), "not-a-uuid", ledgerCredit(t), pack)
	require.Error(t, err, "an organization id that is not a UUID")
	unknown := ledgerCredit(t)
	unknown.Factor = dimensions.FactorReference{ID: "grid.apac", Version: 1}
	_, _, err = store.RegisterEcoUnit(context.Background(), ledgerOrg, unknown, pack)
	require.ErrorContains(t, err, "declared without a value", "a factor that lends no class")
	_, _, err = store.RegisterEcoUnit(context.Background(), ledgerOrg, ledgerCredit(t), dimensions.EmissionPack{})
	require.ErrorContains(t, err, "zero EmissionPack", "an unadmitted pack")
	padded := ledgerCredit(t)
	padded.Unit = " eco.credit"
	_, _, err = store.RegisterEcoUnit(context.Background(), ledgerOrg, padded, pack)
	require.Error(t, err, "a padded unit could only ever be replayed by the same typo")
	require.Zero(t, begun)
}

func TestStore_EcoUnitBalance_DerivesFromTheScopedEmissionResults(t *testing.T) {
	// 0.966 + 0.483 gCO2e = 1.449; 1.449 × 1000 ÷ 276 = 5.25 credits by hand.
	// The modeled result carries no exact quantity and is counted, not summed.
	w := &ecoUnitStand{
		unit: storedCreditRow("276", "1000", "modeled"),
		results: [][]any{
			emissionResultRow(ptrString("0.966"), dimensions.PrecisionExact),
			emissionResultRow(nil, dimensions.PrecisionEstimated),
			emissionResultRow(ptrString("0.483"), dimensions.PrecisionExact),
		},
	}
	store, tx := newEcoUnitStore(t, w)

	balance, err := store.EcoUnitBalance(context.Background(), "{"+ledgerOrg+"}", ledgerTenant, "eco.credit", 1)
	require.NoError(t, err)
	require.True(t, tx.committed)
	require.Equal(t, dimensions.UnitBalance{
		Unit: "eco.credit", Version: 1, Uncertainty: dimensions.UncertaintyModeled,
		Factor: dimensions.FactorReference{ID: "grid.eu", Version: 1},
		CO2e:   mustLedgerDecimal(t, "1.449"), Quantity: mustLedgerDecimal(t, "5.25"),
		Results: 2, Excluded: 1,
	}, balance)

	// In call order: the unit version, then the tenant's results in gCO2e.
	require.Len(t, w.queries, 2)
	require.Equal(t, []any{ledgerOrg, "eco.credit", int32(1)}, w.queries[0].args)
	require.Equal(t, []any{ledgerOrg, ledgerTenant, "gCO2e"}, w.queries[1].args)
	require.Empty(t, methodExecs(tx, "INSERT"), "a balance is derived, never written")
}

// TestStore_EcoUnitBalance_MoneyInTheResultsIsRefused: known-red control.
// The statement selects the declared CO2e unit, so a money row can only
// reach the evaluator through a dropped predicate; there it is refused by
// name and nothing is reported as a balance.
func TestStore_EcoUnitBalance_MoneyInTheResultsIsRefused(t *testing.T) {
	dollar := dimensionalFakeRow(ptrString("0.02"), nil, nil, dimensions.PrecisionExact, dimensions.LifecycleFinal, "", nil, nil)
	w := &ecoUnitStand{unit: storedCreditRow("276", "1000", "modeled"), results: [][]any{dollar}}
	store, tx := newEcoUnitStore(t, w)

	_, err := store.EcoUnitBalance(context.Background(), ledgerOrg, ledgerTenant, "eco.credit", 1)
	require.ErrorContains(t, err, `unit "USD" is not "gCO2e"; only recorded emission results derive a balance, never money or another unit`)
	require.True(t, tx.rolledBack)
	require.False(t, tx.committed)
}

// TestStore_EcoUnitBalance_NoResultsIsTheKnownZero: a tenant without a
// recorded result in the unit has a balance of exactly zero, derived from
// nothing.
func TestStore_EcoUnitBalance_NoResultsIsTheKnownZero(t *testing.T) {
	w := &ecoUnitStand{unit: storedCreditRow("276", "1000", "modeled")}
	store, _ := newEcoUnitStore(t, w)

	balance, err := store.EcoUnitBalance(context.Background(), ledgerOrg, ledgerTenant, "eco.credit", 1)
	require.NoError(t, err)
	require.Equal(t, "0", balance.Quantity.String())
	require.Zero(t, balance.Results)
	require.Zero(t, balance.Excluded)
}

func TestStore_EcoUnitBalance_UnregisteredVersionAndRefusals(t *testing.T) {
	w := &ecoUnitStand{}
	store, tx := newEcoUnitStore(t, w)
	_, err := store.EcoUnitBalance(context.Background(), ledgerOrg, ledgerTenant, "eco.credit", 2)
	require.ErrorContains(t, err, `load eco unit "eco.credit" version 2`)
	require.True(t, tx.rolledBack, "no unit version, no balance")

	begun := 0
	refusing := newForTest(&mockDB{beginAuditTxFn: func(context.Context) (auditTx, error) {
		begun++
		return nil, errors.New("the transaction must not begin")
	}}, newTestLogger(), nil)
	_, err = refusing.EcoUnitBalance(context.Background(), "not-a-uuid", ledgerTenant, "eco.credit", 1)
	require.Error(t, err, "an organization id that is not a UUID")
	_, err = refusing.EcoUnitBalance(context.Background(), ledgerOrg, "", "eco.credit", 1)
	require.Error(t, err, "a read without a tenant")
	_, err = refusing.EcoUnitBalance(context.Background(), ledgerOrg, ledgerTenant, "eco.credit", 0)
	require.ErrorContains(t, err, "unit version must be positive")
	require.Zero(t, begun)
}

// TestStore_EcoUnits_NeverTouchAnotherLedger: registering a version and
// deriving a balance issue statements against eco_units and the recorded
// results only — never the certificate ledger, the money log or a wallet.
func TestStore_EcoUnits_NeverTouchAnotherLedger(t *testing.T) {
	w := &ecoUnitStand{
		unit:      storedCreditRow("276", "1000", "modeled"),
		results:   [][]any{emissionResultRow(ptrString("0.966"), dimensions.PrecisionExact)},
		unitTaken: true,
	}
	store, tx := newEcoUnitStore(t, w)
	_, _, err := store.RegisterEcoUnit(context.Background(), ledgerOrg, ledgerCredit(t), mustLedgerPack(t))
	require.NoError(t, err)
	_, err = store.EcoUnitBalance(context.Background(), ledgerOrg, ledgerTenant, "eco.credit", 1)
	require.NoError(t, err)
	for _, stmt := range append(w.queries, execCalls(tx)...) {
		for _, foreign := range []string{"carbon_credit_certificates", "request_logs", "org_credits", "dimensional_methods", "dimensional_meters"} {
			require.NotContains(t, stmt.sql, foreign, foreign)
		}
	}
}
