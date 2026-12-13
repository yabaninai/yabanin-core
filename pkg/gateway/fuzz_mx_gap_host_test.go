package cli

import (
	"encoding/hex"
	"testing"
)

// mxGapDispatch is the fuzz function of the fuzzMxGap* sets, which
// FuzzGatewayInfrastructureSeedPostures hosts.
func mxGapDispatch(f *fuzzSeedRegistrar, postures ...func(*testing.T, string)) {
	f.Helper()
	for i := range postures {
		f.Add(i, []byte("garden"))
	}
	f.Fuzz(func(t *testing.T, selector int, payload []byte) {
		t.Helper()
		text := "note-" + hex.EncodeToString(payload[:min(len(payload), 64)])
		postures[(selector%len(postures)+len(postures))%len(postures)](t, text)
	})
}
