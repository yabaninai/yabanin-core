package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

const (
	adGapPoolOrg      = "org-a"
	adGapPoolProvider = "openai-compat"
	adGapPoolURL      = "https://provider.invalid/v1"
	adGapPoolKey      = adGapPoolOrg + "\x00" + adGapPoolProvider + "\x00" + adGapPoolURL
	adGapPoolID       = "11111111-aaaa-4aaa-8aaa-000000000001"
)

func fuzzAdGapCredPool(f *fuzzSeedRegistrar) {
	f.Helper()
	adGapDispatch(f, adGapPoolRoundTrip, adGapPoolResolveFailure, adGapPoolEmptyPin,
		adGapPoolVersionRefresh, adGapPoolVersionOutage, adGapPoolConcurrentInvalidate,
		adGapPoolWriteFailure, adGapPoolDeletedFeedback, adGapPoolResetErrors,
		adGapPoolVersionWriteFailure, adGapPoolEvicts)
}

func adGapPoolFixture(text string, versions OrgCredsVersionStore) (*stubCredPoolStore, *orgCredsPool, *time.Time) {
	clock := time.Date(2030, time.December, 31, 22, 0, 0, 0, time.FixedZone("UTC-5", -5*60*60))
	store := newStubCredPoolStore(stubPoolCred{id: adGapPoolID, last4: "0001", key: text, enabled: true, version: 3})
	pool := newTestCredPool(store, versions, clock)
	pool.now = func() time.Time { return clock }
	store.nowFn = pool.now
	return store, pool, &clock
}

func adGapPoolPin(t *testing.T, pool *orgCredsPool, want string) orgCredentialUse {
	t.Helper()
	use, plain, ok, err := pool.pickAndResolve(t.Context(), adGapPoolOrg, adGapPoolProvider, adGapPoolURL)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, adGapPoolID, use.credID)
	require.Equal(t, "11111111:0001", use.ref())
	require.Equal(t, want, plain)
	return use
}

func adGapPoolRoundTrip(t *testing.T, text string) {
	t.Helper()
	versions := &stubOrgVersions{versions: map[string]int64{}}
	store, pool, clock := adGapPoolFixture(text, versions)
	var logs strings.Builder
	pool.log = adGapDebugLogger(&logs)
	use := adGapPoolPin(t, pool, text)
	pool.recordOutcome(t.Context(), adGapPoolOrg, adGapPoolProvider, use, http.StatusUnauthorized)
	require.Equal(t, clock.UnixNano(), versions.versions[adGapPoolOrg])
	writes := store.quarantineLog()
	require.Len(t, writes, 1)
	require.Equal(t, stubQuarantineCall{org: adGapPoolOrg, credID: adGapPoolID, version: 3,
		until: time.Date(2031, time.January, 2, 0, 0, 0, 0, time.UTC)}, writes[0])
	_, plain, ok, err := pool.pickAndResolve(t.Context(), adGapPoolOrg, adGapPoolProvider, adGapPoolURL)
	require.ErrorIs(t, err, errOrgCredsAllQuarantined)
	require.ErrorContains(t, err, "earliest return 2031-01-02T00:00:00Z")
	require.Empty(t, plain)
	require.False(t, ok)
	require.Equal(t, 1, store.resolves(), "no decrypt while all credentials are quarantined")
	*clock = clock.Add(time.Minute)
	require.NoError(t, pool.ResetOrgCredential(t.Context(), adGapPoolOrg, adGapPoolProvider, adGapPoolURL, adGapPoolID))
	require.Equal(t, clock.UnixNano(), versions.versions[adGapPoolOrg])
	writes = store.quarantineLog()
	require.Len(t, writes, 2)
	require.Equal(t, clock.Add(-time.Second), writes[1].until)
	adGapPoolPin(t, pool, text)
	require.Contains(t, logs.String(), "org credential pool pinned for upstream key")
	require.Contains(t, logs.String(), "org credential quarantined after upstream rejection")
	require.Contains(t, logs.String(), "org credential quarantine reset")
	require.NotContains(t, logs.String(), text)
}

