package cli

import (
	"encoding/hex"
	"testing"
)

// sbGapDispatch is the fuzz function of the fuzzSbGap* sets and the pack
// service transport and accounting seeds, which
// FuzzGatewayInfrastructureSeedPostures hosts.
func sbGapDispatch(f *fuzzSeedRegistrar, postures ...func(*testing.T, string)) {
	f.Helper()
	for i := range postures {
		f.Add(i, []byte("garden"))
	}
	f.Fuzz(func(t *testing.T, sel int, payload []byte) {
		t.Helper()
		text := "note-" + hex.EncodeToString(payload[:min(len(payload), 32)])
		index := sel % len(postures)
		if index < 0 {
			index += len(postures)
		}
		posture := postures[index]
		t.Run(fuzzSeedFunctionName(posture), func(t *testing.T) {
			t.Helper()
			posture(t, text)
		})
	})
}
