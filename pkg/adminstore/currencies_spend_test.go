package adminstore

// The GET /api/units/spend rollup
// builder under the mockDB. These tests pin the design contract at the
// store boundary:
//
//	unknown ≠ 0        — unmeasurable windows/units serialize null, never 0;
//	estimate ≠ exact   — coverage metadata, legacy rows and usage_source mix
//	                     degrade the fidelity marks;
//	never sum across   — each line is one measured quantity in one unit;
//	fixed line order   — [usd actual, usd counterfactual, credits, tokens,
//	                     gCO2e] so the UI can render a stable grid.
//
// Query routing keys on stable SQL markers (the same seams the analytics
// mocks use), not call order.

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/reireirei/yabanin/pkg/pricing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// spendFixtures carries the raw aggregates each routed query returns.
type spendFixtures struct {
	totalUSD       float64 // cost analytics total
	totalCF        float64 // cost analytics counterfactual
	requests       int64   // window request count
	unpriced       int64   // coverage: unpriced requests (routed via models_pricing)
	exactTok       int64
	estTok         int64
	tokenSum       *big.Int
	unknownTok     int64 // rows with usage_source none
	legacy         int64 // rows with cost_status legacy
	estRows        int64
	estCostRows    int64
	invalidTok     int64
	unknownCost    int64
	unknownCF      int64
	grams          float64
	gramsUnv       float64
	unmodeled      int64 // usage rows without carbon factor
	unverified     int64 // usage rows with unverified factor
	estimatedInput int64
	usageRows      int64 // usage-bearing rows seen by the carbon query
	missingUsage   int64
	spentCents     int64
	usageCount     int64
	hasWallet      bool
	balance        int64
	failed         int64
	retried        int64
}

// newSpendStore builds a mock-backed store whose QueryRow hook routes by
// stable SQL markers.
func newSpendStore(t *testing.T, fx spendFixtures) *Store {
	t.Helper()
	return newForTest(&mockDB{
		queryRowFn: func(_ context.Context, sql string, _ ...interface{}) pgx.Row {
			return fx.rowFor(sql)
		},
		queryFn: func(_ context.Context, sql string, _ ...interface{}) (pgx.Rows, error) {
			switch {
			case strings.Contains(sql, "LIMIT 5"):
				return &mockPGXRows{}, nil
			default:
				return nil, errors.New("spend test: unexpected Query: " + sql)
			}
		},
	}, newTestLogger(), nil)
}

func (fx spendFixtures) rowFor(sql string) pgx.Row {
	switch {
	case strings.Contains(sql, "credit_transactions"):
		return &mockPGXRow{data: [][]interface{}{{fx.spentCents, fx.usageCount}}}
	case strings.Contains(sql, "org_credits"):
		if !fx.hasWallet {
			return &mockPGXRow{err: pgx.ErrNoRows}
		}
		return &mockPGXRow{data: [][]interface{}{{fx.balance, time.Now().UTC()}}}
	case strings.Contains(sql, "carbon_factors"):
		return &mockPGXRow{data: [][]interface{}{{fx.grams, fx.gramsUnv, fx.unmodeled, fx.unverified, fx.estimatedInput, fx.usageRows, fx.missingUsage}}}
	case strings.Contains(sql, "usage_source"):
		return fx.usageRow()
	case strings.Contains(sql, "models_pricing"):
		return &mockPGXRow{data: [][]interface{}{{fx.requests, fx.unpriced}}}
	case strings.Contains(sql, "SELECT COUNT(*) FROM request_logs"):
		return &mockPGXRow{data: [][]interface{}{{fx.requests}}}
	default:
		return &mockPGXRow{err: errors.New("spend test: unexpected QueryRow: " + sql)}
	}
}

func (fx spendFixtures) usageRow() pgx.Row {
	estRows := fx.estRows
	if fx.estTok != 0 && estRows == 0 {
		estRows = 1
	}
	total := fx.tokenSum
	if total == nil {
		total = new(big.Int).Add(big.NewInt(fx.exactTok), big.NewInt(fx.estTok))
	}
	return spendUsageFixtureRow{
		tokens: pgtype.Numeric{Int: total, Valid: true},
		other:  mockPGXRow{data: [][]interface{}{{fx.unknownTok, fx.legacy, fx.requests, estRows, fx.unknownCost, fx.totalUSD, fx.unknownCF, fx.totalCF, fx.failed, fx.retried, fx.estCostRows, fx.invalidTok}}},
	}
}

