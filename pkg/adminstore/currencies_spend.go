package adminstore

// GET /api/units/spend: the per-unit spend
// rollup. One measured quantity per line, each carrying unit × fidelity ×
// provenance (the design contract "Measure = amount × unit × fidelity ×
// provenance"):
//
//	USD actual        — stored request-log cost scalars; pricing coverage does
//	                    not govern its amount or fidelity;
//	USD counterfactual— stored what-if scalars for usable values under
//	                    complete/partial coverage; empty coverage is conventionally
//	                    zero and unknown coverage is null;
//	credits           — wallet-currency spend from credit_transactions
//	                    (1 credit = 0.01 USD, wallet cents);
//	tokens            — usage-bearing rows, fidelity gated by usage_source;
//	gCO2e             — carbon_factors × tokens/1M, fidelity gated by factor
//	                    coverage (unknown ≠ 0: an unmodeled fleet is not a
//	                    zero-emission fleet).
//
// Unknowns are explicit: every line is present in the response even when its
// amount is null, with a note explaining why. The rollup refuses to emit any
// measure that fails the vocabulary contract (Validate) — a collapsed
// unknown→0 is a build failure, not a wire format.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const unitSpendPopulation = "org_id = $1 AND created_at >= $2 AND created_at < $3 AND COALESCE(ab_group, '') <> 'shadow'"

// SpendWindow is the measured window (RFC 3339).
type SpendWindow struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// UnitSpendLine is one measured quantity plus an optional human note for
// unknown/partial states.
type UnitSpendLine struct {
	Measure
	Note string `json:"note,omitempty"`
}

// UnitSpendRollup is the GET /api/units/spend payload.
type UnitSpendRollup struct {
	OrgID  string      `json:"org_id"`
	Window SpendWindow `json:"window"`
	// Requests is the org's request count in the window (shadow excluded).
	Requests int64           `json:"requests"`
	Lines    []UnitSpendLine `json:"lines"`
	// Pricing is the cost-analytics coverage metadata behind the USD lines
	// (A01/AF-07): zero cost is not necessarily free.
	Pricing PricingMetadata `json:"pricing"`
	// CreditsScale states the wallet-currency definition for the credits
	// line (no surface has to guess the scale).
	CreditsScale string `json:"credits_scale"`
	// UnknownUsageRows counts window rows whose usage was never recorded
	// (usage_source none) — the rows the tokens line cannot see.
	UnknownUsageRows int64 `json:"unknown_usage_rows"`
	// UnmodeledCarbonRows counts usage-bearing rows with no carbon factor —
	// the rows the gCO2e line cannot see.
	UnmodeledCarbonRows int64 `json:"unmodeled_carbon_rows"`
	// LegacyCostRows counts rows priced by the pre-exact-accounting
	// estimator; their presence degrades the USD fidelity to estimated.
	LegacyCostRows int64           `json:"legacy_cost_rows"`
	Efficiency     SpendEfficiency `json:"efficiency"`
}

// GetUnitSpendRollup builds the slice-1 per-unit rollup for one org window.
func (s *Store) GetUnitSpendRollup(ctx context.Context, orgID string, from, to time.Time) (*UnitSpendRollup, error) {
	if s.db == nil {
		return nil, fmt.Errorf("database not available")
	}
	if orgID == "" {
		return nil, fmt.Errorf("org id is required")
	}
	from, to = dbTimeGrid(from), dbTimeGrid(to)
	window := SpendWindow{From: from.UTC().Format(time.RFC3339Nano), To: to.UTC().Format(time.RFC3339Nano)}

	pricing, err := s.unitSpendPricing(ctx, orgID, from, to)
	if err != nil {
		return nil, err
	}
	usage, err := s.spendUsageAggregates(ctx, orgID, from, to)
	if err != nil {
		return nil, err
	}

	// Carbon: grams = factor(g per 1M tokens) × tokens / 1M over
	// usage-bearing rows (shared with the budgets caps).
	carbon, err := s.carbonWindowAggregates(ctx, orgID, from, to)
	if err != nil {
		return nil, err
	}

	creditsLine, err := s.creditsWindowSpendLine(ctx, orgID, from, to)
	if err != nil {
		return nil, err
	}

	rollup := &UnitSpendRollup{
		OrgID:               orgID,
		Window:              window,
		Requests:            usage.requests,
		Pricing:             pricing,
		CreditsScale:        WalletUnitScale,
		UnknownUsageRows:    usage.unknownRows,
		UnmodeledCarbonRows: carbon.unmodeledRows,
		LegacyCostRows:      usage.legacyRows,
		Lines:               make([]UnitSpendLine, 0, 5),
	}

	rollup.Lines = append(rollup.Lines, actualUSDSpendLine(usage), counterfactualUSDSpendLine(rollup.Pricing.CoverageStatus, usage))
	rollup.Lines = append(rollup.Lines, creditsLine)
	tokensLine, err := tokensSpendLine(usage)
	if err != nil {
		return nil, err
	}
	rollup.Lines = append(rollup.Lines, tokensLine, carbonSpendLine(carbon))
	rollup.Efficiency = spendEfficiency(usage, rollup.Lines[0], tokensLine)
	if err := validateSpendLines(rollup.Lines); err != nil {
		return nil, err
	}
	return rollup, nil
}

