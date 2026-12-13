package adminstore

// A grant token has one spelling: the lowercase hex of 32 random bytes, as
// issuance mints it. ValidRequestPayloadGrantToken is the single rule every
// consumer applies; the rows below are written out by hand.

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestValidRequestPayloadGrantToken(t *testing.T) {
	const issued = "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0"
	require.Len(t, issued, 64)
	cases := []struct {
		name     string
		spelling string
		valid    bool
	}{
		{name: "the issued spelling", spelling: issued, valid: true},
		{name: "all zeroes", spelling: strings.Repeat("0", 64), valid: true},
		{name: "all f", spelling: strings.Repeat("f", 64), valid: true},
		{name: "empty", spelling: ""},
		{name: "blank", spelling: "   "},
		{name: "one digit short", spelling: issued[:63]},
		{name: "one digit long", spelling: issued + "0"},
		{name: "twice as long", spelling: issued + issued},
		{name: "a quarter of the bytes", spelling: issued[:16]},
		{name: "uppercase hex", spelling: strings.ToUpper(issued)},
		{name: "one uppercase digit", spelling: issued[:1] + "F" + issued[2:]},
		{name: "leading space", spelling: " " + issued},
		{name: "trailing space", spelling: issued + " "},
		{name: "trailing newline", spelling: issued + "\n"},
		{name: "embedded NUL", spelling: issued[:8] + "\x00" + issued[8:]},
		{name: "percent-escaped digit", spelling: "%" + issued[1:]},
		{name: "not hex", spelling: "g" + issued[1:]},
		{name: "0x prefix", spelling: "0x" + issued[2:]},
		{name: "non-ASCII", spelling: issued[:1] + "é" + issued[2:]},
		{name: "a grant id (16 bytes, dashed)", spelling: "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.valid, ValidRequestPayloadGrantToken(tc.spelling))
		})
	}
}

// Issuance mints the one spelling the rule accepts: the token a client is
// handed is redeemable by it, in every scope.
func TestRequestPayloadGrant_IssuedTokensCarryTheValidSpelling(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	store := newForTest(newPayloadGrantFakeDB(), newTestLogger(), nil)
	scopes := []string{RequestPayloadScopeRead, RequestPayloadScopeOriginals}
	for i, scope := range scopes {
		grant, err := store.CreateRequestPayloadGrantScope("org-a", "request-a", "root-a", scope, time.Minute, now)
		require.NoError(t, err)
		require.Len(t, grant.Token, 64)
		require.True(t, ValidRequestPayloadGrantToken(grant.Token), "token #%d", i)
		require.NotEqual(t, grant.ID, grant.Token, "the id names the grant; the token bears it")
	}
}
