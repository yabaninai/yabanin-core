package adminstore

// Calculation methods are data. The admitted document bytes are stored once
// per organization, id and version and are never updated, so a result that
// carries a version's digest can always be recomputed from that version.
// Applying a method appends a new component; a reported result is never
// rewritten.

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

// methodSourceKind marks a component a method produced; its source_ref
// repeats the component id, which already names the method and observations.
const methodSourceKind = "dimensional_method"

// methodResultIDPrefix opens every method result identity.
const methodResultIDPrefix = "calc:"

// dimensionalMethodInsertSQL stores a version once; a stored (id, version)
// is left to the load that follows.
const dimensionalMethodInsertSQL = `INSERT INTO dimensional_methods (org_id, method_id, version, document) VALUES ($1, $2, $3, $4) ON CONFLICT (org_id, method_id, version) DO NOTHING`

// dimensionalMethodLoadSQL reads one version inside the org scope.
const dimensionalMethodLoadSQL = `SELECT document FROM dimensional_methods WHERE org_id = $1 AND method_id = $2 AND version = $3`

// dimensionalObservationSQL reads one delivered observation by its delivery
// identity inside the org and tenant. Its two closing predicates each
// exclude a method result: method_inputs marks the result in the
// transaction that stores it, and the source kind ($5) still marks it once
// a downgrade and re-upgrade have dropped that binding.
const dimensionalObservationSQL = `SELECT ` + dimensionalComponentColumns + ` FROM dimensional_components
	WHERE org_id = $1 AND tenant_id = $2 AND event_id = $3 AND component_id = $4
		AND method_inputs IS NULL AND source_kind <> $5`

// dimensionalMethodResultWhere names one result row by its full delivery
// identity. The tenant is part of the key: a bind or a replay comparison
// never reaches another tenant's row.
const dimensionalMethodResultWhere = `org_id = $1 AND tenant_id = $2 AND event_id = $3 AND component_id = $4`

// dimensionalMethodBindSQL records the observation set on the row this
// transaction just inserted; method_inputs IS NULL keeps it write-once.
const dimensionalMethodBindSQL = `UPDATE dimensional_components SET method_inputs = $5::jsonb WHERE ` +
	dimensionalMethodResultWhere + ` AND method_inputs IS NULL`

// dimensionalMethodCompareSQL asks whether the stored row carries exactly
// this application's observation set.
const dimensionalMethodCompareSQL = `SELECT method_inputs IS NOT DISTINCT FROM $5::jsonb FROM dimensional_components WHERE ` +
	dimensionalMethodResultWhere

