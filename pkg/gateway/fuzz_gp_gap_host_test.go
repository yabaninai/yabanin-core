package cli

import (
	"encoding/hex"
	"testing"
)

// gpGapDispatch is the fuzz function of the fuzzGpGap* sets, which
// FuzzGatewayPolicySeedPostures hosts.
func gpGapDispatch(f *fuzzSeedRegistrar, postures ...func(*testing.T, string)) {
	f.Helper()
	for i := range postures {
		f.Add(uint(i), []byte("garden"))
	}
	f.Fuzz(func(t *testing.T, selector uint, raw []byte) {
		t.Helper()
		posture := postures[selector%uint(len(postures))]
		// Mutations vary fixture content without changing its syntax.
		text := "note-" + hex.EncodeToString(raw[:min(len(raw), 32)])
		t.Run(fuzzSeedFunctionName(posture), func(t *testing.T) {
			t.Helper()
			posture(t, text)
		})
	})
}
