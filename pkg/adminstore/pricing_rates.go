package adminstore

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// maxPricingRate is the exact per-axis ceiling of the numeric(10,6) price
// columns: 9999.999999 USD per million tokens.
const maxPricingRate = 9999.999999

// ValidatePricingRate checks one per-million-token rate already held as a
// float64 against the column bounds: finite, non-negative and at most
// 9999.999999. field is the wire name so the error blames one axis. The
// value itself is compared: rounding it to micro-units first would accept a
// negative or overflowing rate that only looks in range.
func ValidatePricingRate(field string, rate float64) error {
	if math.IsNaN(rate) || math.IsInf(rate, 0) {
		return fmt.Errorf("%s must be a finite number", field)
	}
	if rate < 0 {
		return fmt.Errorf("%s must not be negative", field)
	}
	if rate > maxPricingRate {
		return fmt.Errorf("%s exceeds the numeric(10,6) column limit (max 9999.999999)", field)
	}
	return nil
}

// ValidatePricingRates validates every rate axis of a create payload.
func ValidatePricingRates(p CreatePricingParams) error {
	for _, r := range []struct {
		field string
		rate  float64
	}{
		{"input_per_m", p.InputPerM},
		{"output_per_m", p.OutputPerM},
		{"cache_write_per_m", p.CacheWritePerM},
		{"cache_read_per_m", p.CacheReadPerM},
	} {
		if err := ValidatePricingRate(r.field, r.rate); err != nil {
			return err
		}
	}
	return nil
}

// ValidatePricingUpdateRates validates the rate axes set by an update payload.
// Unset (nil) axes are skipped.
func ValidatePricingUpdateRates(p UpdatePricingParams) error {
	for _, r := range []struct {
		field string
		rate  *float64
	}{
		{"input_per_m", p.InputPerM},
		{"output_per_m", p.OutputPerM},
		{"cache_write_per_m", p.CacheWritePerM},
		{"cache_read_per_m", p.CacheReadPerM},
	} {
		if r.rate != nil {
			if err := ValidatePricingRate(r.field, *r.rate); err != nil {
				return err
			}
		}
	}
	return nil
}

// ParsePricingRate validates and converts one wire rate literal. Bounds are
// checked on the exact decimal before any float conversion, so a value that
// is negative or above 9999.999999 is refused even when rounding to
// micro-units or to float64 would pull it back into range. The conversion
// reads a normalized spelling of that same decimal (see pricingDecimal),
// never the literal as written, and passes no conversion error through: a
// significand and an exponent that offset each other still yield the value
// they denote. Callers handle omitted axes separately. An explicit null
// is an error: an unknown price must not be stored as a free one.
func ParsePricingRate(field string, raw json.RawMessage) (float64, error) {
	d, ok := parsePricingDecimal(string(raw))
	if !ok {
		return 0, fmt.Errorf("%s must be a number", field)
	}
	if err := d.validate(field); err != nil {
		return 0, err
	}
	value, err := d.float64()
	if err != nil {
		return 0, fmt.Errorf("%s must be a number", field)
	}
	return value, nil
}

// ValidatePricingRateText checks the exact decimal literal of one rate
// against the column bounds [0, 9999.999999]. It reads any decimal number
// and refuses everything else, null included, with the field name. JSON
// number grammar is the body decoder's check, not this one: a literal such
// as 01 is in range here and never reaches it through the handlers.
func ValidatePricingRateText(field, text string) error {
	d, ok := parsePricingDecimal(text)
	if !ok {
		return fmt.Errorf("%s must be a number", field)
	}
	return d.validate(field)
}

// The column ceiling as a decimal: 9999.999999 = 0.9999999999 × 10^4.
const (
	maxPricingRateDigits = "9999999999"
	maxPricingRatePoint  = 4
)

// pricingDecimal is a JSON number literal split exactly into its sign, its
// significant digits (no leading or trailing zeros) and the decimal
// exponent of its first digit: value = ±0.digits × 10^point. Zero has no
// digits.
type pricingDecimal struct {
	neg    bool
	digits string
	point  int
}

