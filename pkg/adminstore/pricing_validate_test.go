package adminstore

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// CUI-06-03: every rate axis is bounds-checked against the numeric(10,6)
// column — finite, non-negative, and at most 9999.999999 per million tokens.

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
		{name: "overflowing rate is rejected", rate: 10000, wantErr: "exceeds the numeric(10,6) column limit"},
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
