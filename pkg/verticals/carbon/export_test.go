package carbon

import (
	"fmt"
	"testing"

	"github.com/reireirei/yabanin/pkg/verticals/profile"
	"github.com/stretchr/testify/require"
)

// SeedBudgetForTest supplies usage and days without a production mutation API.
func SeedBudgetForTest(t *testing.T, p *Pack, org string, b Budget) {
	t.Helper()
	require.NoError(t, p.program.SetBudget(org, profile.Budget{Limit: b.LimitGrams, Usage: b.UsedGrams, Remaining: b.DaysRemaining}))
}

// AdaptReportErrorForTest exercises error values the host refuses to store.
func AdaptReportErrorForTest(total float64) error {
	return reportError(fmt.Errorf("%w: usage total %v", profile.ErrNumeric, total))
}
