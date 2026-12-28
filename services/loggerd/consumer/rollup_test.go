package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/reireirei/yabanin/pkg/labels"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRollupDayChunks(t *testing.T) {
	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(36 * time.Hour)
	chunks := rollupDayChunks(from, to)
	require.Len(t, chunks, 2)
	require.Equal(t, from, chunks[0][0])
	require.Equal(t, from.Add(24*time.Hour), chunks[0][1])
	require.Equal(t, to, chunks[1][1])
}

func TestParseRollupBackfill(t *testing.T) {
	from, to, err := parseRollupBackfill("2026-09-01T00:00:00Z,2026-09-03T00:00:00Z")
	require.NoError(t, err)
	require.True(t, from.Before(to))
	_, _, err = parseRollupBackfill("nope")
	require.Error(t, err)
	_, _, err = parseRollupBackfill("2026-09-03T00:00:00Z,2026-09-01T00:00:00Z")
	require.Error(t, err)
}

type rollupFakeRow struct {
	val bool
	str string
	err error
}

func (r rollupFakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) == 1 {
		switch p := dest[0].(type) {
		case *bool:
			*p = r.val
		case *string:
			*p = r.str
		}
	}
	return nil
}

// rollupFakeTx models the transaction statements the refresher issues: the
// advisory lock probe answers with lock, the region GUC read answers with
// what set_config recorded (empty = the GUC was never set).
type rollupFakeTx struct {
	lock      bool
	region    string
	execErr   error
	committed bool
	queryErr  error
	execs     []execRecord
}

func (f *rollupFakeTx) Exec(_ context.Context, query string, args ...any) (pgconn.CommandTag, error) {
	if f.execErr != nil {
		return pgconn.CommandTag{}, f.execErr
	}
	if strings.Contains(query, "set_config") && len(args) == 1 {
		if region, ok := args[0].(string); ok {
			f.region = region
		}
	}
	f.execs = append(f.execs, execRecord{query: query, args: args})
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (f *rollupFakeTx) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	if f.queryErr != nil {
		return rollupFakeRow{err: f.queryErr}
	}
	if strings.Contains(query, "current_setting") {
		return rollupFakeRow{str: f.region}
	}
	return rollupFakeRow{val: f.lock}
}

func (f *rollupFakeTx) Commit(context.Context) error   { f.committed = true; return nil }
func (f *rollupFakeTx) Rollback(context.Context) error { return nil }

type rollupFakeDB struct {
	tx  *rollupFakeTx
	err error
}

func (f rollupFakeDB) Begin(context.Context) (rollupTx, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.tx, nil
}

func TestRefreshWindow_Paths(t *testing.T) {
	ctx := context.Background()
	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)

	t.Run("skipped when lock is held", func(t *testing.T) {
		tx := &rollupFakeTx{lock: false}
		skipped, err := (&RollupRefresher{DB: rollupFakeDB{tx: tx}, Log: slog.Default()}).RefreshWindow(ctx, from, to)
		require.NoError(t, err)
		require.True(t, skipped)
		require.False(t, tx.committed)
	})
	t.Run("commits the label rollup with policy keys", func(t *testing.T) {
		tx := &rollupFakeTx{lock: true}
		skipped, err := (&RollupRefresher{DB: rollupFakeDB{tx: tx}, Region: "sg", Log: slog.Default()}).RefreshWindow(ctx, from, to)
		require.NoError(t, err)
		require.False(t, skipped)
		require.True(t, tx.committed)

		var labelStmts []execRecord
		for _, e := range tx.execs {
			if strings.Contains(e.query, "FROM label_policies") {
				labelStmts = append(labelStmts, e)
			}
		}
		require.Len(t, labelStmts, 1, "the label rollup reads each org's configured keys")
		require.Len(t, labelStmts[0].args, 3, "window bounds plus the default-key fallback bind")
		want, err := json.Marshal(labels.DefaultPolicy().RollupKeys)
		require.NoError(t, err)
		assert.Equal(t, want, labelStmts[0].args[2], "$3 carries the default keys for orgs without a policy row")
	})
	t.Run("begin and exec errors", func(t *testing.T) {
		_, err := (&RollupRefresher{DB: rollupFakeDB{err: errors.New("down")}}).RefreshWindow(ctx, from, to)
		require.Error(t, err)
		tx := &rollupFakeTx{lock: true, region: "sg", execErr: errors.New("write")}
		_, err = (&RollupRefresher{DB: rollupFakeDB{tx: tx}, Region: "sg"}).RefreshWindow(ctx, from, to)
		require.Error(t, err)
		tx = &rollupFakeTx{queryErr: errors.New("lock")}
		_, err = (&RollupRefresher{DB: rollupFakeDB{tx: tx}}).RefreshWindow(ctx, from, to)
		require.Error(t, err)
	})
	t.Run("regionless refresh fails closed", func(t *testing.T) {
		// Neither the pool hook nor Region resolves app.region: the refresh
		// must error instead of silently matching no rows.
		tx := &rollupFakeTx{lock: true}
		_, err := (&RollupRefresher{DB: rollupFakeDB{tx: tx}}).RefreshWindow(ctx, from, to)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "app.region")
		require.False(t, tx.committed, "nothing is written without a region")
		require.Empty(t, tx.execs, "no rollup statement runs without a region")
	})
	t.Run("no database", func(t *testing.T) {
		_, err := (&RollupRefresher{}).RefreshWindow(ctx, from, to)
		require.Error(t, err)
	})
}

func TestBackfillAndSchedule(t *testing.T) {
	ctx := context.Background()
	tx := &rollupFakeTx{lock: true}
	ref := &RollupRefresher{DB: rollupFakeDB{tx: tx}, Now: func() time.Time {
		return time.Date(2026, 9, 2, 3, 17, 0, 0, time.UTC)
	}, Log: slog.Default(), Region: "sg"}
	require.NoError(t, ref.Backfill(ctx, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)))

	t.Setenv("YABANIN_ROLLUPS", "0")
	RunRollupSchedule(ctx, ref, nil)

	t.Setenv("YABANIN_ROLLUPS", "1")
	t.Setenv("YABANIN_ROLLUP_BACKFILL", "bad")
	done, cancel := context.WithCancel(ctx)
	cancel()
	RunRollupSchedule(done, ref, func() bool { return false })

	t.Setenv("YABANIN_ROLLUP_BACKFILL", "2026-09-01T00:00:00Z,2026-09-02T00:00:00Z")
	oldRecent, oldClock := rollupRecentEvery, rollupClockEvery
	rollupRecentEvery = time.Hour
	rollupClockEvery = 5 * time.Millisecond
	t.Cleanup(func() {
		rollupRecentEvery = oldRecent
		rollupClockEvery = oldClock
	})
	night, cancelNight := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancelNight()
	RunRollupSchedule(night, ref, func() bool { return true })
}
