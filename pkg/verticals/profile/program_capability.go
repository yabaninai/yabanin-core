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

// CapabilitySet describes installed host implementations; pack data cannot add entries.
type CapabilitySet struct {
	localOperators, costRecords, remoteLookup, remoteEvaluate int
}

// DefaultCapabilities describes a host running this package's local operators
// and cost records, and no remote service.
func DefaultCapabilities() CapabilitySet {
	return CapabilitySet{localOperators: 1, costRecords: 1}
}

// WithRemoteEvaluate returns c with remote_evaluate installed at major. A host
// grants it only when it discharges a program's service checks itself.
func (c CapabilitySet) WithRemoteEvaluate(major int) CapabilitySet {
	c.remoteEvaluate = major
	return c
}

func (c CapabilitySet) major(name string) int {
	switch name {
	case "local_operators":
		return c.localOperators
	case "cost_records":
		return c.costRecords
	case "remote_lookup":
		return c.remoteLookup
	case "remote_evaluate":
		return c.remoteEvaluate
	}
	return 0
}

type capabilityError struct {
	name     string
	required majorRange
}

func (e *capabilityError) Error() string {
	return fmt.Sprintf("%s: %s requires [%d,%d]", ErrCapability, e.name, e.required.Min, e.required.Max)
}
func (e *capabilityError) Unwrap() []error { return []error{ErrCapability, ErrInvalid} }

func (c CapabilitySet) require(name string, r majorRange) error {
	v := c.major(name)
	if r.Min <= 0 || v < r.Min || v > r.Max {
		return &capabilityError{name, r}
	}
	return nil
}

func (d *programDoc) resolve(host CapabilitySet) error {
	for _, name := range slices.Sorted(maps.Keys(d.Requires)) {
		if !token.MatchString(name) {
			return fmt.Errorf("%w: program.requires.name", ErrInvalid)
		}
		if err := host.require(name, d.Requires[name]); err != nil {
			return err
		}
	}
	if _, ok := d.Requires["local_operators"]; !ok {
		return &capabilityError{"local_operators", majorRange{1, 1}}
	}
	if _, ok := d.Requires["cost_records"]; d.Estimate != nil && !ok {
		return &capabilityError{"cost_records", majorRange{1, 1}}
	}
	return nil
}
