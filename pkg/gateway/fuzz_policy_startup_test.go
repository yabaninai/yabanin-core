package cli

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func fuzzSeedResolvePolicyMode(f *fuzzSeedRegistrar) {
	f.Add("")
	f.Add("oFf")
	f.Add(" ShAdOw\t")
	f.Add("ENFORCE")
	f.Add("unexpected-mode")
	f.Fuzz(func(t *testing.T, input string) {
		t.Helper()
		valid := map[string]PolicyMode{"off": PolicyModeOff, "shadow": PolicyModeShadow, "enforce": PolicyModeEnforce}
		normalized := strings.TrimSpace(strings.ToLower(input))
		want, known := valid[normalized]
		if !known {
			want = PolicyModeOff
		}
		mode, note := ResolvePolicyMode(input)
		require.Equal(t, want, mode)
		require.True(t, mode.Valid())
		if known || normalized == "" {
			require.Empty(t, note)
		} else {
			require.Contains(t, note, "policy pipeline disabled")
			require.False(t, PolicyMode(normalized).Valid())
		}
	})
}

func fuzzSeedResolvePolicyColdFailureMode(f *fuzzSeedRegistrar) {
	f.Add("")
	f.Add(" FaIl-OpEn\n")
	f.Add("FAIL-CLOSED")
	f.Add("not-a-mode")
	f.Fuzz(func(t *testing.T, input string) {
		t.Helper()
		mode, note := ResolvePolicyColdFailureMode(input)
		switch strings.TrimSpace(strings.ToLower(input)) {
		case "fail-open":
			require.Equal(t, PolicyColdFailureFailOpen, mode)
			require.Empty(t, note)
		case "", "fail-closed":
			require.Equal(t, PolicyColdFailureFailClosed, mode)
			require.Empty(t, note)
		default:
			require.Equal(t, PolicyColdFailureFailClosed, mode)
			require.Equal(t, "YABANIN_POLICY_COLD_FAILURE_MODE is invalid; defaulting to fail-closed", note)
		}
	})
}

func fuzzSeedPolicyRuntimeConstruction(f *fuzzSeedRegistrar) {
	fixtures := [...]struct {
		omitStore bool
		mode      PolicyMode
		hosts     []string
		wantError string
	}{
		{true, PolicyModeEnforce, nil, "policy store is required"},
		{false, PolicyMode("unknown"), nil, "is not off|shadow|enforce"},
		{false, PolicyModeEnforce, []string{"bad_*pattern"}, "callout runtime"},
		{false, PolicyModeEnforce, []string{"detector.test"}, ""},
		{false, PolicyModeShadow, nil, ""},
	}
	for i := range fixtures {
		f.Add(uint8(i), "example")
	}
	f.Fuzz(func(t *testing.T, scenario uint8, orgSuffix string) {
		t.Helper()
		fixture := fixtures[int(scenario)%len(fixtures)]
		var store PolicyPipelineReader
		if !fixture.omitStore {
			store = newFakePolicyStore()
		}
		rt, err := NewPolicyRuntime(store, nil, fixture.mode, fixture.hosts, nil)
		if fixture.wantError != "" {
			require.ErrorContains(t, err, fixture.wantError)
			require.Nil(t, rt)
			return
		}
		require.NoError(t, err)
		require.Equal(t, fixture.mode, rt.mode)
		require.Equal(t, PolicyColdFailureFailClosed, rt.coldFailureMode)
		steps := rt.engine.Steps().Names()
		if len(fixture.hosts) == 0 {
			require.NotContains(t, steps, "callout")
		} else {
			require.Contains(t, steps, "callout")
		}
		org := "org-" + hex.EncodeToString([]byte(orgSuffix[:min(len(orgSuffix), 128)]))
		entry := rt.entry(t.Context(), org)
		require.NotNil(t, entry)
		require.Empty(t, entry.plans)
	})
}
