package cli

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func fuzzGpGapPolicy(f *fuzzSeedRegistrar) {
	f.Helper()
	gpGapDispatch(f, gpGapPolicyEditExtentAtEnd, gpGapPolicyEventWithoutContext)
}

func gpGapPolicyEditExtentAtEnd(t *testing.T, _ string) {
	t.Helper()
	// An edit start at the end of the original text leaves the whole
	// remainder as one edit, the same extent as texts that never realign.
	endOrig, endMut := editExtent("abc", "wxyz", len("abc"), 0, 8)
	require.Equal(t, len("abc"), endOrig)
	require.Equal(t, len("wxyz"), endMut)
}

// An absent context carries no stamped decision record: the reader answers
// "none" instead of dereferencing it.
func gpGapPolicyEventWithoutContext(t *testing.T, _ string) {
	t.Helper()
	var absent context.Context
	require.Equal(t, "", policyEventFrom(absent))
}
