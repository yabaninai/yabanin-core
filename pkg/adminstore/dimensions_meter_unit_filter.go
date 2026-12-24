package adminstore

import (
	"fmt"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

// DimensionalMeterUnitFilter selects one exact stored pair; the zero value selects every pair.
type DimensionalMeterUnitFilter struct {
	Meter string
	Unit  string
}

// Validate rejects a partial pair or an invalid identifier.
func (f DimensionalMeterUnitFilter) Validate() error {
	if f == (DimensionalMeterUnitFilter{}) {
		return nil
	}
	if err := dimensions.ValidateIdentifier("meter", f.Meter); err != nil {
		return err
	}
	return dimensions.ValidateIdentifier("unit", f.Unit)
}

func appendDimensionalMeterUnitFilter(where string, args []any, f DimensionalMeterUnitFilter) (string, []any) {
	if f == (DimensionalMeterUnitFilter{}) {
		return where, args
	}
	where += fmt.Sprintf(" AND meter = $%d AND unit = $%d", len(args)+1, len(args)+2)
	return where, append(args, f.Meter, f.Unit)
}