// refuseMethodProvenance rejects a delivered component that claims what only
// applying a method stores: the method source kind, or a result identity. A
// result is recomputable from its registered document and bound observation
// set; a delivered row carrying either would read as a result that was
// never computed, and could take a result's identity before the method
// stores it.
func refuseMethodProvenance(c dimensions.Component) error {
	var problems []string
	if c.SourceKind == methodSourceKind {
		problems = append(problems, fmt.Sprintf("source_kind %q is written only by applying a calculation method", methodSourceKind))
	}
	for _, f := range []struct{ kind, value string }{{"event_id", c.EventID}, {"component_id", c.ComponentID}} {
		if strings.HasPrefix(f.value, methodResultIDPrefix) {
			problems = append(problems, fmt.Sprintf("%s %q carries the method result prefix %q, which a delivery never does", f.kind, f.value, methodResultIDPrefix))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return &dimensions.ValidationError{Problems: problems}
}

// RegisterDimensionalMethod admits the exact bytes of raw as one method
// version. Registering the same bytes again returns the same pin. Different
// bytes for a stored (id, version) are refused: results already carry that
// version's digest.
func (s *Store) RegisterDimensionalMethod(ctx context.Context, orgID string, raw []byte) (dimensions.MethodPin, error) {
	org, err := CanonicalOrgID(orgID)
	if err != nil {
		return dimensions.MethodPin{}, err
	}
	m, err := dimensions.ParseMethod(raw)
	if err != nil {
		return dimensions.MethodPin{}, err
	}
	pin := m.Pin()
	err = s.withPolicyTx(ctx, org, func(tx auditTx) error {
		return admitDimensionalMethod(ctx, tx, org, pin, raw)
	})
	if err != nil {
		return dimensions.MethodPin{}, err
	}
	return pin, nil
}

func admitDimensionalMethod(ctx context.Context, tx auditTx, org string, pin dimensions.MethodPin, raw []byte) error {
	tag, err := tx.Exec(ctx, dimensionalMethodInsertSQL, org, pin.MethodID, pin.Version, raw)
	if err != nil {
		return fmt.Errorf("store dimensional method %q: %w", pin.MethodID, err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	stored, err := loadDimensionalMethod(ctx, tx, org, pin.MethodID, pin.Version)
	if err != nil {
		return err
	}
	if stored.Pin() != pin {
		return fmt.Errorf("dimensional method %q version %d is immutable: it is stored with digest %s, not %s", pin.MethodID, pin.Version, stored.Pin().Digest, pin.Digest)
	}
	return nil
}

// loadDimensionalMethod re-admits the stored bytes. A document that no
// longer parses, or that is stored under an identity it does not declare, is
// refused. Callers compare the resulting digest with the pin they were given.
func loadDimensionalMethod(ctx context.Context, tx auditTx, org, methodID string, version int32) (dimensions.Method, error) {
	var raw []byte
	err := tx.QueryRow(ctx, dimensionalMethodLoadSQL, org, methodID, version).Scan(&raw)
	if err != nil {
		return dimensions.Method{}, fmt.Errorf("load dimensional method %q version %d: %w", methodID, version, err)
	}
	m, err := dimensions.ParseMethod(raw)
	if err != nil {
		return dimensions.Method{}, err
	}
	if m.Pin().Version != version || m.Pin().MethodID != methodID {
		return dimensions.Method{}, fmt.Errorf("dimensional method %q version %d is stored under another identity", methodID, version)
	}
	return m, nil
}

// ObservationRef identifies one stored observation by its delivery identity.
type ObservationRef struct {
	EventID     string `json:"event_id"`
	ComponentID string `json:"component_id"`
}

// MethodBinding binds the stored observations of one named method input.
type MethodBinding struct {
	Input string           `json:"input"`
	Refs  []ObservationRef `json:"refs"`
}

// ApplyDimensionalMethod evaluates one admitted method version over stored
// observations and appends the result as a new component, in one transaction.
// The identity of a result is the method digest plus the ordered observation
// set: applying the same method to the same observations again returns the
// stored result instead of a second row, and a stored result is never
// updated. corrects optionally names the stored component the result
// supersedes, as an explicit correction. The identity leaves corrects out,
// so a correction over an observation set this version already applied is a
// replay conflict, never a second result: a correction binds another
// observation set, or another method version. Bindings are checked in full
// before the transaction opens; a refused application reads nothing.
func (s *Store) ApplyDimensionalMethod(ctx context.Context, orgID, tenantID string, pin dimensions.MethodPin, bindings []MethodBinding, corrects string) (dimensions.Component, error) {
	org, err := CanonicalOrgID(orgID)
	if err != nil {
		return dimensions.Component{}, err
	}
	if err := dimensions.ValidateIdentifier("tenant_id", tenantID); err != nil {
		return dimensions.Component{}, err
	}
	ordered, err := canonicalBindings(bindings)
	if err != nil {
		return dimensions.Component{}, err
	}
	binding, err := json.Marshal(ordered)
	if err != nil {
		return dimensions.Component{}, err
	}
	var result dimensions.Component
	err = s.withPolicyTx(ctx, org, func(tx auditTx) error {
		m, err := loadDimensionalMethod(ctx, tx, org, pin.MethodID, pin.Version)
		if err != nil {
			return err
		}
		if m.Pin() != pin {
			return fmt.Errorf("dimensional method %q version %d is stored with digest %s, not %s", pin.MethodID, pin.Version, m.Pin().Digest, pin.Digest)
		}
		inputs, err := loadMethodObservations(ctx, tx, org, tenantID, ordered)
		if err != nil {
			return err
		}
		calculated, err := m.Evaluate(inputs)
		if err != nil {
			return err
		}
		result = derivedComponent(inputs, calculated, binding, corrects)
		return persistMethodResult(ctx, tx, org, result, binding)
	})
	if err != nil {
		return dimensions.Component{}, err
	}
	return result, nil
}

// canonicalBindings orders the bindings by input name and each input's
// references by identity, so one observation set has exactly one spelling
// wherever the caller listed it. Every identity must be valid; an input
// never binds the same observation twice, an observation feeds at most one
// input (bound twice it would be counted twice), and one application binds
// at most MaxMethodObservations observations in total.
func canonicalBindings(bindings []MethodBinding) ([]MethodBinding, error) {
	ordered := slices.Clone(bindings)
	slices.SortFunc(ordered, func(a, b MethodBinding) int { return strings.Compare(a.Input, b.Input) })
	bound := 0
	fed := make(map[ObservationRef]string)
	for i, b := range ordered {
		if err := dimensions.ValidateIdentifier("input", b.Input); err != nil {
			return nil, err
		}
		if i > 0 && ordered[i-1].Input == b.Input {
			return nil, fmt.Errorf("input %q is bound twice", b.Input)
		}
		refs, err := canonicalRefs(b.Input, b.Refs)
		if err != nil {
			return nil, err
		}
		bound += len(refs)
		if bound > dimensions.MaxMethodObservations {
			return nil, fmt.Errorf("one application binds at most %d observations, got %d", dimensions.MaxMethodObservations, bound)
		}
		for _, r := range refs {
			if other, twice := fed[r]; twice {
				return nil, fmt.Errorf("observation (%s, %s) feeds input %q and input %q; one observation feeds one input", r.EventID, r.ComponentID, other, b.Input)
			}
			fed[r] = b.Input
		}
		ordered[i].Refs = refs
	}
	return ordered, nil
}

func canonicalRefs(input string, refs []ObservationRef) ([]ObservationRef, error) {
	if len(refs) < 1 || len(refs) > dimensions.MaxMethodObservations {
		return nil, fmt.Errorf("input %q binds %d observations; one input binds 1..%d", input, len(refs), dimensions.MaxMethodObservations)
	}
	ordered := slices.Clone(refs)
	slices.SortFunc(ordered, func(a, b ObservationRef) int {
		if n := strings.Compare(a.EventID, b.EventID); n != 0 {
			return n
		}
		return strings.Compare(a.ComponentID, b.ComponentID)
	})
	for i, r := range ordered {
		if err := dimensions.ValidateIdentifier("event_id", r.EventID); err != nil {
			return nil, err
		}
		if err := dimensions.ValidateIdentifier("component_id", r.ComponentID); err != nil {
			return nil, err
		}
		if i > 0 && ordered[i-1] == r {
			return nil, fmt.Errorf("input %q binds observation (%s, %s) twice", input, r.EventID, r.ComponentID)
		}
	}
	return ordered, nil
}

// loadMethodObservations reads every bound observation inside the org and
// tenant. Only directly delivered rows qualify: a method never consumes a
// method's result, so every result traces back to observations.
func loadMethodObservations(ctx context.Context, tx auditTx, org, tenant string, bindings []MethodBinding) ([]dimensions.MethodInputValues, error) {
	inputs := make([]dimensions.MethodInputValues, 0, len(bindings))
	for _, b := range bindings {
		samples := make([]dimensions.Component, 0, len(b.Refs))
		for _, r := range b.Refs {
			c, err := scanDimensionalComponent(tx.QueryRow(ctx, dimensionalObservationSQL, org, tenant, r.EventID, r.ComponentID, methodSourceKind))
			if err != nil {
				return nil, fmt.Errorf("load observation (%s, %s): %w", r.EventID, r.ComponentID, err)
			}
			samples = append(samples, c)
		}
		inputs = append(inputs, dimensions.MethodInputValues{Name: b.Input, Samples: samples})
	}
	return inputs, nil
}

// derivedComponent shapes one evaluation into a stored component. Its event
// and component identity is the digest of the method and of the observation
// set, so the same application always names the same row. The method id is
// the meter; the digest and the version are the stored provenance.
func derivedComponent(inputs []dimensions.MethodInputValues, r dimensions.MethodResult, binding []byte, corrects string) dimensions.Component {
	id := methodResultIDPrefix + fmt.Sprintf("%x", sha256.Sum256(append([]byte(r.Digest+":"), binding...)))
	first := inputs[0].Samples[0]
	// A result cannot predate what it was computed from.
	eventTime := latestInstant(inputs, func(c dimensions.Component) time.Time { return c.EventTime })
	effectiveTime := latestInstant(inputs, func(c dimensions.Component) time.Time { return c.EffectiveTime })
	return dimensions.Component{
		TenantID: first.TenantID, RequestID: first.RequestID, TaskID: first.TaskID,
		EventID: id, ComponentID: id,
		Meter: r.MethodID, Unit: r.Unit, Quantity: &r.Quantity,
		Method: r.MethodID, Formula: r.Digest, FactorVersion: strconv.FormatInt(int64(r.Version), 10),
		SourceKind: methodSourceKind, SourceRef: id,
		Boundary:  dimensions.BoundaryAllocation,
		Precision: dimensions.PrecisionExact,
		Lifecycle: resultLifecycle(inputs, corrects),
		EventTime: eventTime, EffectiveTime: effectiveTime,
		CorrectsComponentID: corrects,
		CoverageMeters:      coverageFor(corrects, r.MethodID),
	}
}

// resultLifecycle: a correction supersedes; otherwise the result is only as
// settled as its observations — one provisional observation keeps it
// provisional.
func resultLifecycle(inputs []dimensions.MethodInputValues, corrects string) dimensions.Lifecycle {
	if corrects != "" {
		return dimensions.LifecycleCorrected
	}
	for _, b := range inputs {
		for _, c := range b.Samples {
			if c.Lifecycle == dimensions.LifecycleProvisional {
				return dimensions.LifecycleProvisional
			}
		}
	}
	return dimensions.LifecycleFinal
}

// coverageFor: a correction states which meter it re-measures.
func coverageFor(corrects, meter string) []string {
	if corrects == "" {
		return nil
	}
	return []string{meter}
}

// latestInstant returns the latest instant of every observation: a result
// cannot predate what it was computed from.
func latestInstant(inputs []dimensions.MethodInputValues, instant func(dimensions.Component) time.Time) time.Time {
	latest := instant(inputs[0].Samples[0])
	for _, b := range inputs {
		for _, c := range b.Samples {
			if t := instant(c); t.After(latest) {
				latest = t
			}
		}
	}
	return latest
}

// persistMethodResult stores the result through the delivery-replay protocol
// and records the observation set it was computed from. A fresh row gets its
// binding in the same transaction, once. An existing row — the identity skip
// of an exact replay, since the identity already includes the observation
// set — must carry that same binding: a row that lost it (a downgrade and
// re-upgrade drop the column) cannot be verified and is refused.
func persistMethodResult(ctx context.Context, tx auditTx, org string, c dimensions.Component, binding []byte) error {
	if err := c.Validate(); err != nil {
		return fmt.Errorf("derived component: %w", err)
	}
	fresh, err := storeDimensionalComponent(ctx, tx, org, c)
	if err != nil {
		return err
	}
	args := []any{org, c.TenantID, c.EventID, c.ComponentID, string(binding)}
	if fresh {
		tag, err := tx.Exec(ctx, dimensionalMethodBindSQL, args...)
		if err != nil {
			return fmt.Errorf("bind method inputs of component %q: %w", c.ComponentID, err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("bind method inputs of component %q: modified %d rows", c.ComponentID, tag.RowsAffected())
		}
		return nil
	}
	var same bool
	err = tx.QueryRow(ctx, dimensionalMethodCompareSQL, args...).Scan(&same)
	if err != nil {
		return fmt.Errorf("compare method inputs of component %q: %w", c.ComponentID, err)
	}
	if !same {
		return fmt.Errorf("component %q is already stored with another observation set", c.ComponentID)
	}
	return nil
}