func (s *Store) unitSpendPricing(ctx context.Context, orgID string, from, to time.Time) (PricingMetadata, error) {
	var requests int
	if err := s.db.QueryRow(ctx, `SELECT COUNT(*) FROM request_logs WHERE `+unitSpendPopulation,
		orgID, from, to).Scan(&requests); err != nil {
		return PricingMetadata{}, fmt.Errorf("unit spend: pricing population: %w", err)
	}
	return buildPricingMetadata(s.db, ctx, unitSpendPopulation, requests, orgID, from, to), nil
}

func (s *Store) creditsWindowSpendLine(ctx context.Context, orgID string, from, to time.Time) (UnitSpendLine, error) {
	var spentCents, usageCount int64
	err := s.db.QueryRow(ctx, `
		SELECT COALESCE(SUM(-amount_cents) FILTER (WHERE type = 'usage'), 0),
		       COUNT(*) FILTER (WHERE type = 'usage')
		FROM credit_transactions
		WHERE org_id = $1 AND created_at >= $2 AND created_at < $3`,
		orgID, from, to).Scan(&spentCents, &usageCount)
	if err != nil {
		return UnitSpendLine{}, fmt.Errorf("unit spend: credits: %w", err)
	}
	hasWallet, err := s.hasWalletRow(ctx, orgID)
	if err != nil {
		return UnitSpendLine{}, err
	}
	return creditsSpendLine(hasWallet, usageCount, spentCents)
}

type spendUsage struct {
	tokens                                                    pgtype.Numeric
	unknownRows, legacyRows, requests                         int64
	estimatedRows, unknownCostRows, unknownCounterfactualRows int64
	failedRequests, retriedRequests                           int64
	estimatedCostRows, invalidTokenRows                       int64
	knownCost, knownCounterfactual                            float64
}