func adGapPoolResolveFailure(t *testing.T, text string) {
	t.Helper()
	store, pool, _ := adGapPoolFixture(text, nil)
	boom := errors.New("key store unavailable")
	store.resolveErr = boom
	use, plain, ok, err := pool.pickAndResolve(t.Context(), adGapPoolOrg, adGapPoolProvider, adGapPoolURL)
	require.ErrorIs(t, err, boom)
	require.ErrorContains(t, err, "resolve pinned org credential")
	require.Empty(t, use)
	require.Empty(t, plain)
	require.False(t, ok)
	require.Equal(t, 1, store.resolves())
}

func adGapPoolEmptyPin(t *testing.T, text string) {
	t.Helper()
	store, pool, _ := adGapPoolFixture(text, nil)
	store.resolveEmpty[adGapPoolID] = true
	use, plain, ok, err := pool.pickAndResolve(t.Context(), adGapPoolOrg, adGapPoolProvider, adGapPoolURL)
	require.NoError(t, err, "empty plaintext is a miss rather than infrastructure failure")
	require.Empty(t, use)
	require.Empty(t, plain)
	require.False(t, ok)
	require.Equal(t, 2, store.lists(), "the stale pin forces one refresh")
	require.Equal(t, 2, store.resolves())
	require.Empty(t, store.quarantineLog())
}

func adGapPoolVersionRefresh(t *testing.T, text string) {
	t.Helper()
	versions := &stubOrgVersions{versions: map[string]int64{}}
	store, pool, clock := adGapPoolFixture(text, versions)
	adGapPoolPin(t, pool, text)
	*clock = clock.Add(pool.ttl)
	adGapPoolPin(t, pool, text)
	require.Equal(t, 1, store.lists(), "the version match preserves the cached snapshot")
	*clock = clock.Add(pool.ttl)
	require.NoError(t, versions.SetOrgCredsVersion(t.Context(), adGapPoolOrg, 42))
	store.rotate(adGapPoolID, text+"-rotated")
	adGapPoolPin(t, pool, text+"-rotated")
	require.Equal(t, 2, store.lists(), "a version change forces a re-list")
}

func adGapPoolVersionOutage(t *testing.T, text string) {
	t.Helper()
	versions := &stubOrgVersions{versions: map[string]int64{}}
	store, pool, clock := adGapPoolFixture(text, versions)
	var logs strings.Builder
	pool.log = adGapDebugLogger(&logs)
	adGapPoolPin(t, pool, text)
	*clock = clock.Add(pool.ttl)
	versions.getErr = errors.New("version backend unavailable")
	store.setEnabled(adGapPoolID, false)
	_, ok, err := pool.pick(t.Context(), adGapPoolOrg, adGapPoolProvider, adGapPoolURL)
	require.NoError(t, err)
	require.False(t, ok, "re-listing must see the disabled credential")
	require.Equal(t, 2, store.lists())
	require.Contains(t, logs.String(), "version probe failed; re-listing the store")
}

func adGapPoolConcurrentInvalidate(t *testing.T, text string) {
	t.Helper()
	fake := &mockRedisForGateway{getFn: func(context.Context, string) *redis.StringCmd {
		return redis.NewStringResult("42", nil)
	}}
	store, pool, clock := adGapPoolFixture(text, NewOrgCredsVersionStore(fake, nil))
	adGapPoolPin(t, pool, text)
	*clock = clock.Add(pool.ttl)
	// Invalidation while the version read is in flight must win over the old snapshot.
	fake.getFn = func(context.Context, string) *redis.StringCmd {
		pool.invalidate(adGapPoolOrg, adGapPoolProvider, adGapPoolURL)
		return redis.NewStringResult("42", nil)
	}
	store.setEnabled(adGapPoolID, false)
	entry, ok, err := pool.pick(t.Context(), adGapPoolOrg, adGapPoolProvider, adGapPoolURL)
	require.NoError(t, err)
	require.False(t, ok)
	require.Empty(t, entry)
	require.Equal(t, 2, store.lists(), "must not resurrect an invalidated snapshot even if the version matched")
}

func adGapPoolWriteFailure(t *testing.T, text string) {
	t.Helper()
	versions := &stubOrgVersions{versions: map[string]int64{}}
	store, pool, _ := adGapPoolFixture(text, versions)
	var logs strings.Builder
	pool.log = adGapDebugLogger(&logs)
	store.quarantineErr = errors.New("quarantine write backend down")
	use := adGapPoolPin(t, pool, text)
	pool.recordOutcome(t.Context(), adGapPoolOrg, adGapPoolProvider, use, http.StatusUnauthorized)
	require.Empty(t, store.quarantineLog())
	require.Empty(t, versions.versions)
	adGapPoolPin(t, pool, text)
	require.Equal(t, 1, store.lists(), "failed write must preserve the usable snapshot")
	require.Contains(t, logs.String(), "org credential quarantine write failed")
	require.NotContains(t, logs.String(), text)
}