type spendUsageFixtureRow struct {
	tokens pgtype.Numeric
	other  mockPGXRow
}

func (r spendUsageFixtureRow) Scan(dest ...any) error {
	encoded, err := pgtype.NewMap().Encode(pgtype.NumericOID, pgtype.BinaryFormatCode, r.tokens, nil)
	if err != nil {
		return err
	}
	if err := pgtype.NewMap().Scan(pgtype.NumericOID, pgtype.BinaryFormatCode, encoded, dest[0]); err != nil {
		return err
	}
	return r.other.Scan(dest[1:]...)
}

func runSpendRollup(t *testing.T, fx spendFixtures) *UnitSpendRollup {
	t.Helper()
	store := newSpendStore(t, fx)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 30, 23, 59, 59, 0, time.UTC)
	rollup, err := store.GetUnitSpendRollup(context.Background(), "org-1", from, to)
	require.NoError(t, err)
	require.Len(t, rollup.Lines, 5, "fixed line set: usd, usd-cf, credits, tokens, gco2e")
	// Fixed order tooth — the UI grid depends on it.
	require.Equal(t, UnitUSD, rollup.Lines[0].Unit)
	require.Equal(t, UnitUSD, rollup.Lines[1].Unit)
	require.Equal(t, UnitCredits, rollup.Lines[2].Unit)
	require.Equal(t, UnitTokens, rollup.Lines[3].Unit)
	require.Equal(t, UnitGCO2e, rollup.Lines[4].Unit)
	for i, line := range rollup.Lines {
		require.NoErrorf(t, line.Validate(), "line %d must satisfy the measure vocabulary", i)
	}
	require.Equal(t, "org-1", rollup.OrgID)
	require.Equal(t, WalletUnitScale, rollup.CreditsScale)
	return rollup
}

func TestSpendGridCeil(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"2026-06-01T02:00:00.123456+02:00", "2026-06-01T00:00:00.123456Z"},
		{"2026-06-01T00:00:00.123456001Z", "2026-06-01T00:00:00.123457Z"},
		{"2026-06-01T00:00:00.999999999Z", "2026-06-01T00:00:01Z"},
		{"1969-12-31T23:59:59.999999999Z", "1970-01-01T00:00:00Z"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			input, err := time.Parse(time.RFC3339Nano, tc.input)
			require.NoError(t, err)
			require.Equal(t, tc.want, dbTimeGrid(input).UTC().Format(time.RFC3339Nano))
		})
	}
}

func TestSpendRollupEchoesEqualFractionalBounds(t *testing.T) {
	instant, err := time.Parse(time.RFC3339Nano, "2026-06-01T02:00:00.123456001+02:00")
	require.NoError(t, err)
	rollup, err := newSpendStore(t, spendFixtures{}).GetUnitSpendRollup(context.Background(), "org-1", instant, instant)
	require.NoError(t, err)
	require.Equal(t, SpendWindow{From: "2026-06-01T00:00:00.123457Z", To: "2026-06-01T00:00:00.123457Z"}, rollup.Window)
}

func requireAmount(t *testing.T, m Measure, want float64, msgAndArgs ...interface{}) {
	t.Helper()
	require.NotNil(t, m.Amount, "expected a measured amount, got unknown")
	require.InDelta(t, want, *m.Amount, 1e-9, msgAndArgs...)
}

func TestCarbonSpendLineEstimatedInput(t *testing.T) {
	for _, tc := range []struct {
		name      string
		grams     float64
		uncertain int64
		fidelity  string
	}{
		{"estimated million tokens", 4, 1, FidelityEstimated},
		{"estimated zero", 0, 1, FidelityEstimated},
		{"mixed inputs", 6, 1, FidelityEstimated},
		{"provider input", 4, 0, FidelityExact},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := carbonSpendLine(carbonAggregates{grams: tc.grams, estimatedInputRows: tc.uncertain, usageRows: 1})
			requireAmount(t, line.Measure, tc.grams)
			assert.Equal(t, tc.fidelity, line.Fidelity)
			assert.NoError(t, line.Validate())
		})
	}
}

