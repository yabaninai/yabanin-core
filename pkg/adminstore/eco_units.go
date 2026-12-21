package adminstore

// Internal eco units over the store. A unit version is admitted once per
// organization with the uncertainty class of the factor it cites and is
// never updated: a changed ratio lands as the next version. Balances are
// not stored. They are derived at read time from the recorded emission
// results of the organization and tenant, so nothing but a recorded result
// can move one.

import (
	"context"
	"errors"
	"fmt"

	"github.com/reireirei/yabanin/pkg/dimensions"
)

// ecoUnitColumns is the explicit SELECT list of one unit version.
const ecoUnitColumns = `unit, version, co2e_unit, co2e_quantity_text, per_text, factor_id, factor_version, uncertainty_class`

// ecoUnitInsertSQL stores a version once; a stored (unit, version) is left
// to the load that follows.
const ecoUnitInsertSQL = `INSERT INTO eco_units (org_id, unit, version, co2e_unit, co2e_quantity_text, per_text, factor_id, factor_version, uncertainty_class) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT (org_id, unit, version) DO NOTHING`

// ecoUnitLoadSQL reads one version inside the org scope.
const ecoUnitLoadSQL = `SELECT ` + ecoUnitColumns + ` FROM eco_units WHERE org_id = $1 AND unit = $2 AND version = $3`

// dimensionalEmissionResultsSQL reads the recorded emission results of one
// tenant inside the org scope: every row in the unit, except one that a
// stored correction supersedes (its successor counts instead). Money and
// every other unit never match the unit predicate.
const dimensionalEmissionResultsSQL = `SELECT ` + dimensionalComponentColumns + ` FROM dimensional_components c
	WHERE c.org_id = $1 AND c.tenant_id = $2 AND c.unit = $3
		AND NOT EXISTS (SELECT 1 FROM dimensional_components s
			WHERE s.org_id = c.org_id AND s.tenant_id = c.tenant_id
				AND s.corrects_event_id = c.event_id AND s.corrects_component_id = c.component_id)`

// RegisterEcoUnit admits def against pack and stores it as one unit version
// of the organization, carrying the uncertainty class of the factor version
// it cites. Registering the same definition again returns the stored version
// and writes nothing; another definition for a stored (unit, version) is
// refused, because balances already derive from that ratio. The bool
// reports whether a new row was written.
func (s *Store) RegisterEcoUnit(ctx context.Context, orgID string, def dimensions.EcoUnitDefinition, pack dimensions.EmissionPack) (dimensions.EcoUnit, bool, error) {
	org, err := CanonicalOrgID(orgID)
	if err != nil {
		return dimensions.EcoUnit{}, false, err
	}
	unit, err := def.Bind(pack)
	if err != nil {
		return dimensions.EcoUnit{}, false, err
	}
	var stored dimensions.EcoUnit
	var created bool
	err = s.withPolicyTx(ctx, org, func(tx auditTx) error {
		next, wrote, err := admitEcoUnit(ctx, tx, org, unit)
		stored, created = next, wrote
		return err
	})
	if err != nil {
		return dimensions.EcoUnit{}, false, err
	}
	return stored, created, nil
}

func admitEcoUnit(ctx context.Context, tx auditTx, org string, unit dimensions.EcoUnit) (dimensions.EcoUnit, bool, error) {
	quantity, per := decimalToText(&unit.CO2eQuantity), decimalToText(&unit.Per)
	tag, err := tx.Exec(ctx, ecoUnitInsertSQL, org, unit.Unit, unit.Version, unit.CO2eUnit,
		*quantity, *per, unit.Factor.ID, unit.Factor.Version, unit.Uncertainty)
	if err != nil {
		return dimensions.EcoUnit{}, false, fmt.Errorf("store eco unit %q version %d: %w", unit.Unit, unit.Version, err)
	}
	if tag.RowsAffected() == 1 {
		return unit, true, nil
	}
	stored, err := loadEcoUnit(ctx, tx, org, unit.Unit, unit.Version)
	if err != nil {
		return dimensions.EcoUnit{}, false, err
	}
	if stored != unit {
		return dimensions.EcoUnit{}, false, fmt.Errorf("eco unit %q version %d is immutable: it is stored with another ratio, factor or uncertainty class", unit.Unit, unit.Version)
	}
	return stored, false, nil
}

