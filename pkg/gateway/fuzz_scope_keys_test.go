package cli

import (
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/labels"
)

// fuzzSeedScopeKeys pins hermetic Redis key and trace-stamp contracts: the
// rate-limit key namespaces are stable, and an oversized completeness stamp
// is evicted oldest-last down to its truncated form.
func fuzzSeedScopeKeys(f *fuzzSeedRegistrar) {
	for sel := byte(0); sel <= 1; sel++ {
		f.Add(sel)
	}
	f.Fuzz(func(t *testing.T, sel byte) {
		t.Helper()
		switch sel % 2 {
		case 0:
			fuzzScopeKeysRateLimit(t)
		case 1:
			fuzzScopeKeysTraceStamp(t)
		}
	})
}

// fuzzScopeKeysRateLimit pins the zset/hash key of every rate-limit window:
// the reconcile script addresses them by literal name.
func fuzzScopeKeysRateLimit(t *testing.T) {
	t.Helper()
	ref := rateLimitScopeRef{scope: "org", id: "o1"}
	for _, tc := range []struct{ got, want string }{
		{ref.rpmZSet(), "gwrl:rpm:org:o1"},
		{ref.tpmZSet(), "gwrl:tpm:org:o1"},
		{ref.tpmHash(), "gwrl:tpmw:org:o1"},
		{ref.itpmZSet(), "gwrl:itpm:org:o1"},
		{ref.itpmHash(), "gwrl:itpmw:org:o1"},
		{ref.otpmZSet(), "gwrl:otpm:org:o1"},
		{ref.otpmHash(), "gwrl:otpmw:org:o1"},
	} {
		if tc.got != tc.want {
			t.Fatalf("rate-limit key = %q, want %q", tc.got, tc.want)
		}
	}
}

// fuzzScopeKeysTraceStamp pins the bounded stamp: a value past the label
// limit keeps the bounded reason count, then sheds its newest reasons until
// it fits, and always ends on the truncation marker.
func fuzzScopeKeysTraceStamp(t *testing.T) {
	t.Helper()
	if labels.MaxValueLen < 60 || traceStampMaxReasons < 2 {
		t.Fatalf("label limit %d / reason bound %d leave no room for an oversized stamp", labels.MaxValueLen, traceStampMaxReasons)
	}
	unit := labels.MaxValueLen / 3

	single := traceCompletenessEnvelope{Reasons: []string{strings.Repeat("x", 3*unit)}}.marshalBounded()
	if !strings.Contains(single, traceStampReasonsTruncatedCode) || strings.Contains(single, "xxxx") || len(single) > labels.MaxValueLen {
		t.Fatalf("one oversized reason stamped as %q, want only the truncation marker within the label limit", single)
	}

	// A stamp can only exceed the limit through its reasons; a reasonless
	// envelope is returned as rendered so the guard stays total.
	bare := traceCompletenessEnvelope{Completeness: strings.Repeat("y", 3*unit)}.marshalBounded()
	if !strings.Contains(bare, "yyyy") || strings.Contains(bare, traceStampReasonsTruncatedCode) {
		t.Fatalf("reasonless stamp %q was rewritten, want it rendered unchanged", bare)
	}

	fuzzScopeKeysAssertCrowdedStamp(t, unit)
}

// fuzzScopeKeysAssertCrowdedStamp pins the eviction of a stamp holding more
// reasons than the bound keeps: the oldest reason and the truncation marker
// survive, the newest reasons are shed, and the result fits the label limit.
func fuzzScopeKeysAssertCrowdedStamp(t *testing.T, unit int) {
	t.Helper()
	reason := func(c byte) string { return strings.Repeat(string(c), unit) }
	crowded := traceCompletenessEnvelope{Reasons: []string{
		reason('a'), reason('b'), reason('c'), reason('d'), reason('e'),
	}}.marshalBounded()
	for _, want := range []string{reason('a'), traceStampReasonsTruncatedCode} {
		if !strings.Contains(crowded, want) {
			t.Fatalf("bounded stamp %q lost %q", crowded, want[:16])
		}
	}
	for _, gone := range []string{reason('c'), reason('d'), reason('e')} {
		if strings.Contains(crowded, gone) {
			t.Fatalf("bounded stamp %q kept the evicted reason %q", crowded, gone[:16])
		}
	}
	if len(crowded) > labels.MaxValueLen {
		t.Fatalf("bounded stamp is %d bytes, want at most the %d-byte label limit", len(crowded), labels.MaxValueLen)
	}
}