func TestSpendCarbonCombinedFidelity(t *testing.T) {
	rollup := runSpendRollup(t, spendFixtures{grams: 4, unmodeled: 2, unverified: 1, estimatedInput: 3, usageRows: 6})
	line := rollup.Lines[4]
	requireAmount(t, line.Measure, 4)
	assert.Equal(t, FidelityEstimated, line.Fidelity)
	assert.Equal(t, int64(2), rollup.UnmodeledCarbonRows)
	assert.Contains(t, line.Note, "2 rows without a carbon factor excluded")
	assert.Contains(t, line.Note, "1 modeled rows use unverified factors")
	assert.Contains(t, line.Note, "3 modeled rows use estimated usage")
}

func TestCarbonZeroFidelity(t *testing.T) {
	assert.Equal(t, FidelityEstimated, carbonSpendLine(carbonAggregates{unverifiedRows: 1, usageRows: 1}).Fidelity)
	assert.Equal(t, FidelityEstimated, carbonSpendLine(carbonAggregates{estimatedInputRows: 1, usageRows: 1}).Fidelity)
	assert.Equal(t, FidelityExact, carbonSpendLine(carbonAggregates{usageRows: 1}).Fidelity)
}

func TestSpendRecordedFidelityAndNonfiniteCarbon(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fx          spendFixtures
		usd, tokens string
	}{
		{"new catalog cannot price stored placeholder", spendFixtures{requests: 1, unknownCost: 1, estRows: 1}, FidelityUnknown, FidelityEstimated},
		{"retired catalog preserves recorded price", spendFixtures{requests: 1, unpriced: 1, totalUSD: 3}, FidelityExact, FidelityExact},
		{"known zero plus missing", spendFixtures{requests: 2, unknownCost: 1, unknownTok: 1}, FidelityEstimated, FidelityEstimated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runSpendRollup(t, tc.fx)
			require.Equal(t, tc.usd, r.Lines[0].Fidelity)
			require.Equal(t, tc.tokens, r.Lines[3].Fidelity)
			if tc.usd == FidelityUnknown {
				require.Nil(t, r.Lines[0].Amount)
			} else {
				requireAmount(t, r.Lines[0].Measure, tc.fx.totalUSD)
			}
			requireAmount(t, r.Lines[3].Measure, 0)
		})
	}
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		r := runSpendRollup(t, spendFixtures{requests: 1, totalUSD: 2, usageRows: 1, grams: bad})
		require.Equal(t, FidelityUnknown, r.Lines[4].Fidelity)
		require.Nil(t, r.Lines[4].Amount)
		requireAmount(t, r.Lines[0].Measure, 2)
		_, err := json.Marshal(r)
		require.NoError(t, err)
		cap, err := newSpendStore(t, spendFixtures{usageRows: 1, grams: bad}).carbonBudgetCap(context.Background(), "org-1", time.Time{}, time.Now(), f64ptr(10))
		require.NoError(t, err)
		require.Equal(t, CapStatusUnknown, cap.Status)
		require.Nil(t, cap.Used.Amount)
		cap, err = newSpendStore(t, spendFixtures{usageRows: 1, grams: 4}).carbonBudgetCap(context.Background(), "org-1", time.Time{}, time.Now(), &bad)
		require.NoError(t, err)
		require.Equal(t, CapStatusUnknown, cap.Status)
		require.Nil(t, cap.Limit)
		_, err = json.Marshal(cap)
		require.NoError(t, err)
	}
}

