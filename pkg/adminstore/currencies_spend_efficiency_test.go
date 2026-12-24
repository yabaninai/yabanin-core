package adminstore

import (
	"encoding/json"
	"math"
	"math/big"
	"testing"

	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/stretchr/testify/require"
)

func TestSpendEfficiencyRates(t *testing.T) {
	r := runSpendRollup(t, spendFixtures{
		requests: 3, totalUSD: 0.75, exactTok: 1000, estTok: 500, failed: 1, retried: 2,
	})
	wire, err := json.Marshal(r.Efficiency)
	require.NoError(t, err)
	require.JSONEq(t, `{
	  "numerator_unit":"USD","numerator_covered_request_rows":3,"failed_request_rows":1,"retried_request_rows":2,
	  "per_request":{"amount":0.25,"fidelity":"exact","denominator_definition":"request_log_rows","denominator_count":3,"scale":1,"denominator_covered_request_rows":3},
	  "per_1000_tokens":{"amount":0.5,"fidelity":"estimated","denominator_definition":"input_plus_output_tokens","denominator_count":1500,"scale":1000,"denominator_covered_request_rows":3},
	  "per_successful_task":{"amount":null,"fidelity":"unknown","denominator_definition":"successful_tasks","denominator_count":null,"scale":1,"denominator_covered_request_rows":0}
	}`, string(wire))
}

func TestSpendEfficiencyProviderUsage(t *testing.T) {
	u := (provider.OpenAI{}).ParseUsage([]byte(`{"usage":{"prompt_tokens":1.5,"completion_tokens":500}}`))
	f := spendFixtures{requests: 1, totalUSD: 0.25}
	switch u.Source {
	case provider.UsageSourceProvider:
		f.exactTok = u.PromptTokens + u.CompletionTokens
	case provider.UsageSourceNone:
		f.unknownTok = 1
	default:
		t.Fatalf("unexpected producer provenance: %q", u.Source)
	}
	e := runSpendRollup(t, f).Efficiency
	require.Equal(t, 0.25, *e.PerRequest.Amount)
	assertUncoveredTokenRate(t, e.PerThousandTokens, 0)
}

func TestSpendEfficiencySeparatesCostAndTokenProvenance(t *testing.T) {
	for _, tc := range []struct {
		name              string
		estimatedCostRows int64
		requestFidelity   string
	}{
		{"cost based on the estimate", 1, FidelityEstimated},
		{"cost known independently of usage", 0, FidelityExact},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runSpendRollup(t, spendFixtures{requests: 1, totalUSD: 0.25, estTok: 500, estCostRows: tc.estimatedCostRows})
			require.Equal(t, FidelityExact, r.Lines[0].Fidelity, "legacy totals retain their existing fidelity")
			require.Equal(t, 0.25, *r.Efficiency.PerRequest.Amount)
			require.Equal(t, tc.requestFidelity, r.Efficiency.PerRequest.Fidelity)
			require.Equal(t, 0.5, *r.Efficiency.PerThousandTokens.Amount)
			require.Equal(t, FidelityEstimated, r.Efficiency.PerThousandTokens.Fidelity)
		})
	}
}

func TestSpendEfficiencyRejectsIncompletePopulation(t *testing.T) {
	t.Run("empty window is not zero efficiency", func(t *testing.T) {
		e := runSpendRollup(t, spendFixtures{}).Efficiency
		require.Zero(t, *e.PerRequest.DenominatorCount)
		require.Nil(t, e.PerRequest.Amount)
		require.Zero(t, *e.PerThousandTokens.DenominatorCount)
		require.Nil(t, e.PerThousandTokens.Amount)
	})
	t.Run("missing usage cannot divide by a subtotal", func(t *testing.T) {
		e := runSpendRollup(t, spendFixtures{requests: 2, totalUSD: 0.5, exactTok: 1000, unknownTok: 1}).Efficiency
		require.Equal(t, 0.25, *e.PerRequest.Amount)
		require.EqualValues(t, 1, e.PerThousandTokens.DenominatorCoveredRequestRows)
		require.Nil(t, e.PerThousandTokens.DenominatorCount)
		require.Nil(t, e.PerThousandTokens.Amount)
	})
	t.Run("partial cost cannot divide by the whole population", func(t *testing.T) {
		e := runSpendRollup(t, spendFixtures{requests: 2, totalUSD: 0.5, exactTok: 1000, unknownCost: 1}).Efficiency
		require.EqualValues(t, 1, e.NumeratorCoveredRequestRows)
		require.EqualValues(t, 2, *e.PerRequest.DenominatorCount)
		require.Nil(t, e.PerRequest.Amount)
		require.EqualValues(t, 1000, *e.PerThousandTokens.DenominatorCount)
		require.Nil(t, e.PerThousandTokens.Amount)
	})
	t.Run("invalid row cannot be offset by positive tokens", func(t *testing.T) {
		r := runSpendRollup(t, spendFixtures{requests: 2, totalUSD: 0.5, exactTok: 900, invalidTok: 1})
		requireAmount(t, r.Lines[3].Measure, 900)
		require.Equal(t, 0.25, *r.Efficiency.PerRequest.Amount)
		require.EqualValues(t, 1, r.Efficiency.PerThousandTokens.DenominatorCoveredRequestRows)
		require.Nil(t, r.Efficiency.PerThousandTokens.DenominatorCount)
		require.Nil(t, r.Efficiency.PerThousandTokens.Amount)
	})
	t.Run("recorded zero cost stays zero only with a denominator", func(t *testing.T) {
		e := runSpendRollup(t, spendFixtures{requests: 1, legacy: 1}).Efficiency
		require.Zero(t, *e.PerRequest.Amount)
		require.Equal(t, FidelityEstimated, e.PerRequest.Fidelity)
		require.Nil(t, e.PerThousandTokens.Amount)
	})
}

func TestSpendEfficiencyTokenTotalOverflow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fixture spendFixtures
	}{
		{"combined provider and estimated total", spendFixtures{requests: 2, totalUSD: 0.5, exactTok: math.MaxInt64, estTok: 1}},
		{"one source alone outside int64", spendFixtures{requests: 2, totalUSD: 0.5,
			tokenSum: new(big.Int).SetUint64(uint64(math.MaxInt64) + 1)}},
		{"negative total outside int64", spendFixtures{requests: 2, totalUSD: 0.5, exactTok: math.MinInt64, estTok: -1, invalidTok: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runSpendRollup(t, tc.fixture)
			require.Nil(t, r.Lines[3].Amount)
			require.Equal(t, FidelityUnknown, r.Lines[3].Fidelity)
			require.Equal(t, "token total does not fit in int64", r.Lines[3].Note)
			require.Equal(t, 0.25, *r.Efficiency.PerRequest.Amount)
			assertUncoveredTokenRate(t, r.Efficiency.PerThousandTokens, 2-tc.fixture.invalidTok)
		})
	}

	r := runSpendRollup(t, spendFixtures{requests: 1, totalUSD: 0.25, exactTok: math.MaxInt64})
	require.NotNil(t, r.Lines[3].Amount)
	require.EqualValues(t, math.MaxInt64, *r.Efficiency.PerThousandTokens.DenominatorCount)
}
