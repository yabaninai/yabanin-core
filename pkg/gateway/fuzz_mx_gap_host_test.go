package cli

import (
	"encoding/hex"
	"testing"
)

// FuzzMxGapSeedPostures covers gateway labels, caching, events, and shutdown.
func FuzzMxGapSeedPostures(f *testing.F) {
	fuzzSeedTarget(f, fuzzMxGapLabels, fuzzMxGapEvents, fuzzMxGapCache, fuzzMxGapDrain)
}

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