// validate checks the sign and the magnitude against the column bounds.
// Zero is in range whatever its sign or exponent.
func (d pricingDecimal) validate(field string) error {
	if d.digits == "" {
		return nil
	}
	if d.neg {
		return fmt.Errorf("%s must not be negative", field)
	}
	if d.exceeds(maxPricingRateDigits, maxPricingRatePoint) {
		return fmt.Errorf("%s exceeds the numeric(10,6) column limit (max 9999.999999)", field)
	}
	return nil
}

// float64 is the float64 nearest to the exact value, zero for no digits. It
// parses the normalized spelling (one significant digit before the point):
// converting the literal as written would underflow a long fraction or
// overflow a long integer before the exponent cancels it.
func (d pricingDecimal) float64() (float64, error) {
	if d.digits == "" {
		return 0, nil
	}
	mantissa := d.digits[:1]
	if len(d.digits) > 1 {
		mantissa += "." + d.digits[1:]
	}
	return strconv.ParseFloat(mantissa+"e"+strconv.Itoa(d.point-1), 64)
}

// exceeds reports whether d is greater than 0.maxDigits × 10^maxPoint.
// Different points order by magnitude; equal points compare digit by digit.
func (d pricingDecimal) exceeds(maxDigits string, maxPoint int) bool {
	if d.point != maxPoint {
		return d.point > maxPoint
	}
	return pricingDigitsCmp(d.digits, maxDigits) > 0
}

// pricingDigitsCmp compares two significant-digit strings as 0.d1d2… values
// of the same magnitude; the shorter string counts as zero-padded.
func pricingDigitsCmp(a, b string) int {
	for i := range max(len(a), len(b)) {
		if da, db := pricingDigit(a, i), pricingDigit(b, i); da != db {
			return cmp.Compare(da, db)
		}
	}
	return 0
}

func pricingDigit(s string, i int) byte {
	if i < len(s) {
		return s[i]
	}
	return '0'
}

// parsePricingDecimal parses a decimal number literal exactly, in time
// proportional to its length: the value is never materialized, so an
// extreme exponent cannot force a large computation.
func parsePricingDecimal(text string) (pricingDecimal, bool) {
	var d pricingDecimal
	text, d.neg = strings.CutPrefix(text, "-")
	exp := 0
	if i := strings.IndexAny(text, "eE"); i >= 0 {
		var ok bool
		if exp, ok = pricingExponent(text[i+1:]); !ok {
			return d, false
		}
		text = text[:i]
	}
	intPart, fracPart, hasFrac := strings.Cut(text, ".")
	digits := intPart + fracPart
	if intPart == "" || (hasFrac && fracPart == "") || !allDecimalDigits(digits) {
		return d, false
	}
	lead := len(digits) - len(strings.TrimLeft(digits, "0"))
	d.digits = strings.TrimRight(digits[lead:], "0")
	d.point = pricingPoint(len(intPart)-lead, exp)
	return d, true
}

// pricingExponentLimit stands in for an exponent or decimal position beyond
// any that matters: no mantissa that fits in a request body offsets it, so
// the clamp changes neither how the value compares against the column
// range nor its float64. Every clamped value is far outside the column in
// its own direction, and the limit fits the 32-bit int of every build
// target.
const pricingExponentLimit = 1 << 30

// pricingPoint is the decimal exponent of the first significant digit: the
// significand's own position plus the written exponent. The sum is taken in
// int64 and clamped before it becomes an int, so a position near a platform
// limit can never wrap into the opposite direction and pass the ceiling
// check as a tiny value.
func pricingPoint(position, exp int) int {
	sum := int64(position) + int64(exp)
	return int(min(max(sum, -pricingExponentLimit), pricingExponentLimit))
}

// pricingExponent parses the exponent of a decimal literal (the e is
// already removed), clamped to pricingExponentLimit whether or not it fits
// the platform int.
func pricingExponent(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	return min(max(n, -pricingExponentLimit), pricingExponentLimit), true
}

func allDecimalDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