func TestSpendUSDNonfiniteAndMissing(t *testing.T) {
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		for _, fx := range []spendFixtures{
			{requests: 1, totalUSD: bad, totalCF: 4},
			{requests: 1, totalUSD: 3, totalCF: bad},
		} {
			r := runSpendRollup(t, fx)
			_, err := json.Marshal(r)
			require.NoError(t, err)
			if math.IsNaN(fx.totalUSD) || math.IsInf(fx.totalUSD, 0) {
				require.Nil(t, r.Lines[0].Amount)
				requireAmount(t, r.Lines[1].Measure, 4)
			} else {
				requireAmount(t, r.Lines[0].Measure, 3)
				require.Nil(t, r.Lines[1].Amount)
			}
		}
	}
	r := runSpendRollup(t, spendFixtures{requests: 2, totalUSD: 3, totalCF: 4, unknownCost: 1, unknownCF: 1})
	require.Equal(t, FidelityEstimated, r.Lines[0].Fidelity)
	requireAmount(t, r.Lines[0].Measure, 3)
	require.Equal(t, FidelitySimulated, r.Lines[1].Fidelity)
	require.Contains(t, r.Lines[1].Note, "1 rows")
	requireAmount(t, r.Lines[1].Measure, 4)
	r = runSpendRollup(t, spendFixtures{requests: 1, unknownCost: 1, unknownCF: 1})
	require.Nil(t, r.Lines[0].Amount)
	require.Nil(t, r.Lines[1].Amount)
}

func TestSpendCounterfactualUsesRecordedScalarNotCurrentCatalog(t *testing.T) {
	original := pricing.DefaultFilePricer()
	t.Cleanup(func() { pricing.SetDefaultFilePricer(original) })
	for _, version := range []string{"current-a", "current-b"} {
		catalog := seatSpendCatalog(t, version)
		rollup := runSpendRollup(t, spendFixtures{requests: 2, totalUSD: 3, totalCF: 7})
		requireAmount(t, rollup.Lines[0].Measure, 3)
		requireAmount(t, rollup.Lines[1].Measure, 7)
		require.Equal(t, FidelitySimulated, rollup.Lines[1].Fidelity)
		require.Equal(t, "internal:request_logs", rollup.Lines[1].Provenance)
		require.Equal(t, CoverageComplete, rollup.Pricing.CoverageStatus)
		require.Equal(t, "yabanin-catalog@"+version+" 2026-11-02 sha256:"+catalog.Digest, rollup.Pricing.PricingAsOf)
		require.Equal(t, &PricingCatalogInfo{Version: version, GeneratedAt: "2026-11-02", Digest: catalog.Digest}, rollup.Pricing.PricingCatalog)
	}
}

func TestSpendCounterfactualCoverageWithoutScalar(t *testing.T) {
	empty := counterfactualUSDSpendLine(CoverageEmpty, spendUsage{})
	requireAmount(t, empty.Measure, 0)
	require.Equal(t, FidelityExact, empty.Fidelity)
	require.Equal(t, "internal:request_logs", empty.Provenance)
	unknown := counterfactualUSDSpendLine(CoverageUnknown, spendUsage{requests: 1, knownCounterfactual: 7})
	require.Nil(t, unknown.Amount)
	require.Equal(t, FidelityUnknown, unknown.Fidelity)
	require.Equal(t, "internal:request_logs", unknown.Provenance)
	require.Equal(t, "counterfactual undefined while coverage is unknown", unknown.Note)
}

func seatSpendCatalog(t *testing.T, version string) pricing.Catalog {
	t.Helper()
	pack := ratesSealedPack(t, ratesTestCatalog(version, "", []pricing.RefModel{ratesActiveModel("fixture", "priced", 101, 202, "reviewer")}))
	_, catalog, err := pricing.LoadRefPack(pack)
	require.NoError(t, err)
	pricer, err := pricing.ServeCatalogFromPack(pack)
	require.NoError(t, err)
	pricing.SetDefaultFilePricer(pricer)
	return catalog
}

func TestCarbonMissingUsageSpend(t *testing.T) {
	missing := runSpendRollup(t, spendFixtures{missingUsage: 2}).Lines[4]
	assert.Nil(t, missing.Amount)
	assert.Equal(t, FidelityUnknown, missing.Fidelity)
	assert.Contains(t, missing.Note, "2 rows without usage")
	mixed := runSpendRollup(t, spendFixtures{grams: 4, usageRows: 1, missingUsage: 2}).Lines[4]
	requireAmount(t, mixed.Measure, 4)
	assert.Equal(t, FidelityEstimated, mixed.Fidelity)
	assert.Contains(t, mixed.Note, "2 rows without usage")
	empty := runSpendRollup(t, spendFixtures{}).Lines[4]
	requireAmount(t, empty.Measure, 0)
	assert.Equal(t, FidelityExact, empty.Fidelity)
}

