package handlers

import (
	"fmt"
	"net/url"

	"github.com/reireirei/yabanin/pkg/adminstore"
)

func parseDimensionalMeterUnitFilter(values url.Values) (adminstore.DimensionalMeterUnitFilter, error) {
	var group adminstore.DimensionalMeterUnitFilter
	meters, hasMeter := values["meter"]
	units, hasUnit := values["unit"]
	if !hasMeter && !hasUnit {
		return group, nil
	}
	if len(meters) != 1 || len(units) != 1 || meters[0] == "" || units[0] == "" {
		return group, fmt.Errorf("meter and unit must both be given once with non-empty values, or both omitted")
	}
	group = adminstore.DimensionalMeterUnitFilter{Meter: meters[0], Unit: units[0]}
	return group, group.Validate()
}
