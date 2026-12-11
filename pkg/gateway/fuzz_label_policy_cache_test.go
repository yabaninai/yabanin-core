package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func fuzzSeedLabelPolicyCacheRefresh(f *fuzzSeedRegistrar) {
	f.Add(uint64(1), true)
	f.Add(uint64(2), false)
	f.Fuzz(func(t *testing.T, orgNumber uint64, corruptRedis bool) {
		t.Helper()
		org := strconv.FormatUint(orgNumber, 10)
		clock := time.Unix(100, 0)
		now := func() time.Time { return clock }
		kv := &memLabelKV{now: now}
		current := `{"on_missing":"reject"}`
		loads := 0
		p := &orgLabelPolicies{
			now: now,
			kv:  kv,
			db: labelDBFunc(func(_ context.Context, gotOrg string) ([]byte, bool, error) {
				require.Equal(t, org, gotOrg)
				loads++
				return []byte(current), true, nil
			}),
		}
		ctx := t.Context()
		require.Equal(t, "reject", p.get(ctx, org).OnMissing())
		require.Equal(t, 1, loads)
		current = `{"on_missing":"warn"}`
		if corruptRedis {
			require.NoError(t, kv.Set(ctx, "yb:labelpolicy:"+org, "{", time.Minute))
		}
		clock = clock.Add(29 * time.Second)
		require.Equal(t, "reject", p.get(ctx, org).OnMissing(), "an unexpired memory entry wins")
		require.Equal(t, 1, loads)

		clock = clock.Add(time.Second)
		got := p.get(ctx, org).OnMissing()
		if corruptRedis {
			require.Equal(t, "warn", got, "malformed Redis data must fall back to the database")
			require.Equal(t, 2, loads)
		} else {
			require.Equal(t, "reject", got, "Redis still holds the previous policy")
			require.Equal(t, 1, loads)
		}
		clock = clock.Add(30 * time.Second)
		require.Equal(t, "warn", p.get(ctx, org).OnMissing(), "after expiry the updated policy is visible")
		require.Equal(t, 2, loads)
	})
}

func fuzzSeedLabelPolicyCacheFallback(f *fuzzSeedRegistrar) {
	type scenario struct {
		org   string
		db    labelDB
		warns int
	}
	fixtures := [...]scenario{
		{org: ""},
		{org: "missing-db"},
		{org: "missing-row", db: labelDBFunc(func(context.Context, string) ([]byte, bool, error) {
			return nil, false, nil
		})},
		{org: "invalid-policy", warns: 1, db: labelDBFunc(func(context.Context, string) ([]byte, bool, error) {
			return []byte(`{"on_missing":"invalid"}`), true, nil
		})},
		{org: "db-error", warns: 1, db: labelDBFunc(func(context.Context, string) ([]byte, bool, error) {
			return nil, false, errors.New("database unavailable")
		})},
	}
	for i := range fixtures {
		f.Add(i, uint8(30), true)
		f.Add(i, uint8(60), true)
	}
	f.Add(4, uint8(60), false)
	f.Fuzz(func(t *testing.T, index int, elapsed uint8, logEnabled bool) {
		t.Helper()
		fixture := fixtures[uint(index)%uint(len(fixtures))]
		clock := time.Unix(100, 0)
		var log bytes.Buffer
		p := &orgLabelPolicies{db: fixture.db, now: func() time.Time { return clock }}
		if logEnabled {
			p.log = slog.New(slog.NewTextHandler(&log, nil))
		}
		require.Same(t, defaultLabelPolicy, p.get(t.Context(), fixture.org))
		clock = clock.Add(time.Duration(elapsed) * time.Second)
		require.Same(t, defaultLabelPolicy, p.get(t.Context(), fixture.org))
		wantWarnings := 0
		if logEnabled {
			wantWarnings = fixture.warns
			if elapsed >= 60 {
				wantWarnings *= 2
			}
		}
		require.Equal(t, wantWarnings, strings.Count(log.String(), "label policy unavailable"))
	})
}
