//go:build e2e
// +build e2e

package e2e

import (
	"testing"

	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/carbon"
	"github.com/reireirei/yabanin/pkg/verticals/defense"
	"github.com/reireirei/yabanin/pkg/verticals/finance"
	"github.com/reireirei/yabanin/pkg/verticals/halal"
	"github.com/reireirei/yabanin/pkg/verticals/health"
	"github.com/stretchr/testify/require"
)

const verticalOrg = "test-org"

func TestVerticalLifecycle(t *testing.T) {
	reg := shippedVerticalRegistry(t)
	const input = "Patient SSN: 123-45-6789 needs credit score analysis for loan approval"
	const redacted = "Patient SSN: [REDACTED:ssn] needs credit score analysis for loan approval"
	assertVerticalChain(t, reg, input, redacted, map[string]string{
		"phi_detected": "1", "phi_types": "ssn", "prompt_redacted": "true",
		"regulatory_decision": "true", "requires_approval": "true",
	})
	assertVerticalChain(t, reg, "ITAR medical credit score Example", "ITAR [REDACTED:diagnosis]", map[string]string{
		"itar_screened": "true", "flagged_terms": "1",
		"phi_detected": "1", "phi_types": "diagnosis", "prompt_redacted": "true",
	})
	assertVerticalReports(t, reg)

	require.NoError(t, reg.DisableFor(verticalOrg, "healthcare_phi"))
	require.Equal(t, []string{"halal_bpjph", "carbon_brsr", "defense_itar", "finance_rbi"}, reg.EnabledFor(verticalOrg))
	require.NotNil(t, reg.Get("healthcare_phi"))
	assertVerticalChain(t, reg, input, input, map[string]string{
		"regulatory_decision": "true", "requires_approval": "true",
	})
}

func shippedVerticalRegistry(t *testing.T) *verticals.Registry {
	t.Helper()
	reg := verticals.NewRegistry()
	for _, p := range []verticals.Vertical{halal.New(), carbon.New(), defense.New(), health.New(), finance.New()} {
		require.NoError(t, reg.Register(p), p.ID())
		require.NoError(t, reg.EnableFor(verticalOrg, p.ID()), p.ID())
	}
	require.Equal(t, []string{"halal_bpjph", "carbon_brsr", "defense_itar", "healthcare_phi", "finance_rbi"}, reg.EnabledFor(verticalOrg))
	return reg
}

func assertVerticalChain(t *testing.T, reg *verticals.Registry, prompt, expected string, metadata map[string]string) {
	t.Helper()
	in := verticals.Request{OrgID: verticalOrg, ModelRequested: "gpt-4o", Prompt: prompt, Metadata: make(map[string]string)}
	_, got, err := reg.PreTransform(t.Context(), verticalOrg, in)
	require.NoError(t, err)
	require.Equal(t, expected, got.Prompt)
	require.Equal(t, metadata, got.Metadata)
	require.Equal(t, "gpt-4o", got.ModelRequested)
	require.Empty(t, in.Metadata)
}

func assertVerticalReports(t *testing.T, reg *verticals.Registry) {
	t.Helper()
	exact := map[string]string{
		"halal_bpjph":    `{"vertical":"halal","org_id":"test-org","from":"2024-01-01","until":"2024-12-31","compliance":"bpjph","status":"attested"}`,
		"carbon_brsr":    `{"vertical":"carbon","org_id":"test-org","from":"2024-01-01","until":"2024-12-31","total_gco2e_grams":0.0000,"status":"experimental","data":"in_memory_estimates"}`,
		"defense_itar":   `{"vertical":"defense","org_id":"test-org","from":"2024-01-01","until":"2024-12-31","compliance":"itar","sovereign_pool_size":0}`,
		"healthcare_phi": `{"vertical":"healthcare","org_id":"test-org","from":"2024-01-01","until":"2024-12-31","compliance":"hipaa_dpdp_pdpa","redactions":0,"violations":0}`,
		"finance_rbi":    `{"vertical":"finance","org_id":"test-org","from":"2024-01-01","until":"2024-12-31","compliance":"rbi","pending_approvals":1}`,
	}
	for _, id := range reg.EnabledFor(verticalOrg) {
		report, err := reg.Get(id).Report(t.Context(), verticalOrg, "2024-01-01", "2024-12-31", "saas")
		require.NoError(t, err, id)
		require.NotEmpty(t, report, id)
		require.Contains(t, exact, id)
		require.Equal(t, []byte(exact[id]), report, id)
	}
}