func TestUnitSpendRollup_DefaultCatalogCitation(t *testing.T) {
	rollup := runSpendRollup(t, spendFixtures{requests: 1, totalUSD: 3, totalCF: 7})
	require.NotNil(t, rollup.Pricing.PricingCatalog, "default price provider must cite the served catalog")
	info := rollup.Pricing.PricingCatalog
	assert.True(t, strings.HasPrefix(CatalogProvenanceLabel(info.Version, info.Digest), "catalog:"))
}

// TestUnitSpendRollup_ExactWindow — the fully-measured window: every mark is
// exact except the counterfactual (always simulated).
func TestUnitSpendRollup_ExactWindow(t *testing.T) {
	original := pricing.DefaultFilePricer()
	t.Cleanup(func() { pricing.SetDefaultFilePricer(original) })
	catalog := seatSpendCatalog(t, "spend-fixture")
	rollup := runSpendRollup(t, spendFixtures{
		totalUSD: 12.5, totalCF: 18.0, requests: 10, unpriced: 0,
		exactTok: 5000, usageRows: 10, grams: 4.2,
		spentCents: 1000, usageCount: 5, hasWallet: true, balance: 5000,
	})
	assert.Equal(t, int64(10), rollup.Requests)
	assert.Equal(t, int64(0), rollup.UnknownUsageRows)
	assert.Equal(t, int64(0), rollup.UnmodeledCarbonRows)
	assert.Equal(t, int64(0), rollup.LegacyCostRows)

	usd := rollup.Lines[0]
	requireAmount(t, usd.Measure, 12.5)
	assert.Equal(t, FidelityExact, usd.Fidelity)
	assert.Equal(t, UnitFamilyMoney, usd.Family)
	assert.Equal(t, "internal:request_logs", usd.Provenance)
	require.Equal(t, &PricingCatalogInfo{Version: "spend-fixture", GeneratedAt: "2026-11-02", Digest: catalog.Digest}, rollup.Pricing.PricingCatalog)
	assert.Equal(t, "yabanin-catalog@spend-fixture 2026-11-02 sha256:"+catalog.Digest, rollup.Pricing.PricingAsOf)

	cf := rollup.Lines[1]
	requireAmount(t, cf.Measure, 18.0)
	assert.Equal(t, FidelitySimulated, cf.Fidelity, "counterfactual is a projection, never exact")
	assert.Equal(t, "internal:request_logs", cf.Provenance)

	credits := rollup.Lines[2]
	requireAmount(t, credits.Measure, 1000, "credits spend is wallet cents")
	assert.Equal(t, FidelityExact, credits.Fidelity)
	assert.Equal(t, ProvenanceCreditsLedger, credits.Provenance)

	tokens := rollup.Lines[3]
	requireAmount(t, tokens.Measure, 5000)
	assert.Equal(t, FidelityExact, tokens.Fidelity)

	carbon := rollup.Lines[4]
	requireAmount(t, carbon.Measure, 4.2)
	assert.Equal(t, FidelityExact, carbon.Fidelity)
	assert.Equal(t, ProvenanceCarbonFactors, carbon.Provenance)
	assert.Equal(t, UnitFamilyImpact, carbon.Family)
}

// TestUnitSpendRollup_UnknownCoverageIsNotNullZero — a fully-unpriced window
// serializes null amounts on the USD lines. "We don't know" is never "0".
func TestUnitSpendRollup_UnknownCoverageIsNotNullZero(t *testing.T) {
	rollup := runSpendRollup(t, spendFixtures{
		totalUSD: 12.5, totalCF: 18.0, requests: 5, unpriced: 5, unknownCost: 5,
		exactTok: 800, usageRows: 5, grams: 2.5,
		spentCents: 1000, usageCount: 2, hasWallet: true, balance: 4000,
	})
	for _, idx := range []int{0, 1} {
		line := rollup.Lines[idx]
		assert.Nil(t, line.Amount, "unknown USD line must not carry an amount")
		assert.Equal(t, FidelityUnknown, line.Fidelity)
		assert.NotEmpty(t, line.Note, "unknown lines explain why")
	}
	// Wire shape tooth: JSON carries null, never a collapsed 0.
	raw, err := json.Marshal(rollup.Lines)
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(string(raw), `"amount":null`),
		"both USD lines must serialize amount:null, got %s", raw)
	assert.NotContains(t, string(raw), `"amount":0,`, "no collapsed zero may appear in this fixture")
	// The measured lines stay intact.
	requireAmount(t, rollup.Lines[3].Measure, 800)
	requireAmount(t, rollup.Lines[4].Measure, 2.5)
}