// loadEcoUnit reads one stored version and re-admits it through the unit
// contract, so a row that no longer parses is refused, not read.
func loadEcoUnit(ctx context.Context, tx auditTx, org, unit string, version int32) (dimensions.EcoUnit, error) {
	var u dimensions.EcoUnit
	var quantity, per *string
	err := tx.QueryRow(ctx, ecoUnitLoadSQL, org, unit, version).Scan(
		&u.Unit, &u.Version, &u.CO2eUnit, &quantity, &per, &u.Factor.ID, &u.Factor.Version, &u.Uncertainty)
	if err != nil {
		return dimensions.EcoUnit{}, fmt.Errorf("load eco unit %q version %d: %w", unit, version, err)
	}
	if u.CO2eQuantity, err = requiredDecimal("co2e_quantity_text", quantity); err != nil {
		return dimensions.EcoUnit{}, fmt.Errorf("stored eco unit %q version %d: %w", unit, version, err)
	}
	if u.Per, err = requiredDecimal("per_text", per); err != nil {
		return dimensions.EcoUnit{}, fmt.Errorf("stored eco unit %q version %d: %w", unit, version, err)
	}
	if err := u.Validate(); err != nil {
		return dimensions.EcoUnit{}, fmt.Errorf("stored row fails the eco unit contract: %w", err)
	}
	return u, nil
}

// requiredDecimal parses one stored decimal text that must be present: an
// absent cell, or one that no longer parses, is a corrupted-row error.
func requiredDecimal(column string, text *string) (dimensions.Decimal, error) {
	d, present, err := decimalFromText(text)
	if err != nil {
		return dimensions.Decimal{}, fmt.Errorf("%s: %w", column, err)
	}
	if !present {
		return dimensions.Decimal{}, fmt.Errorf("%s is absent", column)
	}
	return *d, nil
}

// EcoUnitBalance derives the balance of one stored unit version from the
// recorded emission results of the organization and tenant. The read is
// scoped to both: another organization's unit version or another tenant's
// results are never read. A result a stored correction supersedes is left
// out and its successor counts; an estimated or unknown result is reported
// in Excluded, never summed.
func (s *Store) EcoUnitBalance(ctx context.Context, orgID, tenantID, unit string, version int32) (dimensions.UnitBalance, error) {
	org, err := CanonicalOrgID(orgID)
	if err != nil {
		return dimensions.UnitBalance{}, err
	}
	if err := dimensions.ValidateIdentifier("tenant_id", tenantID); err != nil {
		return dimensions.UnitBalance{}, err
	}
	if err := dimensions.ValidateIdentifier("unit", unit); err != nil {
		return dimensions.UnitBalance{}, err
	}
	if version < 1 {
		return dimensions.UnitBalance{}, errors.New("unit version must be positive")
	}
	var balance dimensions.UnitBalance
	err = s.withPolicyTx(ctx, org, func(tx auditTx) error {
		var err error
		balance, err = deriveEcoUnitBalance(ctx, tx, org, tenantID, unit, version)
		return err
	})
	if err != nil {
		return dimensions.UnitBalance{}, err
	}
	return balance, nil
}

func deriveEcoUnitBalance(ctx context.Context, tx auditTx, org, tenantID, unit string, version int32) (dimensions.UnitBalance, error) {
	stored, err := loadEcoUnit(ctx, tx, org, unit, version)
	if err != nil {
		return dimensions.UnitBalance{}, err
	}
	results, err := loadEmissionResults(ctx, tx, org, tenantID, stored.CO2eUnit)
	if err != nil {
		return dimensions.UnitBalance{}, err
	}
	return stored.Balance(results)
}

// loadEmissionResults reads every recorded result of the tenant in unit.
func loadEmissionResults(ctx context.Context, tx auditTx, org, tenantID, unit string) ([]dimensions.Component, error) {
	rows, err := tx.Query(ctx, dimensionalEmissionResultsSQL, org, tenantID, unit)
	if err != nil {
		return nil, fmt.Errorf("load emission results: %w", err)
	}
	var results []dimensions.Component
	if err := collectDimensionalComponents(rows, &results); err != nil {
		return nil, err
	}
	return results, nil
}
