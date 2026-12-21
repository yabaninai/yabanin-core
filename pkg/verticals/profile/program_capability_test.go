package profile

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policy"
)

func TestLoadForHostGrantsOnlyWhatTheHostDeclares(t *testing.T) {
	dir := t.TempDir()
	pin := pinService(t, dir, serviceProfile)
	_, err := LoadForHost(dir, "example.local", policy.RegionGlobal, pin, DefaultCapabilities())
	require.ErrorIs(t, err, ErrCapability)
	host := DefaultCapabilities().WithRemoteEvaluate(1)
	p, err := LoadForHost(dir, "example.local", policy.RegionGlobal, pin, host)
	require.NoError(t, err)
	require.Equal(t, "example.local", p.ID())
	require.Equal(t, 1, host.major("remote_evaluate"))
	require.Zero(t, DefaultCapabilities().major("remote_evaluate"), "a granted value leaves the default untouched")
	_, err = LoadForHost(dir, "example.local", policy.Region("US"), pin, host)
	require.ErrorIs(t, err, ErrInvalid, "the selected identity still has to match the document")
}

func TestHostCapabilityRanges(t *testing.T) {
	for _, tc := range []struct {
		name                string
		installed, min, max int
		refusal             string
	}{
		{"lower endpoint", 1, 1, 2, ""}, {"upper endpoint", 1, 1, 1, ""},
		{"below", 1, 2, 3, "remote_evaluate requires [2,3]"},
		{"above", 2, 1, 1, "remote_evaluate requires [1,1]"},
		{"unwired", 0, 1, 1, "remote_evaluate requires [1,1]"},
		{"zero range", 0, 0, 0, "remote_evaluate requires [0,0]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := DefaultCapabilities()
			host.remoteEvaluate = tc.installed
			doc := programDoc{Requires: map[string]majorRange{"local_operators": {1, 1}, "remote_evaluate": {tc.min, tc.max}}}
			err := doc.resolve(host)
			if tc.refusal == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrCapability)
			require.ErrorContains(t, err, tc.refusal)
		})
	}
}