func (s *Store) spendUsageAggregates(ctx context.Context, orgID string, from, to time.Time) (spendUsage, error) {
	var usage spendUsage
	// Missing usage or an unknown actual can leave a placeholder zero baseline.
	err := s.db.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(l.tokens_in::bigint + l.tokens_out) FILTER (WHERE COALESCE(l.usage_source, 'provider') IN ('provider', 'estimated')), 0),
			COUNT(*) FILTER (WHERE COALESCE(l.usage_source, 'provider') NOT IN ('provider', 'estimated')),
			COUNT(*) FILTER (WHERE l.cost_status = 'legacy'),
			COUNT(*),
			COUNT(*) FILTER (WHERE l.usage_source = 'estimated'),
			COUNT(*) FILTER (WHERE l.cost_status IN ('unknown_price', 'no_usage') OR l.cost_in_usd IS NULL OR l.cost_in_usd::text IN ('NaN', 'Infinity', '-Infinity')),
			COALESCE(SUM(l.cost_in_usd) FILTER (WHERE l.cost_status NOT IN ('unknown_price', 'no_usage') AND l.cost_in_usd IS NOT NULL AND l.cost_in_usd::text NOT IN ('NaN', 'Infinity', '-Infinity')), 0),
			COUNT(*) FILTER (WHERE l.counterfactual_cost_usd IS NULL OR l.counterfactual_cost_usd::text IN ('NaN', 'Infinity', '-Infinity') OR ((COALESCE(l.cost_status, '') IN ('unknown_price', 'no_usage') OR COALESCE(l.usage_source, 'provider') = 'none') AND l.counterfactual_cost_usd = 0)),
			COALESCE(SUM(l.counterfactual_cost_usd) FILTER (WHERE l.counterfactual_cost_usd IS NOT NULL AND l.counterfactual_cost_usd::text NOT IN ('NaN', 'Infinity', '-Infinity') AND NOT ((COALESCE(l.cost_status, '') IN ('unknown_price', 'no_usage') OR COALESCE(l.usage_source, 'provider') = 'none') AND l.counterfactual_cost_usd = 0)), 0),
			COUNT(*) FILTER (WHERE l.status_code >= 400 OR l.error IS NOT NULL),
			COUNT(*) FILTER (WHERE l.retry_count > 0),
			COUNT(*) FILTER (WHERE l.cost_status = 'priced' AND l.usage_source = 'estimated'),
			COUNT(*) FILTER (WHERE COALESCE(l.usage_source, 'provider') IN ('provider', 'estimated')
				AND (l.tokens_in < 0 OR l.tokens_out < 0))
		FROM request_logs l
		WHERE `+unitSpendPopulation,
		orgID, from, to).Scan(&usage.tokens, &usage.unknownRows, &usage.legacyRows,
		&usage.requests, &usage.estimatedRows, &usage.unknownCostRows, &usage.knownCost,
		&usage.unknownCounterfactualRows, &usage.knownCounterfactual, &usage.failedRequests, &usage.retriedRequests,
		&usage.estimatedCostRows, &usage.invalidTokenRows)
	if err != nil {
		return usage, fmt.Errorf("unit spend: tokens: %w", err)
	}
	return usage, nil
}

func validateSpendLines(lines []UnitSpendLine) error {
	for i, line := range lines {
		if err := line.Validate(); err != nil {
			return fmt.Errorf("unit spend: line %d: %w", i, err)
		}
	}
	return nil
}

func actualUSDSpendLine(usage spendUsage) UnitSpendLine {
	actualProv := "internal:request_logs"
	var usdLine UnitSpendLine
	switch {
	case usage.requests == 0:
		usdLine = mustLine(ZeroMeasure(UnitUSD, actualProv), "")
	case usage.unknownCostRows == usage.requests:
		usdLine = UnitSpendLine{Measure: UnknownMeasure(UnitUSD, actualProv), Note: "no recorded cost for requests in the window"}
	default:
		fidelity := FidelityExact
		if usage.unknownCostRows > 0 || usage.legacyRows > 0 {
			fidelity = FidelityEstimated
		}
		usdLine = buildUSDLine(fidelity, usage.knownCost, actualProv)
		if usage.unknownCostRows > 0 && usdLine.Amount != nil {
			usdLine.Note = fmt.Sprintf("%d rows without recorded cost excluded from the sum", usage.unknownCostRows)
		}
	}
	return usdLine
}

func counterfactualUSDSpendLine(coverage string, usage spendUsage) UnitSpendLine {
	const prov = "internal:request_logs"
	switch coverage {
	case CoverageEmpty:
		return mustLine(ZeroMeasure(UnitUSD, prov), "")
	case CoverageUnknown:
		return UnitSpendLine{Measure: UnknownMeasure(UnitUSD, prov), Note: "counterfactual undefined while coverage is unknown"}
	default:
		return counterfactualSpendLine(usage, prov)
	}
}

func counterfactualSpendLine(usage spendUsage, prov string) UnitSpendLine {
	if usage.unknownCounterfactualRows == usage.requests {
		return UnitSpendLine{Measure: UnknownMeasure(UnitUSD, prov), Note: "no recorded counterfactual for requests in the window"}
	}
	line := buildUSDLine(FidelitySimulated, usage.knownCounterfactual, prov)
	if usage.unknownCounterfactualRows > 0 && line.Amount != nil {
		line.Note = fmt.Sprintf("%d rows without recorded counterfactual excluded from the sum", usage.unknownCounterfactualRows)
	}
	return line
}

func creditsSpendLine(hasWallet bool, usageCount, spentCents int64) (UnitSpendLine, error) {
	if !hasWallet {
		return UnitSpendLine{Measure: UnknownMeasure(UnitCredits, ProvenanceCreditsLedger), Note: "no wallet for org"}, nil
	}
	if usageCount == 0 {
		return mustLine(ZeroMeasure(UnitCredits, ProvenanceCreditsLedger), ""), nil
	}
	m, err := KnownMeasure(UnitCredits, float64(spentCents), FidelityExact, ProvenanceCreditsLedger)
	if err != nil {
		return UnitSpendLine{}, fmt.Errorf("unit spend: credits measure: %w", err)
	}
	return UnitSpendLine{Measure: m}, nil
}

func tokensSpendLine(usage spendUsage) (UnitSpendLine, error) {
	tokProv := "internal:request_logs"
	if usage.requests == 0 {
		return mustLine(ZeroMeasure(UnitTokens, tokProv), ""), nil
	}
	if usage.unknownRows == usage.requests {
		return UnitSpendLine{Measure: UnknownMeasure(UnitTokens, tokProv), Note: "no usage recorded for any request in the window"}, nil
	}
	count, ok := int64TokenTotal(usage.tokens)
	if !ok {
		return UnitSpendLine{Measure: UnknownMeasure(UnitTokens, tokProv), Note: "token total does not fit in int64"}, nil
	}
	fidelity, note := FidelityExact, ""
	if usage.unknownRows > 0 || usage.estimatedRows > 0 {
		fidelity = FidelityEstimated
	}
	if usage.unknownRows > 0 {
		note = fmt.Sprintf("%d rows without recorded usage excluded from the sum", usage.unknownRows)
	}
	m, err := KnownMeasure(UnitTokens, float64(count), fidelity, tokProv)
	if err != nil {
		return UnitSpendLine{}, fmt.Errorf("unit spend: tokens measure: %w", err)
	}
	return UnitSpendLine{Measure: m, Note: note}, nil
}

// mustLine wraps a builder-known-good measure.
func mustLine(m Measure, note string) UnitSpendLine {
	return UnitSpendLine{Measure: m, Note: note}
}

// int64TokenTotal classifies the numeric token sum: a value outside int64 (or
// NULL) is unknown spend, not a failed rollup.
func int64TokenTotal(n pgtype.Numeric) (int64, bool) {
	count, err := n.Int64Value()
	if err != nil || !count.Valid {
		return 0, false
	}
	return count.Int64, true
}

type carbonAggregates struct {
	grams, gramsUnverified                                                         float64
	unmodeledRows, unverifiedRows, estimatedInputRows, usageRows, missingUsageRows int64
}

// Request logs lack a provider; select one factor per model, preferring verified
// factors and then provider order.
func (s *Store) carbonWindowAggregates(ctx context.Context, orgID string, from, to time.Time) (carbonAggregates, error) {
	var a carbonAggregates
	if s.db == nil {
		return a, fmt.Errorf("database not available")
	}
	from, to = dbTimeGrid(from), dbTimeGrid(to)
	err := s.db.QueryRow(ctx, `
		SELECT
			COALESCE(SUM(cf.gco2e_per_1m * (l.tokens_in::bigint + l.tokens_out) / 1000000.0) FILTER (WHERE COALESCE(l.usage_source, 'provider') IN ('provider', 'estimated')), 0),
			COALESCE(SUM(cf.gco2e_per_1m * (l.tokens_in::bigint + l.tokens_out) / 1000000.0) FILTER (WHERE COALESCE(l.usage_source, 'provider') IN ('provider', 'estimated') AND NOT cf.verified), 0),
			COUNT(*) FILTER (WHERE COALESCE(l.usage_source, 'provider') IN ('provider', 'estimated') AND cf.model_name IS NULL),
			COUNT(*) FILTER (WHERE COALESCE(l.usage_source, 'provider') IN ('provider', 'estimated') AND cf.model_name IS NOT NULL AND NOT cf.verified),
			COUNT(*) FILTER (WHERE cf.model_name IS NOT NULL AND l.usage_source = 'estimated'),
			COUNT(*) FILTER (WHERE COALESCE(l.usage_source, 'provider') IN ('provider', 'estimated')),
			COUNT(*) FILTER (WHERE l.usage_source = 'none')
		FROM request_logs l
		LEFT JOIN (
			SELECT DISTINCT ON (model_name) model_name, gco2e_per_1m, verified
			FROM carbon_factors
			ORDER BY model_name, verified DESC, provider ASC
		) cf ON cf.model_name = l.model_used
		WHERE l.org_id = $1 AND l.created_at >= $2 AND l.created_at < $3
		  AND COALESCE(l.ab_group, '') <> 'shadow'`,
		orgID, from, to).Scan(&a.grams, &a.gramsUnverified, &a.unmodeledRows, &a.unverifiedRows, &a.estimatedInputRows, &a.usageRows, &a.missingUsageRows)
	if err != nil {
		return a, fmt.Errorf("carbon window: %w", err)
	}
	return a, nil
}

// carbonSpendLine maps the carbon aggregates onto the measure vocabulary.
// unknown ≠ 0: an unmodeled fleet is not a zero-emission fleet.
func carbonSpendLine(a carbonAggregates) UnitSpendLine {
	if math.IsNaN(a.grams) || math.IsInf(a.grams, 0) {
		return UnitSpendLine{Measure: UnknownMeasure(UnitGCO2e, ProvenanceCarbonFactors), Note: "non-finite carbon aggregate"}
	}
	modeledRows := a.usageRows - a.unmodeledRows
	switch {
	case a.usageRows == 0 && a.missingUsageRows == 0:
		return mustLine(ZeroMeasure(UnitGCO2e, ProvenanceCarbonFactors), "no usage-bearing requests in the window")
	case modeledRows <= 0:
		return UnitSpendLine{Measure: UnknownMeasure(UnitGCO2e, ProvenanceCarbonFactors), Note: carbonSpendLineNote(a)}
	case a.unverifiedRows+a.estimatedInputRows+a.unmodeledRows+a.missingUsageRows > 0:
		m, err := KnownMeasure(UnitGCO2e, a.grams, FidelityEstimated, ProvenanceCarbonFactors)
		if err != nil {
			return UnitSpendLine{Measure: UnknownMeasure(UnitGCO2e, ProvenanceCarbonFactors), Note: "measure build refused: " + err.Error()}
		}
		return UnitSpendLine{Measure: m, Note: carbonSpendLineNote(a)}
	default:
		m, err := KnownMeasure(UnitGCO2e, a.grams, FidelityExact, ProvenanceCarbonFactors)
		if err != nil {
			return UnitSpendLine{Measure: UnknownMeasure(UnitGCO2e, ProvenanceCarbonFactors), Note: "measure build refused: " + err.Error()}
		}
		return UnitSpendLine{Measure: m}
	}
}

func carbonSpendLineNote(a carbonAggregates) string {
	var notes []string
	if a.missingUsageRows > 0 {
		notes = append(notes, fmt.Sprintf("%d rows without usage excluded from the sum", a.missingUsageRows))
	}
	if a.unmodeledRows > 0 {
		notes = append(notes, fmt.Sprintf("%d rows without a carbon factor excluded from the sum", a.unmodeledRows))
	}
	if a.unverifiedRows > 0 {
		notes = append(notes, fmt.Sprintf("%d modeled rows use unverified factors", a.unverifiedRows))
	}
	if a.estimatedInputRows > 0 {
		notes = append(notes, fmt.Sprintf("%d modeled rows use estimated usage", a.estimatedInputRows))
	}
	return strings.Join(notes, "; ")
}

// walletBalance reads the org wallet's balance; hasWallet=false when the
// wallet row is missing (created lazily by the first top-up).
func (s *Store) walletBalance(ctx context.Context, orgID string) (balanceCents int64, updatedAt time.Time, hasWallet bool, err error) {
	if s.db == nil {
		return 0, time.Time{}, false, fmt.Errorf("database not available")
	}
	err = s.db.QueryRow(ctx, `
		SELECT balance_cents, updated_at FROM org_credits WHERE org_id = $1`,
		orgID).Scan(&balanceCents, &updatedAt)
	if errorsIsNoRows(err) {
		return 0, time.Time{}, false, nil
	}
	if err != nil {
		return 0, time.Time{}, false, fmt.Errorf("wallet balance: %w", err)
	}
	return balanceCents, updatedAt, true, nil
}

// hasWalletRow reports whether the org has a wallet row.
func (s *Store) hasWalletRow(ctx context.Context, orgID string) (bool, error) {
	_, _, has, err := s.walletBalance(ctx, orgID)
	return has, err
}

// buildUSDLine builds a USD line from an explicit fidelity. Kept as a helper
// so the actual/counterfactual branches stay uniform at the call site.
func buildUSDLine(fidelity string, amount float64, prov string) UnitSpendLine {
	if math.IsNaN(amount) || math.IsInf(amount, 0) {
		return UnitSpendLine{Measure: UnknownMeasure(UnitUSD, prov), Note: "non-finite USD aggregate"}
	}
	m, err := KnownMeasure(UnitUSD, amount, fidelity, prov)
	if err != nil {
		return UnitSpendLine{Measure: UnknownMeasure(UnitUSD, prov), Note: "measure build refused: " + err.Error()}
	}
	return UnitSpendLine{Measure: m}
}

// errorsIsNoRows reports whether err is pgx's no-rows condition.
func errorsIsNoRows(err error) bool {
	return errors.Is(err, pgx.ErrNoRows)
}
