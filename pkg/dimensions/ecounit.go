package dimensions

// An internal eco unit is data: a versioned definition that converts an
// exact quantity of a declared CO2e unit into an organization's own unit.
// The definition cites one emission-factor version and inherits that
// factor's uncertainty class; it never claims one of its own. A unit
// balance is derived from recorded emission results only — never from
// money — and a conversion that is not an exact decimal is refused, never
// rounded.

import (
	"errors"
	"fmt"
	"math/big"
)

// ErrRatioInexact reports a conversion whose result needs more fractional
// digits than a Decimal holds; it is never rounded to fit.
var ErrRatioInexact = errors.New("dimensions: conversion is not an exact decimal at the fractional-digit limit")

// FactorReference names the emission-factor version an eco unit cites. The
// unit's uncertainty class is that factor's.
type FactorReference struct {
	ID      string `json:"factor_id"`
	Version int32  `json:"version"`
}

func (f FactorReference) validate() error {
	if err := ValidateIdentifier("factor_id", f.ID); err != nil {
		return err
	}
	if f.Version < 1 {
		return errors.New("dimensions: factor version must be positive")
	}
	return nil
}

// EcoUnitDefinition is one version of an internal eco unit as declared:
// CO2eQuantity of CO2eUnit per Per units, citing a factor version whose
// uncertainty class the admitted unit inherits.
type EcoUnitDefinition struct {
	Unit         string          `json:"unit"`
	Version      int32           `json:"version"`
	CO2eUnit     string          `json:"co2e_unit"`
	CO2eQuantity Decimal         `json:"co2e_quantity"`
	Per          Decimal         `json:"per"`
	Factor       FactorReference `json:"factor"`
}

// Validate checks a declared definition: a valid unit name and factor
// reference, a positive version, the grams-CO2e unit, and a positive exact
// quantity on both sides of the ratio. The never-set Decimal is refused
// like zero: a unit without a ratio converts nothing.
func (d EcoUnitDefinition) Validate() error {
	if err := ValidateIdentifier("unit", d.Unit); err != nil {
		return err
	}
	if d.Version < 1 {
		return errors.New("dimensions: unit version must be positive")
	}
	if d.CO2eUnit != GramsCO2e {
		return fmt.Errorf("dimensions: co2e_unit must be %q, got %q", GramsCO2e, d.CO2eUnit)
	}
	for _, side := range []struct {
		kind  string
		value Decimal
	}{{"co2e_quantity", d.CO2eQuantity}, {"per", d.Per}} {
		if side.value.digits == "" || IsZero(side.value) {
			return fmt.Errorf("dimensions: %s must be a positive exact decimal", side.kind)
		}
	}
	return d.Factor.validate()
}

// EcoUnit is one admitted unit version: the definition with the uncertainty
// class inherited from its factor reference. Bind is what assigns the
// class; nothing else in this package does.
type EcoUnit struct {
	EcoUnitDefinition
	Uncertainty Uncertainty `json:"uncertainty"`
}

// Bind admits d against pack. The factor reference must name one factor
// version the pack declares with a measured or modeled class, which the
// unit inherits. A factor the pack does not declare, or declares without a
// value, cannot lend a unit a class.
func (d EcoUnitDefinition) Bind(pack EmissionPack) (EcoUnit, error) {
	if err := d.Validate(); err != nil {
		return EcoUnit{}, err
	}
	if pack.pin.Digest == "" {
		return EcoUnit{}, errors.New("dimensions: zero EmissionPack is not an admitted document")
	}
	class, err := pack.classOf(d.Factor)
	if err != nil {
		return EcoUnit{}, err
	}
	return EcoUnit{EcoUnitDefinition: d, Uncertainty: class}, nil
}

// classOf returns the uncertainty class of the factor version ref names.
func (p EmissionPack) classOf(ref FactorReference) (Uncertainty, error) {
	for _, f := range p.factors {
		if f.id != ref.ID || f.version != ref.Version {
			continue
		}
		if f.class == UncertaintyUnknown {
			return "", fmt.Errorf("dimensions: factor %q version %d is declared without a value; a unit inherits no class from it", ref.ID, ref.Version)
		}
		return f.class, nil
	}
	return "", fmt.Errorf("dimensions: pack %q declares no factor %q version %d", p.pin.PackID, ref.ID, ref.Version)
}

// Validate checks an admitted unit: a valid definition and a quantified
// class, the only kind Bind produces.
func (u EcoUnit) Validate() error {
	if err := u.EcoUnitDefinition.Validate(); err != nil {
		return err
	}
	if u.Uncertainty == UncertaintyMeasured || u.Uncertainty == UncertaintyModeled {
		return nil
	}
	return fmt.Errorf("dimensions: eco unit uncertainty must be measured or modeled, got %q", string(u.Uncertainty))
}

