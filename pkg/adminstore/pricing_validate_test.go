package adminstore

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every rate axis is bounds-checked against the numeric(10,6) column:
// finite, non-negative and at most 9999.999999 per million tokens.

func TestValidatePricingRate(t *testing.T) {
	tests := []struct {
		name    string
		rate    float64
		wantErr string // empty means accepted
	}{
		{name: "zero is accepted", rate: 0},
		{name: "one cent micro-rate is accepted", rate: 0.000001},
		{name: "typical rate is accepted", rate: 2.5},
		{name: "column limit is accepted", rate: 9999.999999},
		{name: "negative rate is rejected", rate: -0.5, wantErr: "must not be negative"},
		{name: "negative below one micro-unit is rejected", rate: -0.0000001, wantErr: "must not be negative"},
		{name: "overflowing rate is rejected", rate: 10000, wantErr: "exceeds the numeric(10,6) column limit"},
		{name: "overflowing by a tenth of a micro-unit is rejected", rate: 9999.9999991, wantErr: "exceeds the numeric(10,6) column limit"},
		{name: "far overflowing rate is rejected", rate: 1e12, wantErr: "exceeds the numeric(10,6) column limit"},
		{name: "just over the limit is rejected", rate: 9999.9999996, wantErr: "exceeds the numeric(10,6) column limit"},
		{name: "NaN is rejected", rate: math.NaN(), wantErr: "must be a finite number"},
		{name: "+Inf is rejected", rate: math.Inf(1), wantErr: "must be a finite number"},
		{name: "-Inf is rejected", rate: math.Inf(-1), wantErr: "must be a finite number"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePricingRate("input_per_m", tt.rate)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "input_per_m", "the error must name the axis")
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidatePricingRates(t *testing.T) {
	tests := []struct {
		name    string
		params  CreatePricingParams
		wantErr string // empty means accepted
	}{
		{
			name:    "valid axes are accepted",
			params:  CreatePricingParams{InputPerM: 0.5, OutputPerM: 10, CacheWritePerM: 1.25, CacheReadPerM: 0.001},
			wantErr: "",
		},
		{
			name:    "input rate negative",
			params:  CreatePricingParams{OutputPerM: 10, InputPerM: -1},
			wantErr: "input_per_m",
		},
		{
			name:    "output rate negative",
			params:  CreatePricingParams{InputPerM: 1, OutputPerM: -0.5},
			wantErr: "output_per_m",
		},
		{
			name:    "cache write rate overflowing",
			params:  CreatePricingParams{InputPerM: 1, CacheWritePerM: 10000},
			wantErr: "cache_write_per_m",
		},
		{
			name:    "cache read rate overflowing",
			params:  CreatePricingParams{InputPerM: 1, CacheReadPerM: 1e9},
			wantErr: "cache_read_per_m",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePricingRates(tt.params)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidatePricingUpdateRates(t *testing.T) {
	t.Run("unset axes are skipped", func(t *testing.T) {
		require.NoError(t, ValidatePricingUpdateRates(UpdatePricingParams{}))
	})
	t.Run("set valid axis is accepted", func(t *testing.T) {
		require.NoError(t, ValidatePricingUpdateRates(UpdatePricingParams{InputPerM: ptr64(3.75)}))
	})
	t.Run("set invalid axis is rejected", func(t *testing.T) {
		err := ValidatePricingUpdateRates(UpdatePricingParams{OutputPerM: ptr64(-1)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "output_per_m")
	})
	t.Run("valid axis does not mask an invalid one", func(t *testing.T) {
		err := ValidatePricingUpdateRates(UpdatePricingParams{
			InputPerM:      ptr64(3.75),
			CacheWritePerM: ptr64(10000),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cache_write_per_m")
	})
}

// Wire literals are checked as exact decimals: the column interval is
// [0, 9999.999999] on the number the client wrote, before any rounding.
func TestValidatePricingRateText(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		wantErr string // empty means accepted
	}{
		{name: "zero", text: "0"},
		{name: "negative zero is zero", text: "-0"},
		{name: "negative zero with fraction", text: "-0.0"},
		{name: "zero times a huge exponent", text: "0e99999999999999999999"},
		{name: "micro-unit", text: "0.000001"},
		{name: "typical rate", text: "2.5"},
		{name: "exponent notation", text: "1e3"},
		{name: "exponent with plus and capital E", text: "1E+3"},
		{name: "fraction with exponent", text: "2.5e0"},
		{name: "trailing zeros beyond the limit", text: "9999.9999990000"},
		{name: "column limit", text: "9999.999999"},
		{name: "column limit written with leading zeros", text: "09999.999999"},
		{name: "tiny positive value", text: "1e-9"},
		{name: "tiny negative value", text: "-0.0000001", wantErr: "must not be negative"},
		{name: "tiny negative value in exponent notation", text: "-1e-400", wantErr: "must not be negative"},
		{name: "negative in exponent notation", text: "-0.5e1", wantErr: "must not be negative"},
		{name: "a tenth of a micro-unit over the limit", text: "9999.9999991", wantErr: "exceeds the numeric(10,6) column limit"},
		{name: "excess invisible to float64", text: "9999.99999900000000001", wantErr: "exceeds the numeric(10,6) column limit"},
		{name: "trailing zero makes ten thousand", text: "10000.0", wantErr: "exceeds the numeric(10,6) column limit"},
		{name: "exponent notation over the limit", text: "1e4", wantErr: "exceeds the numeric(10,6) column limit"},
		{name: "huge value", text: "1e309", wantErr: "exceeds the numeric(10,6) column limit"},
		{name: "absurd exponent", text: "1e99999999999999999999", wantErr: "exceeds the numeric(10,6) column limit"},
		{name: "exponent at the int64 limit", text: "1e9223372036854775807", wantErr: "exceeds the numeric(10,6) column limit"},
		{name: "exponent at the int64 limit with a two-digit mantissa", text: "10e9223372036854775807", wantErr: "exceeds the numeric(10,6) column limit"},
		{name: "tiny value with an exponent at the int64 floor", text: "0.01e-9223372036854775808"},
		{name: "null", text: "null", wantErr: "must be a number"},
		{name: "quoted number", text: `"1"`, wantErr: "must be a number"},
		{name: "boolean", text: "true", wantErr: "must be a number"},
		{name: "empty", text: "", wantErr: "must be a number"},
		{name: "bare sign", text: "-", wantErr: "must be a number"},
		{name: "dangling fraction", text: "1.", wantErr: "must be a number"},
		{name: "dangling exponent", text: "1e", wantErr: "must be a number"},
		{name: "two exponents", text: "1e1e1", wantErr: "must be a number"},
		{name: "hexadecimal", text: "0x10", wantErr: "must be a number"},
		{name: "plus sign is not JSON", text: "+1", wantErr: "must be a number"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePricingRateText("cache_read_per_m", tt.text)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cache_read_per_m", "the error must name the axis")
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// The expected verdict and the expected value are derived independently
// from an exact rational (big.Rat), never from the parser under test: an
// accepted literal converts to the float64 nearest to that rational.
func TestValidatePricingRateText_AgreesWithExactRational(t *testing.T) {
	literals := []string{
		"0", "-0", "1", "-1", "2.5", "0.5", "10", "100", "9999", "9999.999999",
		"9999.999998", "9999.9999990", "9999.99999900", "9999.9999990000000000001",
		"0.0000001", "-0.0000001", "0.0000004999999", "0.0000005", "0.0000005000001",
		"1e3", "1e4", "1e-3", "9.99999999e3", "1e-9", "1e-400", "-1e-400", "-1e-401",
		"123456789012345678901234567890", "0.123456789012345678901234567890",
		"1e309", "-1e309", "3.14159", "2.718281828459045", "1e0", "1E0", "1e+0",
		"25e-1", "250e-2", "025e-1", "9999999999e-6", "99999999991e-7", "9999999999e-7",
		"12345678e-23", "9999999999e-400", "7e-30",
	}
	maxRat, ok := new(big.Rat).SetString("9999.999999")
	require.True(t, ok)
	for _, text := range literals {
		t.Run(text, func(t *testing.T) {
			want, ok := new(big.Rat).SetString(text)
			require.True(t, ok, "oracle input must be an exact rational")
			var wantErr string
			switch {
			case want.Sign() < 0:
				wantErr = "must not be negative"
			case want.Cmp(maxRat) > 0:
				wantErr = "exceeds the numeric(10,6) column limit"
			}
			err := ValidatePricingRateText("input_per_m", text)
			if wantErr == "" {
				require.NoError(t, err)
				v, err := ParsePricingRate("input_per_m", json.RawMessage(text))
				require.NoError(t, err)
				wantFloat, _ := want.Float64()
				assert.InDelta(t, wantFloat, v, 0, "the converted value is the float64 nearest the exact rational")
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), wantErr)
		})
	}
}

func TestParsePricingRate(t *testing.T) {
	t.Run("missing literal is not a price", func(t *testing.T) {
		_, err := ParsePricingRate("input_per_m", nil)
		require.ErrorContains(t, err, "input_per_m must be a number")
	})
	t.Run("literal converts to its float value", func(t *testing.T) {
		v, err := ParsePricingRate("output_per_m", json.RawMessage(`2.5e0`))
		require.NoError(t, err)
		assert.InDelta(t, 2.5, v, 0)
	})
	t.Run("column limit converts to itself", func(t *testing.T) {
		v, err := ParsePricingRate("input_per_m", json.RawMessage(`9999.999999`))
		require.NoError(t, err)
		assert.InDelta(t, 9999.999999, v, 0)
		require.NoError(t, ValidatePricingRate("input_per_m", v), "the converted value satisfies the float bounds")
	})
	t.Run("a tiny exponent is converted exactly", func(t *testing.T) {
		v, err := ParsePricingRate("input_per_m", json.RawMessage(`12345678e-23`))
		require.NoError(t, err)
		assert.InDelta(t, 1.2345678e-16, v, 0)
	})
	t.Run("a value the column rounds to zero converts to zero", func(t *testing.T) {
		v, err := ParsePricingRate("input_per_m", json.RawMessage(`1e-99999999999999999999`))
		require.NoError(t, err)
		assert.Zero(t, v)
	})
	t.Run("an exponent at the int64 limit is refused, never stored as zero", func(t *testing.T) {
		for _, literal := range []string{"1e9223372036854775807", "10e9223372036854775807"} {
			_, err := ParsePricingRate("input_per_m", json.RawMessage(literal))
			require.ErrorContains(t, err, "input_per_m exceeds the numeric(10,6) column limit")
		}
	})
	t.Run("a tiny value with an exponent at the int64 floor converts to zero", func(t *testing.T) {
		v, err := ParsePricingRate("input_per_m", json.RawMessage(`0.01e-9223372036854775808`))
		require.NoError(t, err)
		assert.Zero(t, v)
	})
	t.Run("explicit null is refused", func(t *testing.T) {
		_, err := ParsePricingRate("cache_read_per_m", json.RawMessage(`null`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cache_read_per_m")
	})
	t.Run("quoted number is refused", func(t *testing.T) {
		_, err := ParsePricingRate("input_per_m", json.RawMessage(`"1"`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "input_per_m")
	})
	t.Run("out-of-interval literal is refused", func(t *testing.T) {
		_, err := ParsePricingRate("input_per_m", json.RawMessage(`-0.0000001`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must not be negative")
	})
}

// compensatingOne holds two spellings of the exact rate 1 whose significand
// and exponent offset each other. Each is valid for the column; the
// converted value is the number they denote, never the zero or infinity a
// conversion of the significand alone would give.
var compensatingOne = []string{
	"0." + strings.Repeat("0", 100001) + "1e+100002",
	"1" + strings.Repeat("0", 100001) + "e-100001",
}

func TestParsePricingRate_CompensatingPowersOfTenKeepTheValue(t *testing.T) {
	for _, literal := range compensatingOne {
		t.Run(fmt.Sprintf("%d characters, exponent %s", len(literal), literal[strings.IndexAny(literal, "eE"):]), func(t *testing.T) {
			require.NoError(t, ValidatePricingRateText("input_per_m", literal), "the exact value is in range")

			v, err := ParsePricingRate("input_per_m", json.RawMessage(literal))

			require.NoError(t, err)
			assert.InDelta(t, 1, v, 0, "the stored value is the exact rate the literal denotes")
		})
	}
}
