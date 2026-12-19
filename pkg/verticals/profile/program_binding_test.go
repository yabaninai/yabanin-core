package profile_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/verticals/internal/installed"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

func TestPinnedProgramBinding(t *testing.T) {
	dir := t.TempDir()
	pin := writeProfile(t, dir, inventory)
	asset := installed.Asset{ID: "example.local", Region: "GLOBAL", Digest: pin}
	var first, second, broken installed.Snapshot
	rev := first.Bind(asset, dir, pin)
	p, err := rev.Program()
	require.NoError(t, err)
	require.NoError(t, p.Add("pool", "a"))
	rev.SetRules(policy.ResidencyRule{})
	in := policy.EvalContext{ModelRequested: "b"}
	require.Equal(t, []string{`pool "b"`}, rev.Evaluate(t.Context(), in, nil).Violations)
	in.ModelRequested = "a"
	require.True(t, rev.Evaluate(t.Context(), in, nil).Allowed)
	q, err := second.Bind(asset, dir, pin).Program()
	require.NoError(t, err)
	size, err := q.Size("pool")
	require.NoError(t, err)
	require.Zero(t, size)
	bad := broken.Bind(asset, dir, strings.Repeat("0", 64))
	_, err = bad.Program()
	require.ErrorIs(t, err, profile.ErrDigestMismatch)
	_, err = broken.Bind(asset, dir, pin).Program()
	require.ErrorIs(t, err, profile.ErrDigestMismatch)
	require.Empty(t, bad.Digest())
	newPin := writeProfile(t, dir, example)
	same, err := first.Bind(asset, dir, newPin).Program()
	require.NoError(t, err)
	require.Same(t, p, same)
	require.Equal(t, pin, rev.Digest())
	out, err := rev.Report(t.Context(), "org", "", "", "")
	require.NoError(t, err)
	require.Equal(t, `{"shelf":"tools","owner":"org","entries":0,"slots":3}`, string(out))
	var legacy installed.Snapshot
	_, err = legacy.Bind(asset, dir, newPin).Program()
	require.ErrorIs(t, err, profile.ErrCapability)
}
