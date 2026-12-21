package dimensions

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// ecoCredit is one version of an internal credit: 276 gCO2e per 1000
// credits, citing the modeled 2025 grid factor of testEmissionPack.
func ecoCredit() EcoUnitDefinition {
	return EcoUnitDefinition{
		Unit: "eco.credit", Version: 1, CO2eUnit: GramsCO2e,
		CO2eQuantity: mustParseDecimal("276"), Per: mustParseDecimal("1000"),
		Factor: FactorReference{ID: "grid.eu", Version: 1},
	}
}

func mustBindEcoUnit(t *testing.T, d EcoUnitDefinition, pack string) EcoUnit {
	t.Helper()
	u, err := d.Bind(mustParseEmissionPack(t, pack))
	require.NoError(t, err)
	return u
}

// TestEcoUnit_BindInheritsTheUncertaintyClassOfItsFactor: the class is the
// cited factor's, whichever unit or ratio declares it.
func TestEcoUnit_BindInheritsTheUncertaintyClassOfItsFactor(t *testing.T) {
	modeled := mustBindEcoUnit(t, ecoCredit(), testEmissionPack)
	require.Equal(t, UncertaintyModeled, modeled.Uncertainty)
	require.Equal(t, ecoCredit(), modeled.EcoUnitDefinition)

	measured := ecoCredit()
	measured.Factor.Version = 2
	require.Equal(t, UncertaintyMeasured, mustBindEcoUnit(t, measured, testEmissionPack).Uncertainty)
}

// TestEcoUnit_BindRefusesAFactorThatLendsNoClass: an unknown factor, a
// version the pack does not declare and a zero pack each refuse the unit.
func TestEcoUnit_BindRefusesAFactorThatLendsNoClass(t *testing.T) {
	pack := mustParseEmissionPack(t, testEmissionPack)
	unknown := ecoCredit()
	unknown.Factor = FactorReference{ID: "grid.apac", Version: 1}
	_, err := unknown.Bind(pack)
	require.ErrorContains(t, err, `factor "grid.apac" version 1 is declared without a value`)

	absent := ecoCredit()
	absent.Factor.Version = 7
	_, err = absent.Bind(pack)
	require.ErrorContains(t, err, `pack "test.factors" declares no factor "grid.eu" version 7`)

	_, err = ecoCredit().Bind(EmissionPack{})
	require.ErrorContains(t, err, "zero EmissionPack is not an admitted document")
}

func TestEcoUnitDefinition_Validate(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*EcoUnitDefinition)
		want   string
	}{
		"no unit":              {func(d *EcoUnitDefinition) { d.Unit = "" }, "unit is required"},
		"zero version":         {func(d *EcoUnitDefinition) { d.Version = 0 }, "unit version must be positive"},
		"another CO2e unit":    {func(d *EcoUnitDefinition) { d.CO2eUnit = "kgCO2e" }, `co2e_unit must be "gCO2e"`},
		"zero quantity":        {func(d *EcoUnitDefinition) { d.CO2eQuantity = mustParseDecimal("0") }, "co2e_quantity must be a positive exact decimal"},
		"never-set quantity":   {func(d *EcoUnitDefinition) { d.CO2eQuantity = Decimal{} }, "co2e_quantity must be a positive exact decimal"},
		"zero per":             {func(d *EcoUnitDefinition) { d.Per = Decimal{} }, "per must be a positive exact decimal"},
		"no factor":            {func(d *EcoUnitDefinition) { d.Factor.ID = "" }, "factor_id is required"},
		"zero factor version":  {func(d *EcoUnitDefinition) { d.Factor.Version = 0 }, "factor version must be positive"},
		"padded factor of org": {func(d *EcoUnitDefinition) { d.Factor.ID = "grid.eu " }, "factor_id must not begin or end with whitespace"},
	} {
		d := ecoCredit()
		tc.change(&d)
		require.ErrorContains(t, d.Validate(), tc.want, name)
		_, err := d.Bind(mustParseEmissionPack(t, testEmissionPack))
		require.ErrorContains(t, err, tc.want, name)
	}
	require.NoError(t, ecoCredit().Validate())
}

