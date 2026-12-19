package profile

import (
	"testing"

	"github.com/stretchr/testify/require"
)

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
			host := defaultCapabilities()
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
