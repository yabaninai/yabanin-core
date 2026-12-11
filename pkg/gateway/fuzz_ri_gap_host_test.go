package cli

import (
	"encoding/hex"
	"testing"
)

// FuzzRiGapSeedPostures checks native response delivery and durable invocation outcomes.
func FuzzRiGapSeedPostures(f *testing.F) {
	fuzzSeedTarget(f, fuzzRiGapResponses, fuzzRiGapRelay, fuzzRiGapInvocation, fuzzRiGapDB)
}

func riGapDispatch(f *fuzzSeedRegistrar, postures ...func(*testing.T, string)) {
	f.Helper()
	var index byte
	for range postures {
		f.Add(index, []byte("garden"))
		index++
	}
	f.Fuzz(func(t *testing.T, sel byte, payload []byte) {
		t.Helper()
		postures[int(sel)%len(postures)](t, "note-"+hex.EncodeToString(payload[:min(len(payload), 64)]))
	})
}
