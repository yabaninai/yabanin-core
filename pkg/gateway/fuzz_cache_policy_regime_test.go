package cli

import (
	"encoding/hex"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func fuzzSeedPolicySnapshotFingerprint(f *fuzzSeedRegistrar) {
	f.Add(false, "j2")
	f.Add(true, "j2")
	f.Fuzz(func(t *testing.T, knownVersion bool, updatedJudgeVersion string) {
		t.Helper()
		first := policyPlan{policyID: "p1", version: 2, judgeVersion: "j1"}
		second := policyPlan{policyID: "p2", version: 1}
		snapshot := &orgPolicyEntry{version: 5, haveVer: knownVersion, plans: []policyPlan{second, first}}
		// Truncated SHA-256 of the canonical two-plan fixture, with and without
		// a published store version. Neither digest depends on plan order.
		want := "e5843047b4f31286"
		if knownVersion {
			want = "46fb73b081c5217a"
		}
		require.Equal(t, want, policySnapshotFingerprint(snapshot))
		snapshot.plans[1].judgeVersion = "updated-" + hex.EncodeToString([]byte(updatedJudgeVersion[:min(len(updatedJudgeVersion), 128)]))
		require.NotEqual(t, want, policySnapshotFingerprint(snapshot), "an updated judge version must invalidate the previous fingerprint")
	})
}

func fuzzSeedGatewayPolicyCacheRegime(f *fuzzSeedRegistrar) {
	for scenario := range uint8(6) {
		f.Add(scenario, "org-fixture")
	}
	f.Fuzz(func(t *testing.T, scenario uint8, orgSuffix string) {
		t.Helper()
		org := "org-" + orgSuffix[:min(len(orgSuffix), 128)]
		gw, org, want := policyCacheRegimeFixture(t, scenario%6, org)
		require.Equal(t, want, gw.policyCacheRegime(t.Context(), org))
	})
}

func policyCacheRegimeFixture(t *testing.T, scenario uint8, org string) (*gateway, string, string) {
	t.Helper()
	store := newFakePolicyStore()
	versions := &fakeOrgPolicyVersions{versions: map[string]int64{org: 7}}
	switch scenario {
	case 0:
		return &gateway{}, org, ""
	case 1:
		return testHookGateway(newUnavailablePolicyRuntime(PolicyModeEnforce, PolicyColdFailureFailClosed, testLogger())), org, ""
	case 2:
		return testHookGateway(newTestRuntime(t, store, versions, PolicyModeOff)), org, ""
	case 3:
		return testHookGateway(newTestRuntime(t, store, versions, PolicyModeEnforce)), "", ""
	case 4:
		store.listErr = errors.New("fixture snapshot read failure")
		return testHookGateway(newTestRuntime(t, store, versions, PolicyModeEnforce)), org, ""
	default:
		// Truncated SHA-256 of "ver=7\n" for the loaded empty plan set.
		return testHookGateway(newTestRuntime(t, store, versions, PolicyModeEnforce)), org, "b98fe5cbf1e230b5"
	}
}
