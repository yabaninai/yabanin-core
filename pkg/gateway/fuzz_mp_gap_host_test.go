package cli

import (
	"encoding/hex"
	"testing"
)

// FuzzMpGapSeedPostures checks native tool gating and streaming policy boundaries.
func FuzzMpGapSeedPostures(f *testing.F) {
	fuzzSeedTarget(f, fuzzMpGapNative, fuzzMpGapPolicy)
}

func mpGapDispatch(f *fuzzSeedRegistrar, postures ...func(*testing.T, string)) {
	f.Helper()
	for i := range postures {
		f.Add(i, []byte("garden"))
	}
	f.Fuzz(func(t *testing.T, sel int, raw []byte) {
		t.Helper()
		text := "note-" + hex.EncodeToString(raw[:min(len(raw), 64)])
		idx := sel % len(postures)
		if idx < 0 {
			idx += len(postures)
		}
		postures[idx](t, text)
	})
}
