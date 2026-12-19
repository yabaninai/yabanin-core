package trcli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEvaluateVerticalShippedDefaultsOnly(t *testing.T) {
	dir, err := filepath.Abs("../../packs/verticals")
	require.NoError(t, err)
	for _, tc := range []struct {
		id, region, pin, prompt string
		metadata                map[string]any
	}{
		{"carbon_brsr", "GLOBAL", "2469bdc934cdac84d862acf85963889db00adf924d9209a3f1953b6b0f24f012", "Estimate a synthetic workload", nil},
		{"defense_itar", "US", "b224f158a2c01a960da5c256978ec779bf97767a1860a76e61947c1d12419a29", "Review the ITAR glossary", map[string]any{"itar_screened": "true", "flagged_terms": "1"}},
		{"finance_rbi", "IN", "08d62e661c549f412d62fe4f11a7d0c3767f63d42fa34aebfeec6a685238bc2f", "Explain a credit score", map[string]any{"regulatory_decision": "true", "requires_approval": "true"}},
		{"halal_bpjph", "GLOBAL", "fc7102f9a44f065f24d3b529517130d60eb9fb4f419769695be7e895ed31a2e3", "Summarize a supplier checklist", nil},
		{"healthcare_phi", "GLOBAL", "82d48215455fde9c9e44f469a0e1cdecf1e7ea17cbf59317dd2da1de59045767", "Synthetic SSN: 123-45-6789", map[string]any{"phi_detected": "1", "phi_types": "ssn", "prompt_redacted": "true"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			pack := verticalTestPack{dir: dir, id: tc.id, region: tc.region, version: "1", digest: tc.pin}
			sample := `{"prompt":"PREVIEW_INPUT_CANARY ` + tc.prompt + `"}`
			expectVerticalReport(t, pack.args(), sample, pack.report(verticalTestEffect{metadata: tc.metadata}))
			checkShippedVerticalRegionMismatch(t, pack, sample)
		})
	}
}

func checkShippedVerticalRegionMismatch(t *testing.T, pack verticalTestPack, sample string) {
	t.Helper()
	// The CLI checks profile identity, not model residency or organization settings.
	pack.region = "JP"
	var out, stderr bytes.Buffer
	err := runVerticalPreview(strings.NewReader(sample), &out, &stderr, pack.args())
	require.ErrorIs(t, err, errVerticalPreview)
	require.Zero(t, out.Len())
	require.False(t, strings.Contains(stderr.String(), "PREVIEW_INPUT_CANARY"), "preview echoed sample input")
}