func TestEcoUnit_ValidateRefusesAnInheritedClassThatIsNotQuantified(t *testing.T) {
	u := mustBindEcoUnit(t, ecoCredit(), testEmissionPack)
	require.NoError(t, u.Validate())
	for _, class := range []Uncertainty{UncertaintyUnknown, ""} {
		u.Uncertainty = class
		require.ErrorContains(t, u.Validate(), "eco unit uncertainty must be measured or modeled", string(class))
		_, err := u.Convert(mustParseDecimal("1"))
		require.ErrorContains(t, err, "eco unit uncertainty must be measured or modeled", string(class))
	}
}

// TestEcoUnit_ConvertIsExact: units × 276 ÷ 1000 by hand — 3.5 credits are
// 0.966 gCO2e, and no float64 carrier returns 0.3 for 0.1 × 3.
func TestEcoUnit_ConvertIsExact(t *testing.T) {
	credit := mustBindEcoUnit(t, ecoCredit(), testEmissionPack)
	got, err := credit.Convert(mustParseDecimal("3.5"))
	require.NoError(t, err)
	require.Equal(t, "0.966", got.String())

	third := ecoCredit()
	third.CO2eQuantity, third.Per = mustParseDecimal("3"), mustParseDecimal("1")
	got, err = mustBindEcoUnit(t, third, testEmissionPack).Convert(mustParseDecimal("0.1"))
	require.NoError(t, err)
	require.Equal(t, "0.3", got.String())

	// 2^53+1 has no exact float64 carrier; the ratio keeps every digit.
	exact := ecoCredit()
	exact.CO2eQuantity, exact.Per = mustParseDecimal("1"), mustParseDecimal("1")
	got, err = mustBindEcoUnit(t, exact, testEmissionPack).Convert(mustParseDecimal("9007199254740993"))
	require.NoError(t, err)
	require.Equal(t, "9007199254740993", got.String())

	got, err = credit.Convert(mustParseDecimal("0"))
	require.NoError(t, err)
	require.Equal(t, "0", got.String(), "an explicit zero converts to the known zero")
}

// TestEcoUnit_ConvertRefusesWhatIsNotAnExactDecimal: one third, an absent
// quantity and a result beyond 38 significant digits are errors, never a
// rounded value.
func TestEcoUnit_ConvertRefusesWhatIsNotAnExactDecimal(t *testing.T) {
	credit := mustBindEcoUnit(t, ecoCredit(), testEmissionPack)
	third := ecoCredit()
	third.CO2eQuantity, third.Per = mustParseDecimal("1"), mustParseDecimal("3")
	_, err := mustBindEcoUnit(t, third, testEmissionPack).Convert(mustParseDecimal("1"))
	require.ErrorIs(t, err, ErrRatioInexact)

	_, err = credit.Convert(Decimal{})
	require.ErrorContains(t, err, "quantity is required")

	wide := ecoCredit()
	wide.CO2eQuantity, wide.Per = mustParseDecimal("99999999999999999999999999999999999999"), mustParseDecimal("1")
	_, err = mustBindEcoUnit(t, wide, testEmissionPack).Convert(mustParseDecimal("10"))
	require.ErrorIs(t, err, ErrOverflow)

	_, err = (EcoUnit{}).Convert(mustParseDecimal("1"))
	require.Error(t, err, "a unit that was never bound converts nothing")
}

// emissionResult is one recorded emission observation; precision and unit
// are the caller's, the instants are the frozen fixture's.
func emissionResult(id, unit string, quantity *Decimal, precision Precision) Component {
	return Component{
		ComponentID: id, EventID: "evt-" + id, RequestID: "req-1", TenantID: "tenant-acme",
		Meter: "emissions.operational", Unit: unit, Quantity: quantity,
		SourceKind: "emission_factor", SourceRef: "grid.eu", Method: "emission-factor@1",
		FactorVersion: "1", EventTime: fixtureTime, EffectiveTime: fixtureTime,
		Boundary: BoundaryAllocation, Precision: precision, Lifecycle: LifecycleFinal,
	}
}

