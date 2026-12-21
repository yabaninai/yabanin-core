package adminstore

// Database-gated coverage for internal eco units: skipped in -short like the
// other integration stands and serialized on the package mutex
// (openAdminTestPool). The container login bypasses RLS, so the SQL oracles
// here read the scoped tables directly and the explicit store predicates
// are the only scope under test.

import (
	"context"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/dimensions"
	"github.com/stretchr/testify/require"
)

// ecoTenant is the tenant every result of the eco stands belongs to.
const ecoTenant = "tenant-frozen"

// shippedPack loads the shipped synthetic pack beside the package.
func shippedPack(t *testing.T) dimensions.EmissionPack {
	t.Helper()
	t.Setenv("YABANIN_EMISSION_ASSETS", shippedEmissionsDir(t))
	pack, err := dimensions.LoadShippedEmissionPack("", "")
	require.NoError(t, err)
	return pack
}

// shippedCredit is eco.credit version 1: 276 gCO2e per 1000 credits under
// the shipped modeled 2025 grid factor.
func shippedCredit(t *testing.T) dimensions.EcoUnitDefinition {
	t.Helper()
	def := dimensions.EcoUnitDefinition{
		Unit: "eco.credit", Version: 1, CO2eUnit: dimensions.GramsCO2e,
		CO2eQuantity: mustLedgerDecimal(t, "276"), Per: mustLedgerDecimal(t, "1000"),
		Factor: dimensions.FactorReference{ID: "synthetic.grid.energy", Version: 1},
	}
	require.NoError(t, def.Validate())
	return def
}

// newEcoPGStand registers eco.credit version 1 for the first of two
// organizations.
func newEcoPGStand(t *testing.T) (store *Store, pool *pgxpool.Pool, org, other string) {
	t.Helper()
	ctx := context.Background()
	pool = openAdminTestPool(t)
	store = New(pool, slog.Default(), nil)
	org, other = dimensionalTestOrgs(t, ctx, pool)
	stored, created, err := store.RegisterEcoUnit(ctx, org, shippedCredit(t), shippedPack(t))
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, dimensions.UncertaintyModeled, stored.Uncertainty)
	return store, pool, org, other
}

// ecoResult is one delivered observation of the eco tenant: an exact
// recorded emission result in grams CO2e.
func ecoResult(t *testing.T, id, quantity string) dimensions.Component {
	t.Helper()
	q := mustLedgerDecimal(t, quantity)
	return dimensions.Component{
		ComponentID: id, EventID: "evt-" + id, RequestID: "req-eco",
		TenantID: ecoTenant, Meter: "emissions.operational", Unit: dimensions.GramsCO2e, Quantity: &q,
		SourceKind: "emission_factor", SourceRef: "synthetic.grid.energy", Method: "emission-factor@1",
		FactorVersion: "1", EventTime: emissionEventTime, EffectiveTime: emissionEventTime,
		Boundary: dimensions.BoundaryAllocation, Precision: dimensions.PrecisionExact, Lifecycle: dimensions.LifecycleProvisional,
	}
}

