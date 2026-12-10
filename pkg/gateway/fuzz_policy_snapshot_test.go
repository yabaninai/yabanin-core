package cli

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

func FuzzPolicySnapshotRejectsInvalidRefresh(f *testing.F) {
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
