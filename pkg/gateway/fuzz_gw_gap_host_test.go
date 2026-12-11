package cli

import (
	"encoding/hex"
	"testing"
)

// FuzzGwGapSeedPostures checks gateway feature wiring and its failure contracts.
func FuzzGwGapSeedPostures(f *testing.F) {
	fuzzSeedTarget(f, fuzzGwGapPacks, fuzzGwGapWiring, fuzzGwGapHTTP, fuzzGwGapStore, fuzzGwGapCache)
}

func gwGapDispatch(f *fuzzSeedRegistrar, postures ...func(*testing.T, string)) {
	f.Helper()
	for i := range postures {
		f.Add(uint(i), []byte("garden"))
	}
	f.Fuzz(func(t *testing.T, sel uint, payload []byte) {
		t.Helper()
		postures[sel%uint(len(postures))](t, "note-"+hex.EncodeToString(payload[:min(len(payload), 32)]))
	})
}