func TestEcoUnits_RegistrationIsImmutableAndOrgScoped_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	store, pool, org, other := newEcoPGStand(t)

	// Independent oracle: the stored text, read by SQL rather than the store.
	var co2eUnit, quantity, per, factorID, class string
	var factorVersion int
	require.NoError(t, pool.QueryRow(ctx, `SELECT co2e_unit, co2e_quantity_text, per_text, factor_id, factor_version, uncertainty_class FROM eco_units WHERE org_id = $1 AND unit = 'eco.credit' AND version = 1`,
		org).Scan(&co2eUnit, &quantity, &per, &factorID, &factorVersion, &class))
	require.Equal(t, "gCO2e", co2eUnit)
	require.Equal(t, "276", quantity)
	require.Equal(t, "1000", per)
	require.Equal(t, "synthetic.grid.energy", factorID)
	require.Equal(t, 1, factorVersion)
	require.Equal(t, "modeled", class, "the class is the cited factor's, not a claim of the definer")

	stored, created, err := store.RegisterEcoUnit(ctx, org, shippedCredit(t), shippedPack(t))
	require.NoError(t, err)
	require.False(t, created, "the same definition is the stored version")
	require.Equal(t, dimensions.UncertaintyModeled, stored.Uncertainty)

	changed := shippedCredit(t)
	changed.Per = mustLedgerDecimal(t, "500")
	_, _, err = store.RegisterEcoUnit(ctx, org, changed, shippedPack(t))
	require.ErrorContains(t, err, "is immutable")
	_, err = pool.Exec(ctx, `UPDATE eco_units SET per_text = '500' WHERE org_id = $1`, org)
	require.ErrorContains(t, err, "immutable", "a stored version is never updated")
	_, err = pool.Exec(ctx, `DELETE FROM eco_units WHERE org_id = $1`, org)
	require.ErrorContains(t, err, "immutable", "a stored version is never deleted while its organization exists")

	// Another organization holds its own version under the same unit name,
	// here citing the shipped measured successor.
	measured := shippedCredit(t)
	measured.Factor.Version = 2
	stored, created, err = store.RegisterEcoUnit(ctx, other, measured, shippedPack(t))
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, dimensions.UncertaintyMeasured, stored.Uncertainty)
}

