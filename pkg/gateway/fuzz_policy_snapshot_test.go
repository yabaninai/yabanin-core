package cli

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

func fuzzSeedPolicySnapshotRejectsInvalidRefresh(f *fuzzSeedRegistrar) {
	valid := denyWordYAML("candidate", "candidate-marker")
	cases := [...]struct {
		version int
		yaml    string
		stage   policyConfigStage
	}{
		{0, valid, policyConfigStageActiveReference},
		{1, "", policyConfigStageActiveReference},
		{1, "name: [unclosed\n", policyConfigStageYAMLDocument},
		{1, strings.Replace(valid, "mode: enforce", "mode: observe", 1), policyConfigStageSchemaMode},
		{1, strings.Replace(valid, "builtin/contains", "builtin/not-registered", 1), policyConfigStageStepCompile},
	}
	for i := range cases {
		f.Add(uint8(i), "tenant")
	}
	f.Fuzz(func(t *testing.T, shape uint8, suffix string) {
		t.Helper()
		fixture := cases[int(shape)%len(cases)]
		org := "org-" + hex.EncodeToString([]byte(suffix[:min(len(suffix), 64)]))
		clock := time.Unix(1700, 0)
		store, rt, prior := fuzzPolicyLastGood(t, org, &clock)
		versions := map[int]string{}
		if fixture.yaml != "" {
			versions[fixture.version] = fixture.yaml
		}
		store.add(org, adminstore.PolicyPipeline{ID: "candidate", Enabled: true, CurrentVersion: fixture.version},
			versions, []adminstore.PolicyAttachment{chatAttachment(1)})

		clock = prior.loadedAt.Add(rt.ttl)
		result := rt.entryWithOutcome(t.Context(), org)
		require.True(t, result.stale)
		require.Same(t, prior, result.entry, "an invalid active policy must not replace the last good snapshot")
		require.Same(t, prior, rt.orgs[org])
		require.Equal(t, time.Unix(1700, 0), result.entry.loadedAt, "a rejected refresh must not renew the snapshot TTL")
		require.ErrorIs(t, result.loadErr, errInvalidPolicyConfiguration)
		var configErr *policyConfigError
		require.ErrorAs(t, result.loadErr, &configErr)
		require.Equal(t, fixture.stage, configErr.stage)
		require.ErrorContains(t, configErr, "invalid policy configuration")
	})
}

func fuzzPolicyLastGood(t *testing.T, org string, clock *time.Time) (*fakePolicyStore, *PolicyRuntime, *orgPolicyEntry) {
	t.Helper()
	store := newFakePolicyStore()
	yaml := denyWordYAML("prior", "prior-marker")
	store.add(org, adminstore.PolicyPipeline{ID: "prior", Enabled: true, CurrentVersion: 1},
		map[int]string{1: yaml}, []adminstore.PolicyAttachment{chatAttachment(1)})
	// Policies that are disabled or detached must not invalidate this snapshot.
	store.add(org, adminstore.PolicyPipeline{ID: "disabled"}, nil, []adminstore.PolicyAttachment{chatAttachment(1)})
	store.add(org, adminstore.PolicyPipeline{ID: "detached", Enabled: true}, nil, nil)
	rt := newTestRuntime(t, store, nil, PolicyModeShadow)
	rt.now = func() time.Time { return *clock }
	first := rt.entryWithOutcome(t.Context(), org)
	require.NoError(t, first.loadErr)
	require.NotNil(t, first.entry)
	require.Len(t, first.entry.plans, 1)
	require.Equal(t, "prior", first.entry.plans[0].policyID)
	require.Equal(t, pipeline.ModeShadow, first.entry.plans[0].compiled.Policy.Mode)
	return store, rt, first.entry
}

func fuzzSeedPolicySnapshotVersionChurn(f *fuzzSeedRegistrar) {
	for bumps := range uint8(3) {
		f.Add(bumps, false)
		f.Add(bumps, true)
	}
	f.Fuzz(func(t *testing.T, bumps uint8, warm bool) {
		t.Helper()
		const org = "org-churn"
		base := newFakePolicyStore()
		base.add(org, adminstore.PolicyPipeline{ID: "candidate", Enabled: true, CurrentVersion: 1},
			map[int]string{1: denyWordYAML("candidate", "candidate-marker")}, []adminstore.PolicyAttachment{chatAttachment(1)})
		versions := &fakeOrgPolicyVersions{versions: map[string]int64{org: 1}}
		store := &snapshotHookStore{fakePolicyStore: base}
		rt := newTestRuntime(t, store, versions, PolicyModeEnforce)
		now := time.Unix(1700, 0)
		rt.now = func() time.Time { return now }
		var prior *orgPolicyEntry
		if warm {
			initial := rt.entryWithOutcome(t.Context(), org)
			require.NoError(t, initial.loadErr)
			prior = initial.entry
			require.NotNil(t, prior)
			now = now.Add(rt.ttl)
		}

		baseLoads := store.loads.Load()
		churn := int64(bumps % 3)
		store.after = func(load int64) {
			if load-baseLoads <= churn {
				versions.bump(org)
			}
		}
		result := rt.entryWithOutcome(t.Context(), org)
		require.Equal(t, min(2, churn+1), store.loads.Load()-baseLoads)
		if churn == 2 {
			require.ErrorIs(t, result.loadErr, errPolicySnapshotChurn)
			require.Equal(t, warm, result.stale)
			require.Same(t, prior, result.entry, "rejected refresh must return the exact prior entry")
			require.Same(t, prior, rt.orgs[org], "rejected refresh must leave the exact prior entry installed")
			return
		}
		require.NoError(t, result.loadErr)
		require.False(t, result.stale)
		require.NotNil(t, result.entry)
		require.NotSame(t, prior, result.entry)
		require.Same(t, rt.orgs[org], result.entry)
		require.True(t, result.entry.haveVer)
		require.Equal(t, 1+churn, result.entry.version)
		require.Equal(t, now, result.entry.loadedAt)
		require.Len(t, result.entry.plans, 1)
		require.Equal(t, "candidate", result.entry.plans[0].policyID)
	})
}

func fuzzSeedPolicySnapshotTTLWithDegradedVersionTracking(f *fuzzSeedRegistrar) {
	for mode := range uint8(3) {
		f.Add(mode, false)
		f.Add(mode, true)
	}
	f.Fuzz(func(t *testing.T, mode uint8, expired bool) {
		t.Helper()
		const org = "org-ttl"
		now := time.Unix(1700, 0)
		store, rt, prior := fuzzPolicyLastGood(t, org, &now)
		switch mode % 3 {
		case 1:
			rt.versions = &fakePolicyVersions{err: errors.New("version probe unavailable")}
		case 2:
			rt.versions = &fakePolicyVersions{v: 3}
		}
		store.listErr = errors.New("snapshot store unavailable")
		now = now.Add(rt.ttl - time.Nanosecond)
		if expired {
			now = now.Add(time.Nanosecond)
		}
		result := rt.entryWithOutcome(t.Context(), org)
		require.Same(t, prior, result.entry)
		require.Equal(t, expired, result.stale)
		if expired {
			require.ErrorIs(t, result.loadErr, store.listErr)
		} else {
			require.NoError(t, result.loadErr)
		}
		require.Equal(t, time.Unix(1700, 0), result.entry.loadedAt)
	})
}
