package cli

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/circuit"
)

// fuzzSeedScopeWiring pins hermetic scope and pool helpers: which breaker an
// attempt consults, and which credential may serve it.
func fuzzSeedScopeWiring(f *fuzzSeedRegistrar) {
	for sel := byte(0); sel <= 3; sel++ {
		f.Add(sel)
	}
	f.Fuzz(func(t *testing.T, sel byte) {
		t.Helper()
		switch sel % 4 {
		case 0:
			fuzzScopeWiringResolvedScope(t)
		case 1:
			fuzzScopeWiringResolveEnv(t)
		case 2:
			fuzzScopeWiringAllOpen(t)
		case 3:
			fuzzScopeWiringCredRotation(t)
		}
	})
}

// fuzzScopeWiringResolvedScope pins the granularity contract: the zero
// value and any unknown value resolve to per-endpoint (0); only the global
// kill-switch scope (1) is kept.
func fuzzScopeWiringResolvedScope(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		scope circuit.Scope
		want  circuit.Scope
	}{
		{circuit.Scope(0), circuit.Scope(0)},
		{circuit.Scope(1), circuit.Scope(1)},
		{circuit.Scope(42), circuit.Scope(0)},
	} {
		if got := (CircuitScopeWiring{Scope: tc.scope}).ResolvedScope(); got != tc.want {
			t.Fatalf("ResolvedScope(%d) = %d, want %d", tc.scope, got, tc.want)
		}
	}
}

// fuzzScopeWiringResolveEnv pins the YABANIN_CIRCUIT_SCOPE knob: empty and
// both per-endpoint spellings stay quiet, "global" is the kill switch, and
// an unknown value falls back with a warning that names the knob.
func fuzzScopeWiringResolveEnv(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		raw  string
		want circuit.Scope
	}{
		{"", circuit.Scope(0)},
		{" Per_Endpoint ", circuit.Scope(0)},
		{"per-endpoint", circuit.Scope(0)},
		{"global", circuit.Scope(1)},
	} {
		scope, note := ResolveCircuitScope(tc.raw)
		if scope != tc.want || note != "" {
			t.Fatalf("ResolveCircuitScope(%q) = (%d, %q), want (%d, no note)", tc.raw, scope, note, tc.want)
		}
	}
	scope, note := ResolveCircuitScope("region")
	if scope != circuit.Scope(0) || !strings.Contains(note, `YABANIN_CIRCUIT_SCOPE "region" is not per-endpoint|global`) {
		t.Fatalf("ResolveCircuitScope(region) = (%d, %q), want per-endpoint with the knob warning", scope, note)
	}
}

// fuzzScopeWiringAllOpen pins the no-dispatch proof: only a breaker
// refusal on the last hop with every attempted hop refused counts.
func fuzzScopeWiringAllOpen(t *testing.T) {
	t.Helper()
	if !allCircuitsOpen(http.StatusServiceUnavailable, 2, 2) {
		t.Fatal("every attempted hop refused must prove no dispatch")
	}
	if allCircuitsOpen(http.StatusServiceUnavailable, 1, 2) || allCircuitsOpen(http.StatusInternalServerError, 2, 2) {
		t.Fatal("a dispatched or non-refusal attempt must not prove no dispatch")
	}
}

// fuzzScopeWiringCredRotation pins the two halves of credential rotation:
// the attribution mask and the quarantine clock.
func fuzzScopeWiringCredRotation(t *testing.T) {
	t.Helper()
	fuzzScopeWiringCredRef(t)
	fuzzScopeWiringQuarantineClock(t)
}

// fuzzScopeWiringCredRef pins the credential attribution mask: an empty
// identity is no reference, the recorded id is cut to eight characters, and
// the last four digits are appended only when recorded.
func fuzzScopeWiringCredRef(t *testing.T) {
	t.Helper()
	attributed := orgCredentialUse{used: true}
	for _, tc := range []struct{ id, last4, want string }{
		{"", "", ""},
		{"short", "", "short"},
		{"credential-1234", "", "credenti"},
		{"credential-1234", "9c11", "credenti:9c11"},
	} {
		attributed.credID, attributed.last4 = tc.id, tc.last4
		if got := attributed.ref(); got != tc.want {
			t.Fatalf("ref() = %q, want %q", got, tc.want)
		}
	}
	// An attempt that used no org credential carries no attribution even
	// when an id was recorded.
	unattributed := orgCredentialUse{credID: attributed.credID}
	if got := unattributed.ref(); got != "" {
		t.Fatalf("ref() without an org credential = %q, want empty", got)
	}
}

// fuzzScopeWiringQuarantineClock pins the quarantine clock: a deadline equal
// to now has already expired, the earliest live deadline is the rotation
// time, and the empty endpoint is never a pool snapshot key.
func fuzzScopeWiringQuarantineClock(t *testing.T) {
	t.Helper()
	now := time.Date(2026, 12, 11, 7, 0, 0, 0, time.UTC)
	var zero time.Time
	past, future := now.Add(-time.Minute), now.Add(time.Minute)
	for _, tc := range []struct {
		until time.Time
		want  bool
	}{
		{zero, true},
		{past, true},
		{now, true},
		{future, false},
	} {
		if got := eligibleAt(adminstore.OrgCredentialPoolEntry{QuarantinedUntil: tc.until}, now); got != tc.want {
			t.Fatalf("eligibleAt(until %s) = %v, want %v", tc.until, got, tc.want)
		}
	}
	later := future.Add(time.Hour)
	for _, tc := range []struct {
		untils []time.Time
		want   time.Time
	}{
		{nil, zero},
		{[]time.Time{zero}, zero},
		{[]time.Time{later, future}, future},
		{[]time.Time{future, later}, future},
	} {
		entries := make([]adminstore.OrgCredentialPoolEntry, len(tc.untils))
		for i, until := range tc.untils {
			entries[i].QuarantinedUntil = until
		}
		if got := earliestQuarantineReturn(entries); !got.Equal(tc.want) {
			t.Fatalf("earliestQuarantineReturn(%v) = %s, want %s", tc.untils, got, tc.want)
		}
	}

	pool := newOrgCredsPool(nil, nil, 0, nil)
	if pool.ttl != orgCredsPoolTTL || pool.ttl <= 0 {
		t.Fatalf("default pool ttl = %s, want the probe ttl %s", pool.ttl, orgCredsPoolTTL)
	}
	pool.invalidate("org1", "openai", "")
	pool.invalidate("org1", "openai", "https://up.example.com/v1")
	if len(pool.states) != 0 {
		t.Fatalf("invalidate left %d snapshots, want none", len(pool.states))
	}
}
