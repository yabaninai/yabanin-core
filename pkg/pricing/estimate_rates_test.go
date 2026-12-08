package pricing

import (
	"errors"
	"fmt"
	"math"
	"testing"
)

func TestBundledEstimateRatesAreFiniteAndProvenanced(t *testing.T) {
	units := []string{"image", "audio_second", "character", "request", "gb_second", "gCO2e", "tCO2e"}
	for _, unit := range units {
		rate, ok := LookupEstimateRate(unit)
		if !ok {
			t.Fatalf("LookupEstimateRate(%q) missing", unit)
		}
		assertEstimateRateProvenance(t, unit, rate)
	}
	assertEstimateUnitUnknown(t, "not_a_unit")
	assertEstimateUnitUnknown(t, "")
}

func assertEstimateRateProvenance(t *testing.T, unit string, rate EstimateRate) {
	t.Helper()
	if rate.Unit != unit || rate.Currency != "USD" || rate.USDNanoPerUnit <= 0 {
		t.Errorf("LookupEstimateRate(%q) = %+v, want a positive finite USD rate", unit, rate)
	}
	if rate.Status != EstimateRateStatus || rate.Source != EstimateRateSource || rate.ExternallyRated {
		t.Errorf("LookupEstimateRate(%q) provenance = %+v", unit, rate)
	}
}

func assertEstimateUnitUnknown(t *testing.T, unit string) {
	t.Helper()
	if _, ok := LookupEstimateRate(unit); ok {
		t.Errorf("LookupEstimateRate(%q) returned a rate", unit)
	}
}

func TestEstimateCalculationZeroQuantity(t *testing.T) {
	zero, err := CalculateEstimate("image", 0)
	if err != nil || zero.USDNano != 0 || zero.Quantity != 0 {
		t.Fatalf("zero quantity = %+v, %v; want an explicit zero", zero, err)
	}
}

func TestEstimateCalculationMaximumImageQuantity(t *testing.T) {
	maxImageQuantity, err := CalculateEstimate("image", 192368973228)
	if err != nil || maxImageQuantity.Currency != "USD" || maxImageQuantity.USDNano != 9223372036846834368 {
		t.Fatalf("maximum image estimate = %+v, %v; want 9223372036846834368 USD nanodollars", maxImageQuantity, err)
	}
}

func TestEstimateCalculationImageOverflowBoundary(t *testing.T) {
	if _, err := CalculateEstimate("image", 192368973229); !errors.Is(err, ErrEstimateOverflow) {
		t.Fatalf("next image quantity error = %v; want ErrEstimateOverflow", err)
	}
}

func TestEstimateCalculationRejectsNegativeQuantity(t *testing.T) {
	if _, err := CalculateEstimate("image", -1); !errors.Is(err, ErrInvalidEstimateQuantity) {
		t.Fatalf("negative quantity error = %v", err)
	}
}

func TestEstimateCalculationRejectsUnknownUnit(t *testing.T) {
	if _, err := CalculateEstimate("unknown", 1); !errors.Is(err, ErrUnknownEstimateUnit) {
		t.Fatalf("unknown unit error = %v", err)
	}
}

func TestEstimateCalculationMaxInt64Overflow(t *testing.T) {
	if _, err := CalculateEstimate("image", math.MaxInt64); !errors.Is(err, ErrEstimateOverflow) {
		t.Fatalf("overflow error = %v", err)
	}
}

func TestEstimateCarbonConversion(t *testing.T) {
	gram, okGram := LookupEstimateRate("gCO2e")
	tonne, okTonne := LookupEstimateRate("tCO2e")
	if !okGram || !okTonne || tonne.USDNanoPerUnit != gram.USDNanoPerUnit*1_000_000 {
		t.Fatalf("carbon rates do not preserve exact gram-to-tonne conversion: g=%+v t=%+v", gram, tonne)
	}
	byGram, err := CalculateEstimate("gCO2e", 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	byTonne, err := CalculateEstimate("tCO2e", 1)
	if err != nil || byGram.USDNano != 724_000_000 || byTonne.USDNano != 724_000_000 {
		t.Fatalf("1 tonne differs by expression: gram estimate=%+v tonne estimate=%+v err=%v", byGram, byTonne, err)
	}
}

func TestEstimateRateCopiesCannotMutateSnapshotOrProductionPricing(t *testing.T) {
	rate, ok := LookupEstimateRate("image")
	if !ok {
		t.Fatal("image estimate missing")
	}
	expected := rate.USDNanoPerUnit
	rate.USDNanoPerUnit = 0
	rate.Unit = "request"
	second, _ := LookupEstimateRate("image")
	if second.USDNanoPerUnit != expected || second.Unit != "image" {
		t.Fatalf("mutating returned rate altered snapshot: %+v", second)
	}
	if priced, found := DefaultUnitPricer().LookupUnit("estimate", "image"); found {
		t.Fatalf("estimate snapshot leaked into default unit billing pricer: %+v", priced)
	}
	if priced := Lookup("estimate", "image"); priced != (Price{}) {
		t.Fatalf("estimate snapshot leaked into token pricing: %+v", priced)
	}
	if priced, found := DefaultLookup("estimate", "image"); found || priced != (Price{}) {
		t.Fatalf("estimate snapshot leaked into default token pricing: price=%+v found=%v", priced, found)
	}
}

func ExampleLookupEstimateRate() {
	rate, ok := LookupEstimateRate("image")
	if !ok {
		return
	}
	cost, err := CalculateEstimate(rate.Unit, 2)
	if err != nil {
		return
	}
	fmt.Printf("%s %d %s\n", rate.Currency, cost.USDNano, rate.Status)
	// Output: USD 95892512 pre_release_placeholder
}
