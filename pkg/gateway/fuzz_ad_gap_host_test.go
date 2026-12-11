package cli

import (
	"encoding/hex"
	"testing"
)

// FuzzAdGapSeedPostures checks gateway admission, upstream and credential contracts.
func FuzzAdGapSeedPostures(f *testing.F) {
	fuzzSeedTarget(f, fuzzAdGapUpstream, fuzzAdGapCredPool, fuzzAdGapRateLimit,
		fuzzAdGapReservationDenials, fuzzAdGapReservation)
}

func adGapDispatch(f *fuzzSeedRegistrar, postures ...func(*testing.T, string)) {
	f.Helper()
	for i := range postures {
		f.Add(i, []byte("garden"))
	}
	f.Fuzz(func(t *testing.T, selector int, payload []byte) {
		t.Helper()
		i := selector % len(postures)
		if i < 0 {
			i += len(postures)
		}
		postures[i](t, "note-"+hex.EncodeToString(payload[:min(len(payload), 64)]))
	})
}
