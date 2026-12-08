package pricing

import (
	"errors"
	"math"
)

const (
	// EstimateRateStatus labels the bundled rates as non-production placeholders.
	EstimateRateStatus = "pre_release_placeholder"
	// EstimateRateSource records the owner authorization for these values.
	EstimateRateSource = "owner-authorized-placeholder-2026-12-07"
	// EstimateRateCurrency is the currency used by the estimate-only snapshot.
	EstimateRateCurrency = "USD"
)

var (
	// ErrUnknownEstimateUnit is returned when a unit has no bundled estimate rate.
	ErrUnknownEstimateUnit = errors.New("unknown estimate unit")
	// ErrInvalidEstimateQuantity is returned when CalculateEstimate receives a negative quantity.
	ErrInvalidEstimateQuantity = errors.New("estimate quantity must not be negative")
	// ErrEstimateOverflow is returned when the calculated estimate exceeds int64 nanodollars.
	ErrEstimateOverflow = errors.New("estimate amount overflows int64 nanodollars")
)

// EstimateRate is a copied, estimate-only USD rate. USDNanoPerUnit is an
// integer number of nanodollars per unit; it is not used by billing pricers.
type EstimateRate struct {
	Unit            string
	Currency        string
	USDNanoPerUnit  int64
	Status          string
	Source          string
	ExternallyRated bool
}

// EstimateCost is an integer-scaled estimate, not a charge or ledger amount.
type EstimateCost struct {
	Unit     string
	Quantity int64
	Currency string
	USDNano  int64
	Status   string
	Source   string
}

type estimateRateEntry struct {
	unit           string
	usdNanoPerUnit int64
}

// These independently randomized positive values are frozen into the preview
// snapshot. The tonne rate is derived from the gram rate by exactly 1e6.
var estimateRateSnapshot = [...]estimateRateEntry{
	{unit: "image", usdNanoPerUnit: 47_946_256},
	{unit: "audio_second", usdNanoPerUnit: 6_024_722},
	{unit: "character", usdNanoPerUnit: 235},
	{unit: "request", usdNanoPerUnit: 782_481},
	{unit: "gb_second", usdNanoPerUnit: 37_864},
	{unit: "gCO2e", usdNanoPerUnit: 724},
	{unit: "tCO2e", usdNanoPerUnit: 724_000_000},
}

// LookupEstimateRate returns a copy of an embedded USD estimate rate by unit.
// Rates are explicitly pre-release placeholders and never feed default
// pricing, token quotes, billing, wallet settlement, or ledger writes.
func LookupEstimateRate(unit string) (EstimateRate, bool) {
	for _, entry := range estimateRateSnapshot {
		if entry.unit == unit {
			return EstimateRate{
				Unit:            entry.unit,
				Currency:        EstimateRateCurrency,
				USDNanoPerUnit:  entry.usdNanoPerUnit,
				Status:          EstimateRateStatus,
				Source:          EstimateRateSource,
				ExternallyRated: false,
			}, true
		}
	}
	return EstimateRate{}, false
}

// CalculateEstimate multiplies an integer quantity by its estimate rate with
// checked arithmetic. Zero quantity is a known zero estimate; negative,
// malformed-unit, and overflowing inputs return errors without a value.
func CalculateEstimate(unit string, quantity int64) (EstimateCost, error) {
	rate, ok := LookupEstimateRate(unit)
	if !ok {
		return EstimateCost{}, ErrUnknownEstimateUnit
	}
	if quantity < 0 {
		return EstimateCost{}, ErrInvalidEstimateQuantity
	}
	if quantity != 0 && rate.USDNanoPerUnit > math.MaxInt64/quantity {
		return EstimateCost{}, ErrEstimateOverflow
	}
	return EstimateCost{
		Unit:     unit,
		Quantity: quantity,
		Currency: rate.Currency,
		USDNano:  rate.USDNanoPerUnit * quantity,
		Status:   rate.Status,
		Source:   rate.Source,
	}, nil
}