// TestUnitSpendRollup_EmptyWindowIsExactZero — the ONLY state where zeros
// appear: a measured empty window. Empty ≠ unknown.
func TestUnitSpendRollup_EmptyWindowIsExactZero(t *testing.T) {
	rollup := runSpendRollup(t, spendFixtures{
		requests: 0, unpriced: 0, usageRows: 0, hasWallet: true, balance: 0,
	})
	for i, line := range rollup.Lines {
		requireAmount(t, line.Measure, 0, "line %d: empty window is exact zero", i)
		assert.Equal(t, FidelityExact, line.Fidelity, "line %d", i)
		assert.Equal(t, CoverageEmpty, rollup.Pricing.CoverageStatus)
	}
}

// TestUnitSpendRollup_PartialCoverageEstimated — partial price coverage
// degrades USD to estimated without touching the amount.
func TestUnitSpendRollup_PartialCoverageEstimated(t *testing.T) {
	rollup := runSpendRollup(t, spendFixtures{
		totalUSD: 12.5, totalCF: 18.0, requests: 10, unpriced: 3, unknownCost: 3,
		exactTok: 5000, usageRows: 10, grams: 4.2,
		spentCents: 1000, usageCount: 5, hasWallet: true, balance: 5000,
	})
	assert.Equal(t, CoveragePartial, rollup.Pricing.CoverageStatus)
	requireAmount(t, rollup.Lines[0].Measure, 12.5)
	assert.Equal(t, FidelityEstimated, rollup.Lines[0].Fidelity)
	assert.Equal(t, FidelitySimulated, rollup.Lines[1].Fidelity)
}

// TestUnitSpendRollup_LegacyRowsEstimated — complete coverage over a window
// that contains legacy estimator rows is still an estimate.
func TestUnitSpendRollup_LegacyRowsEstimated(t *testing.T) {
	rollup := runSpendRollup(t, spendFixtures{
		totalUSD: 12.5, totalCF: 18.0, requests: 10, unpriced: 0, legacy: 4,
		exactTok: 5000, usageRows: 10, grams: 4.2,
		spentCents: 1000, usageCount: 5, hasWallet: true, balance: 5000,
	})
	assert.Equal(t, CoverageComplete, rollup.Pricing.CoverageStatus)
	assert.Equal(t, int64(4), rollup.LegacyCostRows)
	requireAmount(t, rollup.Lines[0].Measure, 12.5)
	assert.Equal(t, FidelityEstimated, rollup.Lines[0].Fidelity,
		"legacy estimator rows must degrade exact to estimated")
}

// TestUnitSpendRollup_TokensMatrix — usage_source mix drives the tokens line.
func TestUnitSpendRollup_TokensMatrix(t *testing.T) {
	t.Run("mixed unknown rows degrade to estimated", func(t *testing.T) {
		rollup := runSpendRollup(t, spendFixtures{
			totalUSD: 12.5, totalCF: 18.0, requests: 12, unpriced: 0,
			exactTok: 1000, unknownTok: 2, usageRows: 10, grams: 4.2,
			spentCents: 1000, usageCount: 5, hasWallet: true, balance: 5000,
		})
		assert.Equal(t, int64(2), rollup.UnknownUsageRows)
		tok := rollup.Lines[3]
		requireAmount(t, tok.Measure, 1000, "only measured tokens are summed")
		assert.Equal(t, FidelityEstimated, tok.Fidelity)
		assert.Contains(t, tok.Note, "without recorded usage")
	})
	t.Run("all rows unknown is an unknown, not zero", func(t *testing.T) {
		rollup := runSpendRollup(t, spendFixtures{
			totalUSD: 12.5, totalCF: 18.0, requests: 3, unpriced: 0,
			unknownTok: 3, usageRows: 0, grams: 0,
			spentCents: 1000, usageCount: 5, hasWallet: true, balance: 5000,
		})
		tok := rollup.Lines[3]
		assert.Nil(t, tok.Amount, "tokens with no usage recorded anywhere must be unknown")
		assert.Equal(t, FidelityUnknown, tok.Fidelity)
		assert.NotEmpty(t, tok.Note)
	})
	t.Run("estimated-source tokens degrade the mark", func(t *testing.T) {
		rollup := runSpendRollup(t, spendFixtures{
			totalUSD: 12.5, totalCF: 18.0, requests: 10, unpriced: 0,
			estTok: 700, usageRows: 10, grams: 4.2,
			spentCents: 1000, usageCount: 5, hasWallet: true, balance: 5000,
		})
		tok := rollup.Lines[3]
		requireAmount(t, tok.Measure, 700)
		assert.Equal(t, FidelityEstimated, tok.Fidelity)
	})
}

