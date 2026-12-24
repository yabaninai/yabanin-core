package adminstore

import (
	"fmt"
	"strings"
	"unicode/utf8"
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
	if err := validateStoredMeterUnitValue("meter", f.Meter); err != nil {
		return err
	}
	return validateStoredMeterUnitValue("unit", f.Unit)
}

// The lookup accepts component values even when the meter registry would reject them.
func validateStoredMeterUnitValue(name, value string) error {
	if len(value) == 0 || len(value) > 128 || !utf8.ValidString(value) {
		return fmt.Errorf("%s must be 1 to 128 bytes of valid UTF-8", name)
	}
	if strings.IndexFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return fmt.Errorf("%s must not contain ASCII control bytes", name)
	}
	return nil
}

func appendDimensionalMeterUnitFilter(where string, args []any, f DimensionalMeterUnitFilter) (string, []any) {
	if f == (DimensionalMeterUnitFilter{}) {
		return where, args
	}
	where += fmt.Sprintf(" AND meter = $%d AND unit = $%d", len(args)+1, len(args)+2)
	return where, append(args, f.Meter, f.Unit)
}
