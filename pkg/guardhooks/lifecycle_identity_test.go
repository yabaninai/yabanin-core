package guardhooks

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

type recordingIdentityCAS struct {
	legacyCalls int
	revisions   [][2]PackRevision
}

func (c *recordingIdentityCAS) CompareAndSwap(context.Context, string, string) error {
	c.legacyCalls++
	return nil
}

func (c *recordingIdentityCAS) CompareAndSwapRevision(_ context.Context, from, to PackRevision) error {
	c.revisions = append(c.revisions, [2]PackRevision{from, to})
	return nil
}

func identityPackSource(t *testing.T, id, version, pattern string) PackSource {
	t.Helper()
	root := t.TempDir()
	body := fmt.Appendf(nil, `{"detectors":[{"rule_id":%q,"rule_version":"1","category":"secret","pattern":%q}]}`, pattern, pattern)
	return PackSource{Root: root, Manifest: p8finPack(t, root, body, id, version)}
}

func TestRevisionStageRejectsInvalidDurablePackIdentity(t *testing.T) {
	pending := identityPackSource(t, "pending", "1", "pending-sample")
	first := identityPackSource(t, "first", "1", "first-sample")
	for _, tc := range []struct{ name, id, version string }{
		{"comma_in_id", "alpha,beta", "1"},
		{"at_in_id", "alpha@beta", "1"},
		{"builtin_id", "core.guardrails", "1"},
		{"comma_in_version", "alpha", "2,rc"},
		{"trailing_space_in_version", "alpha", "1 "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := identityPackSource(t, tc.id, tc.version, "invalid-identity-sample")
			requireStagingRefused(t, pending, bad)
			requireStagingRefused(t, pending, first, bad)
		})
	}
	t.Run("duplicate ID with distinct detectors and versions", func(t *testing.T) {
		second := identityPackSource(t, "first", "2", "second-sample")
		requireStagingRefused(t, pending, first, second)
	})
}

func requireStagingRefused(t *testing.T, pending PackSource, sources ...PackSource) {
	t.Helper()
	current := PackRevision{Version: BuiltinChainVersion, Revision: 4}
	cas := &recordingIdentityCAS{}
	live := NewPackLifecycleAtRevision(current, ModeDeny, cas, nil)
	_, err := live.Stage(pending.Root, pending.Manifest)
	require.NoError(t, err)
	shadow, staged := live.ShadowHook(), live.staged
	if len(sources) == 1 {
		_, err = live.Stage(sources[0].Root, sources[0].Manifest)
	} else {
		_, err = live.StageSources(sources)
	}
	require.Error(t, err)
	require.Equal(t, "pending@1", live.StagedVersion())
	require.Same(t, shadow, live.ShadowHook())
	require.Same(t, staged, live.staged)
	require.Equal(t, current, live.Selection())
	require.Nil(t, live.active)
	require.Zero(t, cas.legacyCalls)
	require.Empty(t, cas.revisions)
}

func TestRevisionActivateUsesSortedPackIdentityWithAtInVersion(t *testing.T) {
	alpha := identityPackSource(t, "alpha", "2@rc", "alpha-sample")
	zeta := identityPackSource(t, "zeta", "1", "zeta-sample")
	current := PackRevision{Version: BuiltinChainVersion, Revision: 4}
	cas := &recordingIdentityCAS{}
	live := NewPackLifecycleAtRevision(current, ModeDeny, cas, nil)
	verified, err := live.StageSources([]PackSource{zeta, alpha})
	require.NoError(t, err)
	const label = "alpha@2@rc,zeta@1"
	require.Equal(t, label, live.StagedVersion())
	require.Equal(t, label, verified.Manifest.PackVersion)
	require.Zero(t, cas.legacyCalls)
	require.Empty(t, cas.revisions)
	require.NoError(t, live.Activate(t.Context()))
	a, z := sha256.Sum256(alpha.Manifest), sha256.Sum256(zeta.Manifest)
	proof := sha256.Sum256(append(append([]byte("guardpacks.v1/manifests\x00"), a[:]...), z[:]...))
	target := PackRevision{Version: label, ManifestSHA256: fmt.Sprintf("%x", proof)}
	require.Zero(t, cas.legacyCalls)
	require.Equal(t, [][2]PackRevision{{current, target}}, cas.revisions)
	for _, text := range []string{"alpha-sample", "zeta-sample"} {
		_, hits, err := live.ActiveHook().Apply(text)
		require.ErrorIs(t, err, ErrDenied)
		require.Len(t, hits, 1)
		require.Equal(t, OutcomeDeny, hits[0].Outcome)
	}
}

func TestRevisionStageSignedPackKeepsLocalCompatibility(t *testing.T) {
	key := newSigningFixture(t)
	verifier := testVerifier(t, key)
	root, data := writeSignedPack(t, key, "alpha,beta", "1", testSignKeyID)
	legacy := &lifecycleCAS{}
	local := NewPackLifecycleWithVerifier(BuiltinChainVersion, ModeDeny, legacy, verifier)
	_, err := local.Stage(root, data)
	require.NoError(t, err)
	require.NoError(t, local.Activate(t.Context()))
	require.Equal(t, "alpha,beta@1", legacy.to)
	_, _, err = local.ActiveHook().Apply("CUSTOM_SIGNED_MARKER_42")
	require.ErrorIs(t, err, ErrDenied)

	cas := &recordingIdentityCAS{}
	durable := NewPackLifecycleWithVerifier(BuiltinChainVersion, ModeDeny, cas, verifier)
	_, err = durable.Stage(root, data)
	require.ErrorContains(t, err, "invalid durable pack ID")
	require.Empty(t, durable.StagedVersion())
	require.Nil(t, durable.ShadowHook())
	require.Error(t, durable.Activate(t.Context()))
	require.Zero(t, cas.legacyCalls)
	require.Empty(t, cas.revisions)
}
