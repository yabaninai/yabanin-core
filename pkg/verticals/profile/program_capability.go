package profile

import (
	"fmt"
	"maps"
	"slices"
)

type majorRange struct {
	Min int `json:"min_major"`
	Max int `json:"max_major"`
}

// Zero marks a known capability without an installed implementation.
var registeredMajors = map[string]int{"local_operators": 1, "cost_records": 1, "remote_lookup": 0}

type capabilityError struct{ name string }

func (e *capabilityError) Error() string   { return fmt.Sprintf("%s: %s", ErrCapability, e.name) }
func (e *capabilityError) Unwrap() []error { return []error{ErrCapability, ErrInvalid} }

func (d *programDoc) resolve() error {
	for _, name := range slices.Sorted(maps.Keys(d.Requires)) {
		if !token.MatchString(name) {
			return fmt.Errorf("%w: program.requires.name", ErrInvalid)
		}
		r := d.Requires[name]
		v := registeredMajors[name]
		if r.Min <= 0 || r.Max < r.Min || v < r.Min || v > r.Max {
			return &capabilityError{name}
		}
	}
	if _, ok := d.Requires["local_operators"]; !ok {
		return &capabilityError{"local_operators"}
	}
	if _, ok := d.Requires["cost_records"]; d.Estimate != nil && !ok {
		return &capabilityError{"cost_records"}
	}
	return nil
}