// Convert returns the exact CO2e of quantity units: quantity × CO2eQuantity
// ÷ Per, in the unit's declared CO2e unit. A quotient beyond 38 significant
// digits is ErrOverflow and one that is not an exact decimal is
// ErrRatioInexact; neither is rounded. An absent quantity is an error, not
// zero.
func (u EcoUnit) Convert(quantity Decimal) (Decimal, error) {
	if err := u.Validate(); err != nil {
		return Decimal{}, err
	}
	if quantity.digits == "" {
		return Decimal{}, errors.New("dimensions: quantity is required: an absent quantity is unknown, never zero")
	}
	return scaleRatio(quantity, u.CO2eQuantity, u.Per)
}

// UnitBalance is the eco-unit quantity derived from the recorded emission
// results of one organization and tenant. CO2e is the exact sum the
// Quantity was converted from, Results the number of exact results in it,
// and Excluded the number of results in the CO2e unit that carry no exact
// quantity: they are not part of the balance, so a balance with Excluded > 0
// is not the organization's whole emission record.
type UnitBalance struct {
	Unit        string          `json:"unit"`
	Version     int32           `json:"version"`
	Uncertainty Uncertainty     `json:"uncertainty"`
	Factor      FactorReference `json:"factor"`
	CO2e        Decimal         `json:"co2e"`
	Quantity    Decimal         `json:"quantity"`
	Results     int             `json:"results"`
	Excluded    int             `json:"excluded"`
}

// Balance derives the unit balance of results, the recorded emission results
// of one organization and tenant. A result of another unit — money or any
// other meter — is an error: nothing but a recorded CO2e result derives a
// balance. An estimated or unknown result carries no exact quantity and is
// counted in Excluded, never summed. The exact results are summed once and
// converted once, exactly; no result at all is the known zero.
func (u EcoUnit) Balance(results []Component) (UnitBalance, error) {
	if err := u.Validate(); err != nil {
		return UnitBalance{}, err
	}
	b := UnitBalance{
		Unit: u.Unit, Version: u.Version, Uncertainty: u.Uncertainty, Factor: u.Factor,
		CO2e: Decimal{digits: "0"},
	}
	for i, c := range results {
		if c.Unit != u.CO2eUnit {
			return UnitBalance{}, fmt.Errorf("dimensions: results[%d]: unit %q is not %q; only recorded emission results derive a balance, never money or another unit", i, c.Unit, u.CO2eUnit)
		}
		if c.Precision != PrecisionExact {
			b.Excluded++
			continue
		}
		if c.Quantity == nil {
			return UnitBalance{}, fmt.Errorf("dimensions: results[%d]: exact result has no quantity", i)
		}
		sum, err := Add(b.CO2e, *c.Quantity)
		if err != nil {
			return UnitBalance{}, err
		}
		b.CO2e = sum
		b.Results++
	}
	quantity, err := scaleRatio(b.CO2e, u.Per, u.CO2eQuantity)
	if err != nil {
		return UnitBalance{}, err
	}
	b.Quantity = quantity
	return b, nil
}

// scaleRatio returns x×num÷den exactly. The quotient is taken at the
// largest scale a Decimal holds, so a remainder means the value has no exact
// decimal form there (ErrRatioInexact); a quotient beyond 38 significant
// digits is ErrOverflow. Neither is rounded.
func scaleRatio(x, num, den Decimal) (Decimal, error) {
	p := new(big.Int).Mul(digitsOf(x), digitsOf(num))
	q := digitsOf(den)
	// shift is the fractional digits the ratio carries before scaling.
	shift := x.scale + num.scale - den.scale
	if shift > 0 {
		q.Mul(q, pow10(shift))
	} else {
		p.Mul(p, pow10(-shift))
	}
	p.Mul(p, pow10(maxFractionalDigits))
	quotient, rest := new(big.Int), new(big.Int)
	quotient.QuoRem(p, q, rest)
	if rest.Sign() != 0 {
		return Decimal{}, fmt.Errorf("%w: %s × %s ÷ %s", ErrRatioInexact, x, num, den)
	}
	out := newDecimal(quotient.String(), maxFractionalDigits)
	if out.significantDigits() > maxSignificantDigits {
		return Decimal{}, fmt.Errorf("%w: %s × %s ÷ %s", ErrOverflow, x, num, den)
	}
	return out, nil
}
