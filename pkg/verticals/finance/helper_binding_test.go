package finance_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/finance"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
	"github.com/stretchr/testify/require"
)

func TestFinanceHelperBindings(t *testing.T) {
	raw := strings.NewReplacer(
		`"state": {`, `"state": {"renamed_models":{"kind":"string_set","empty":"allow"},`,
		`"matchers": {`, `"matchers": {"renamed_sensitive":{"kind":"substring","source":"prompt","collect":"first_rule","fold":"both","terms":["canary"],"type":"decoy","message":"decoy %q","code":0},`,
	).Replace(string(shippedProfile(t)))
	for _, tc := range []struct{ name, operand, next, op string }{
		{"unused allow-list", `"state": "allowed_models"`, `"state": "renamed_models"`, ""},
		{"evaluator uses another set", `"state": "allowed_models"`, `"state": "renamed_models"`, "set_allow"},
		{"transform uses another set", `"state": "allowed_models"`, `"state": "renamed_models"`, "require_member"},
		{"unused sensitivity matcher", `"matcher": "sensitive"`, `"matcher": "renamed_sensitive"`, ""},
		{"annotation uses another matcher", `"matcher": "sensitive"`, `"matcher": "renamed_sensitive"`, "annotate"},
		{"pending marker uses another matcher", `"matcher": "sensitive"`, `"matcher": "renamed_sensitive"`, "put_on_match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := ""
			if tc.op != "" {
				prefix = fmt.Sprintf(`"op": %q, `, tc.op)
			}
			changed := strings.ReplaceAll(raw, prefix+tc.operand, prefix+tc.next)
			require.NotEqual(t, raw, changed)
			checkFinanceBindingRejected(t, changed)
		})
	}
}

func checkFinanceBindingRejected(t *testing.T, raw string) {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, ID+".json"), []byte(raw), 0o600))
	pin := fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
	generic, err := profile.Load(dir, ID, RegionName, pin)
	require.NoError(t, err)
	program, err := generic.Program()
	require.NoError(t, err)
	require.NoError(t, program.Add("allowed_models", "helper-only"))
	decision := generic.Evaluate(t.Context(), policy.EvalContext{ModelRequested: "helper-only", ModelRegion: "IN", UpstreamFamily: "openai"}, nil)
	require.True(t, decision.Allowed)
	_, out, err := generic.Transform(t.Context(), verticals.Request{ModelRequested: "helper-only", Prompt: "portfolio canary"})
	require.NoError(t, err)
	require.False(t, out.Deny)
	pack, err := finance.Load(dir, pin)
	require.Nil(t, pack)
	require.ErrorIs(t, err, profile.ErrInvalid)
}