func adGapPoolDeletedFeedback(t *testing.T, text string) {
	t.Helper()
	versions := &stubOrgVersions{versions: map[string]int64{}}
	store, pool, _ := adGapPoolFixture(text, versions)
	use := adGapPoolPin(t, pool, text)
	store.creds = nil
	pool.recordOutcome(t.Context(), adGapPoolOrg, adGapPoolProvider, use, http.StatusTooManyRequests)
	require.Empty(t, store.quarantineLog())
	require.Empty(t, versions.versions, "late feedback must not invalidate on a deleted row")
	require.Contains(t, pool.states, adGapPoolKey)
}

func adGapPoolResetErrors(t *testing.T, text string) {
	t.Helper()
	versions := &stubOrgVersions{versions: map[string]int64{}}
	store, pool, _ := adGapPoolFixture(text, versions)
	var unwired *orgCredsPool
	require.ErrorContains(t, unwired.ResetOrgCredential(t.Context(), adGapPoolOrg, adGapPoolProvider, adGapPoolURL, adGapPoolID), "not wired")
	require.ErrorContains(t, pool.ResetOrgCredential(t.Context(), adGapPoolOrg, adGapPoolProvider, adGapPoolURL, ""), "credential id is required")
	require.ErrorIs(t, pool.ResetOrgCredential(t.Context(), "org-b", adGapPoolProvider, adGapPoolURL, adGapPoolID), adminstore.ErrNotFound)
	require.Empty(t, store.quarantineLog())
	require.Empty(t, versions.versions)
}

func adGapPoolVersionWriteFailure(t *testing.T, text string) {
	t.Helper()
	fake := &mockRedisForGateway{setFn: func(context.Context, string, any, time.Duration) *redis.StatusCmd {
		return redis.NewStatusResult("", errors.New("version backend unavailable"))
	}}
	store, pool, _ := adGapPoolFixture(text, NewOrgCredsVersionStore(fake, nil))
	var logs strings.Builder
	pool.log = adGapDebugLogger(&logs)
	use := adGapPoolPin(t, pool, text)
	pool.recordOutcome(t.Context(), adGapPoolOrg, adGapPoolProvider, use, http.StatusTooManyRequests)
	_, ok, err := pool.pick(t.Context(), adGapPoolOrg, adGapPoolProvider, adGapPoolURL)
	require.ErrorIs(t, err, errOrgCredsAllQuarantined)
	require.False(t, ok, "failed cross-instance invalidation must not prevent local quarantine")
	require.NoError(t, pool.ResetOrgCredential(t.Context(), adGapPoolOrg, adGapPoolProvider, adGapPoolURL, adGapPoolID))
	adGapPoolPin(t, pool, text)
	require.Len(t, store.quarantineLog(), 2)
	require.Contains(t, logs.String(), "version bump after quarantine failed")
	require.Contains(t, logs.String(), "version bump after reset failed")
}

func adGapPoolEvicts(t *testing.T, text string) {
	t.Helper()
	_, pool, clock := adGapPoolFixture(text, nil)
	for i := range orgCredsPoolMaxOrgs - 1 {
		pool.states[fmt.Sprintf("org-%d\x00%s\x00%s", i, adGapPoolProvider, adGapPoolURL)] = &orgCredsPoolState{loadedAt: *clock}
	}
	expired := "expired\x00" + adGapPoolProvider + "\x00" + adGapPoolURL
	oldest := "oldest\x00" + adGapPoolProvider + "\x00" + adGapPoolURL
	pool.states[expired] = &orgCredsPoolState{loadedAt: clock.Add(-pool.ttl)}
	pool.states[oldest] = &orgCredsPoolState{loadedAt: clock.Add(-time.Second)}
	adGapPoolPin(t, pool, text)
	require.Len(t, pool.states, orgCredsPoolMaxOrgs)
	require.NotContains(t, pool.states, expired)
	require.NotContains(t, pool.states, oldest)
	require.Contains(t, pool.states, adGapPoolKey)
}