// TestUnitSpendRollup_CarbonMatrix — carbon factor coverage drives gCO2e.
func TestUnitSpendRollup_CarbonMatrix(t *testing.T) {
	base := spendFixtures{
		totalUSD: 12.5, totalCF: 18.0, requests: 10, unpriced: 0,
		exactTok:   5000,
		spentCents: 1000, usageCount: 5, hasWallet: true, balance: 5000,
	}
	t.Run("no factors at all is unknown, not zero", func(t *testing.T) {
		fx := base
		fx.usageRows, fx.unmodeled, fx.grams = 10, 10, 0
		rollup := runSpendRollup(t, fx)
		assert.Equal(t, int64(10), rollup.UnmodeledCarbonRows)
		carbon := rollup.Lines[4]
		assert.Nil(t, carbon.Amount, "an unmodeled fleet is not a zero-emission fleet")
		assert.Equal(t, FidelityUnknown, carbon.Fidelity)
		assert.NotEmpty(t, carbon.Note)
	})
	t.Run("unmodeled rows degrade to estimated", func(t *testing.T) {
		fx := base
		fx.usageRows, fx.unmodeled, fx.grams = 10, 2, 3.0
		rollup := runSpendRollup(t, fx)
		assert.Equal(t, int64(2), rollup.UnmodeledCarbonRows)
		requireAmount(t, rollup.Lines[4].Measure, 3.0, "only modeled rows are summed")
		assert.Equal(t, FidelityEstimated, rollup.Lines[4].Fidelity)
		assert.Contains(t, rollup.Lines[4].Note, "without a carbon factor")
	})
	t.Run("unverified factors degrade to estimated", func(t *testing.T) {
		fx := base
		fx.usageRows, fx.unverified, fx.grams, fx.gramsUnv = 10, 5, 4.2, 1.5
		rollup := runSpendRollup(t, fx)
		requireAmount(t, rollup.Lines[4].Measure, 4.2)
		assert.Equal(t, FidelityEstimated, rollup.Lines[4].Fidelity)
		assert.Contains(t, rollup.Lines[4].Note, "unverified")
	})
}

// TestUnitSpendRollup_NoWalletIsUnknown — credits without a wallet are
// unknown, never zero.
func TestUnitSpendRollup_NoWalletIsUnknown(t *testing.T) {
	rollup := runSpendRollup(t, spendFixtures{
		totalUSD: 12.5, totalCF: 18.0, requests: 10, unpriced: 0,
		exactTok: 5000, usageRows: 10, grams: 4.2,
		spentCents: 0, usageCount: 0, hasWallet: false,
	})
	credits := rollup.Lines[2]
	assert.Nil(t, credits.Amount)
	assert.Equal(t, FidelityUnknown, credits.Fidelity)
	assert.Contains(t, credits.Note, "no wallet")
}

// TestUnitSpendRollup_Guards — nil DB and empty org refuse to build.
func TestUnitSpendRollup_Guards(t *testing.T) {
	nilStore := newForTest(nil, newTestLogger(), nil)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 30)
	_, err := nilStore.GetUnitSpendRollup(context.Background(), "org-1", from, to)
	require.Error(t, err)
	_, err = newSpendStore(t, spendFixtures{}).GetUnitSpendRollup(context.Background(), "", from, to)
	require.Error(t, err)
}