// TestEcoUnit_BalanceDerivesOnlyFromRecordedEmissionResults: 0.966 and
// 0.483 gCO2e are 1.449 gCO2e, and 1.449 × 1000 ÷ 276 is 5.25 credits by
// hand. Estimated and unknown results carry no exact quantity: they are
// counted, not summed. Money and every other unit are refused outright.
func TestEcoUnit_BalanceDerivesOnlyFromRecordedEmissionResults(t *testing.T) {
	credit := mustBindEcoUnit(t, ecoCredit(), testEmissionPack)
	results := []Component{
		emissionResult("c-modeled", GramsCO2e, decPtr("0.966"), PrecisionEstimated),
		emissionResult("c-unknown", GramsCO2e, nil, PrecisionUnknown),
		emissionResult("c-a", GramsCO2e, decPtr("0.966"), PrecisionExact),
		emissionResult("c-b", GramsCO2e, decPtr("0.483"), PrecisionExact),
	}
	balance, err := credit.Balance(results)
	require.NoError(t, err)
	require.Equal(t, UnitBalance{
		Unit: "eco.credit", Version: 1, Uncertainty: UncertaintyModeled,
		Factor: FactorReference{ID: "grid.eu", Version: 1},
		CO2e:   mustParseDecimal("1.449"), Quantity: mustParseDecimal("5.25"),
		Results: 2, Excluded: 2,
	}, balance)

	for name, tc := range map[string]struct {
		result Component
		want   string
	}{
		"money":     {emissionResult("c-usd", "USD", decPtr("0.02"), PrecisionExact), "unit \"USD\" is not \"gCO2e\"; only recorded emission results derive a balance, never money or another unit"},
		"energy":    {emissionResult("c-wh", "Wh", decPtr("700"), PrecisionExact), "never money or another unit"},
		"no number": {emissionResult("c-nil", GramsCO2e, nil, PrecisionExact), "results[0]: exact result has no quantity"},
	} {
		_, err := credit.Balance([]Component{tc.result})
		require.ErrorContains(t, err, tc.want, name)
	}

	empty, err := credit.Balance(nil)
	require.NoError(t, err)
	require.Equal(t, "0", empty.Quantity.String(), "no recorded result is the known zero")
	require.Zero(t, empty.Results)
	require.Zero(t, empty.Excluded)
}

// TestEcoUnit_BalanceSumsExactlyAndRefusesAnInexactConversion: 0.1 + 0.2
// gCO2e is 0.3 units under a one-to-one unit, and one third of a unit is
// refused rather than rounded.
func TestEcoUnit_BalanceSumsExactlyAndRefusesAnInexactConversion(t *testing.T) {
	oneToOne := ecoCredit()
	oneToOne.CO2eQuantity, oneToOne.Per = mustParseDecimal("1"), mustParseDecimal("1")
	unit := mustBindEcoUnit(t, oneToOne, testEmissionPack)
	balance, err := unit.Balance([]Component{
		emissionResult("c-a", GramsCO2e, decPtr("0.1"), PrecisionExact),
		emissionResult("c-b", GramsCO2e, decPtr("0.2"), PrecisionExact),
	})
	require.NoError(t, err)
	require.Equal(t, "0.3", balance.CO2e.String())
	require.Equal(t, "0.3", balance.Quantity.String())
	require.Equal(t, 2, balance.Results)

	// 3 gCO2e per unit: one gram is a third of a unit, which has no exact decimal form.
	third := ecoCredit()
	third.CO2eQuantity, third.Per = mustParseDecimal("3"), mustParseDecimal("1")
	_, err = mustBindEcoUnit(t, third, testEmissionPack).Balance([]Component{
		emissionResult("c-a", GramsCO2e, decPtr("1"), PrecisionExact),
	})
	require.ErrorIs(t, err, ErrRatioInexact)

	_, err = unit.Balance([]Component{
		emissionResult("c-a", GramsCO2e, decPtr("99999999999999999999999999999999999999"), PrecisionExact),
		emissionResult("c-b", GramsCO2e, decPtr("1"), PrecisionExact),
	})
	require.ErrorIs(t, err, ErrOverflow, "the sum is exact or refused, like the conversion")
}
