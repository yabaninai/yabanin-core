package policystore

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/guardhooks"
)

func TestGuardPackStateSelectionForStartup(t *testing.T) {
	require.Equal(t, guardhooks.PackRevision{Version: "core"}, GuardPackState{}.Selection(), "no durable state")
	legacy := GuardPackState{ActiveVersion: "alpha@1", PreviousVersion: "core"}
	require.Equal(t, guardhooks.PackRevision{Version: "alpha@1"}, legacy.Selection(), "legacy state stays unpinned")

	proof, previousProof := strings.Repeat("a", 64), strings.Repeat("b", 64)
	restored := GuardPackState{
		ActiveVersion: "core", Revision: 2,
		PreviousVersion: "alpha@1", PreviousManifestSHA256: previousProof,
	}
	require.Equal(t, guardhooks.PackRevision{Version: "core", Revision: 2}, restored.Selection(), "built-in rollback")
	pinned := GuardPackState{
		ActiveVersion: "alpha@1", ActiveManifestSHA256: proof, Revision: 3,
		PreviousVersion: "beta@1", PreviousManifestSHA256: previousProof,
	}
	want := guardhooks.PackRevision{Version: "alpha@1", ManifestSHA256: proof, Revision: 3}
	require.Equal(t, want, pinned.Selection(), "pinned state uses the active proof")
}

func TestGuardPolicyCASRevisionWithoutStorage(t *testing.T) {
	ctx := t.Context()
	core := guardhooks.PackRevision{Version: "core"}
	pack := guardhooks.PackRevision{Version: "alpha@1", ManifestSHA256: strings.Repeat("a", 64)}
	var nilCAS *GuardPolicyCAS
	require.ErrorIs(t, nilCAS.CompareAndSwapRevision(ctx, core, pack), ErrNoDB)
	cas := NewGuardPolicyCAS(nil)
	require.ErrorIs(t, cas.CompareAndSwapRevision(ctx, core, pack), ErrNoDB)
	pack.Revision = 1
	require.ErrorIs(t, cas.CompareAndSwapRevision(ctx, pack, core), ErrNoDB, "built-in restore")
}

func TestGuardPolicyCASRevisionRejectsSameVersion(t *testing.T) {
	from := guardhooks.PackRevision{Version: "alpha@1", ManifestSHA256: strings.Repeat("a", 64), Revision: 1}
	to := guardhooks.PackRevision{Version: "alpha@1", ManifestSHA256: strings.Repeat("b", 64)}
	err := NewGuardPolicyCAS(nil).CompareAndSwapRevision(t.Context(), from, to)
	require.ErrorIs(t, err, ErrGuardPackConflict)
}

func TestGuardPolicyCASRevisionRejectsMalformedTransitionBeforeStorage(t *testing.T) {
	cas := NewGuardPolicyCAS(nil)
	proof := strings.Repeat("a", 64)
	core := guardhooks.PackRevision{Version: "core"}
	pack := guardhooks.PackRevision{Version: "alpha@1", ManifestSHA256: proof}
	for _, tc := range []struct {
		name     string
		from, to guardhooks.PackRevision
	}{
		{"empty source version", guardhooks.PackRevision{}, pack},
		{"negative source revision", guardhooks.PackRevision{Version: "core", Revision: -1}, pack},
		{"empty target version", core, guardhooks.PackRevision{ManifestSHA256: proof}},
		{"caller-assigned target revision", core, guardhooks.PackRevision{Version: "alpha@1", ManifestSHA256: proof, Revision: 1}},
		{"negative target revision", core, guardhooks.PackRevision{Version: "alpha@1", ManifestSHA256: proof, Revision: -1}},
		{"proof on built-in restore", guardhooks.PackRevision{Version: "alpha@1", ManifestSHA256: proof, Revision: 1}, guardhooks.PackRevision{Version: "core", ManifestSHA256: proof}},
		{"overlong external proof", core, guardhooks.PackRevision{Version: "alpha@1", ManifestSHA256: proof + "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := cas.CompareAndSwapRevision(t.Context(), tc.from, tc.to)
			require.EqualError(t, err, "invalid guard pack revision transition")
			require.NotErrorIs(t, err, ErrNoDB)
			require.NotErrorIs(t, err, ErrGuardPackConflict)
		})
	}
}
