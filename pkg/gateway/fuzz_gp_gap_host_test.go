package cli

import (
	"encoding/hex"
	"testing"
)

// FuzzGpGapSeedPostures covers guard evaluation, durable packs, shadow dispatch,
// the policy pipeline's pure edit helpers, and the fail-closed exits that only
// a substituted dependency can reach.
func FuzzGpGapSeedPostures(f *testing.F) {
	f.Helper()
	fuzzSeedTarget(f, fuzzGpGapDurable, fuzzGpGapGuards, fuzzGpGapShadow, fuzzGpGapShadowAdmin,
		fuzzGpGapPolicy, fuzzGpGapSeamsEgress, fuzzGpGapSeamsGuard, fuzzGpGapSeamsRandom,
		fuzzGpGapSeamsStream, fuzzGpGapSeamsPolicy)
}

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
