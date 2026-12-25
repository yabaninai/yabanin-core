package adminstore

// SpendEfficiency uses the parent rollup's organization, window and request population.
type SpendEfficiency struct {
	NumeratorUnit               string    `json:"numerator_unit"`
	NumeratorCoveredRequestRows int64     `json:"numerator_covered_request_rows"`
	FailedRequestRows           int64     `json:"failed_request_rows"`
	RetriedRequestRows          int64     `json:"retried_request_rows"`
	PerRequest                  SpendRate `json:"per_request"`
	PerThousandTokens           SpendRate `json:"per_1000_tokens"`
	PerSuccessfulTask           SpendRate `json:"per_successful_task"`
}

// SpendRate normalizes to Scale underlying units; DenominatorCount is unscaled.
type SpendRate struct {
	Amount                        *float64 `json:"amount"`
	Fidelity                      string   `json:"fidelity"`
	DenominatorDefinition         string   `json:"denominator_definition"`
	DenominatorCount              *int64   `json:"denominator_count"`
	Scale                         int64    `json:"scale"`
	DenominatorCoveredRequestRows int64    `json:"denominator_covered_request_rows"`
}

func spendEfficiency(usage spendUsage, actual, tokens UnitSpendLine) SpendEfficiency {
	tokenCoverage := usage.requests - usage.unknownRows - usage.invalidTokenRows
	result := SpendEfficiency{
		NumeratorUnit: UnitUSD, NumeratorCoveredRequestRows: usage.requests - usage.unknownCostRows,
		FailedRequestRows: usage.failedRequests, RetriedRequestRows: usage.retriedRequests,
		PerRequest: SpendRate{DenominatorDefinition: "request_log_rows", DenominatorCount: &usage.requests,
			Scale: 1, DenominatorCoveredRequestRows: usage.requests},
		PerThousandTokens: SpendRate{DenominatorDefinition: "input_plus_output_tokens", Scale: 1000,
			DenominatorCoveredRequestRows: tokenCoverage},
		// A task tag or a successful HTTP response is not a task outcome.
		PerSuccessfulTask: SpendRate{DenominatorDefinition: "successful_tasks", Scale: 1, Fidelity: FidelityUnknown},
	}
	if tokenCoverage == usage.requests && tokens.Amount != nil {
		count, err := usage.tokens.Int64Value()
		if err == nil && count.Valid && count.Int64 >= 0 {
			result.PerThousandTokens.DenominatorCount = &count.Int64
		}
	}
	if usage.unknownCostRows > 0 {
		actual.Amount = nil
	}
	if usage.estimatedCostRows > 0 {
		actual.Fidelity = WorstFidelity(actual.Fidelity, FidelityEstimated)
	}
	result.PerRequest.setAmount(actual, FidelityExact)
	result.PerThousandTokens.setAmount(actual, tokens.Fidelity)
	return result
}

func (rate *SpendRate) setAmount(actual UnitSpendLine, denominatorFidelity string) {
	rate.Fidelity = FidelityUnknown
	if actual.Amount == nil || rate.DenominatorCount == nil || *rate.DenominatorCount <= 0 {
		return
	}
	amount := *actual.Amount / float64(*rate.DenominatorCount) * float64(rate.Scale)
	rate.Amount = &amount
	rate.Fidelity = WorstFidelity(actual.Fidelity, denominatorFidelity)
}