func TestEcoUnits_BalanceDerivesFromRecordedEmissionResults_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	store, pool, org, _ := newEcoPGStand(t)

	// 0.966 and 0.483 gCO2e are exact results; the modeled result carries a
	// range and no exact quantity; the dollar is money.
	estimated := ecoResult(t, "comp-eco-modeled", "0.966")
	estimated.Precision = dimensions.PrecisionEstimated
	estimated.Bounds = &dimensions.Bounds{Lower: decPtrLedger(t, "0.7"), Upper: decPtrLedger(t, "1.4")}
	dollar := dimensionalFrozenComponents(t)[0]
	require.NoError(t, store.StoreDimensionalComponents(ctx, org, []dimensions.Component{
		ecoResult(t, "comp-eco-a", "0.966"), ecoResult(t, "comp-eco-b", "0.483"), estimated, dollar,
	}))

	// Independent oracle: two exact results in grams CO2e, by SQL.
	var exact int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM dimensional_components WHERE org_id = $1 AND tenant_id = $2 AND unit = 'gCO2e' AND precision_kind = 'exact'`,
		org, ecoTenant).Scan(&exact))
	require.Equal(t, 2, exact)

	balance, err := store.EcoUnitBalance(ctx, org, ecoTenant, "eco.credit", 1)
	require.NoError(t, err)
	// 0.966 + 0.483 = 1.449 gCO2e; 1.449 × 1000 ÷ 276 = 5.25 credits by hand.
	require.Equal(t, "5.25", balance.Quantity.String())
	require.Equal(t, "1.449", balance.CO2e.String())
	require.Equal(t, 2, balance.Results)
	require.Equal(t, 1, balance.Excluded, "the modeled result is counted, never summed")
	require.Equal(t, dimensions.UncertaintyModeled, balance.Uncertainty)

	// Money never moves a balance: a hundred dollars of recorded cost
	// changes nothing.
	more := dollar
	more.ComponentID, more.EventID, more.Quantity = "comp-usd-more", "evt-usd-more", decPtrLedger(t, "100")
	require.NoError(t, store.StoreDimensionalComponents(ctx, org, []dimensions.Component{more}))
	again, err := store.EcoUnitBalance(ctx, org, ecoTenant, "eco.credit", 1)
	require.NoError(t, err)
	require.Equal(t, balance, again)

	// A correction supersedes its predecessor: 0.897 + 0.483 = 1.38 gCO2e
	// is exactly 5 credits, and the superseded 0.966 no longer counts.
	corrected, err := dimensions.BindCorrection(ecoResult(t, "comp-eco-a", "0.966"), ecoResult(t, "comp-eco-a-corrected", "0.897"))
	require.NoError(t, err)
	require.NoError(t, store.StoreDimensionalComponents(ctx, org, []dimensions.Component{corrected}))
	correctedBalance, err := store.EcoUnitBalance(ctx, org, ecoTenant, "eco.credit", 1)
	require.NoError(t, err)
	require.Equal(t, "5", correctedBalance.Quantity.String())
	require.Equal(t, "1.38", correctedBalance.CO2e.String())
	require.Equal(t, 2, correctedBalance.Results)
	// Two exact results, the modeled result, two dollar rows and the correction.
	require.EqualValues(t, 6, dimensionalCount(t, ctx, pool, org, ecoTenant), "every delivery is stored; the balance is derived, never written")
}

func TestEcoUnits_ScopeIsPinnedByTheOrganizationAndTenant_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	store, pool, org, other := newEcoPGStand(t)
	require.NoError(t, store.StoreDimensionalComponents(ctx, org, []dimensions.Component{ecoResult(t, "comp-eco-a", "0.966")}))

	// Another tenant of the same organization holds its own result.
	foreign := ecoResult(t, "comp-eco-foreign", "0.276")
	foreign.TenantID = "unrelated"
	require.NoError(t, store.StoreDimensionalComponents(ctx, org, []dimensions.Component{foreign}))

	balance, err := store.EcoUnitBalance(ctx, org, ecoTenant, "eco.credit", 1)
	require.NoError(t, err)
	require.Equal(t, "3.5", balance.Quantity.String(), "0.966 × 1000 ÷ 276: this tenant's result only")
	theirs, err := store.EcoUnitBalance(ctx, org, "unrelated", "eco.credit", 1)
	require.NoError(t, err)
	require.Equal(t, "1", theirs.Quantity.String(), "0.276 × 1000 ÷ 276: the other tenant's result only")
	_, err = store.EcoUnitBalance(ctx, other, ecoTenant, "eco.credit", 1)
	require.ErrorContains(t, err, "load eco unit", "the other organization holds no version of this unit")
	require.Zero(t, dimensionalCount(t, ctx, pool, other, ecoTenant))
}

// TestEcoUnits_RunUnderTheApplicationRole_Integration: the production
// posture (yabanin_app, NOBYPASSRLS, FORCE row security) registers and
// derives inside its organization, and finds no unit version of another.
func TestEcoUnits_RunUnderTheApplicationRole_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	pool := openAdminTestPool(t)
	org, other := dimensionalTestOrgs(t, ctx, pool)
	app := New(testdbPostgresApp(t), slog.Default(), nil)

	_, created, err := app.RegisterEcoUnit(ctx, org, shippedCredit(t), shippedPack(t))
	require.NoError(t, err)
	require.True(t, created)
	require.NoError(t, app.StoreDimensionalComponents(ctx, org, []dimensions.Component{ecoResult(t, "comp-eco-a", "0.966")}))
	balance, err := app.EcoUnitBalance(ctx, org, ecoTenant, "eco.credit", 1)
	require.NoError(t, err)
	require.Equal(t, "3.5", balance.Quantity.String())

	_, err = app.EcoUnitBalance(ctx, other, ecoTenant, "eco.credit", 1)
	require.ErrorContains(t, err, "load eco unit", "row security hides the other organization's unit version")
	var versions int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM eco_units WHERE org_id = $1::uuid`, org).Scan(&versions))
	require.Equal(t, 1, versions)
}

func TestEcoUnits_OrganizationDeletionRetiresItsUnits_Integration(t *testing.T) {
	skipWithoutMethodDatabase(t)
	ctx := context.Background()
	_, pool, org, _ := newEcoPGStand(t)
	_, err := pool.Exec(ctx, `DELETE FROM organizations WHERE id::text = $1`, org)
	require.NoError(t, err, "removing the organization also retires its units")
	var units int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM eco_units WHERE org_id = $1::uuid`, org).Scan(&units))
	require.Zero(t, units)
}
