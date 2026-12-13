package cli

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/lineage"
	"github.com/stretchr/testify/require"
)

func fuzzMxGapDrain(f *fuzzSeedRegistrar) {
	mxGapDispatch(f, mxGapDrainSequence, mxGapDrainWiring)
}

func mxGapDrainSequence(t *testing.T, _ string) {
	t.Helper()
	gate, events := &DrainReadiness{}, &drainEvents{}
	budgets := drainBudgets{http: time.Second, admin: time.Second, lineage: 2 * time.Second, escrow: time.Second}
	lineageClose := func(d time.Duration) {
		require.Equal(t, 2*time.Second, d)
		events.add("lineage-closed")
	}
	escrow := func(ctx context.Context) {
		require.True(t, gate.Draining())
		_, bounded := ctx.Deadline()
		require.True(t, bounded)
		events.add("escrow-released")
	}
	runGatewayDrainBudgets(gate, &fakeShutdowner{name: "http", events: events}, &fakeShutdowner{name: "admin", events: events},
		lineageClose, escrow, budgets, discardLogger())
	require.Equal(t, []string{"http-started", "http-closed", "admin-started", "admin-closed", "lineage-closed", "escrow-released"}, events.snapshot())
}

type mxGapEscrowDB struct {
	*pgxpool.Pool
	args []any
	sql  string
}

func (db *mxGapEscrowDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	db.sql, db.args = sql, args
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func mxGapDrainWiring(t *testing.T, _ string) {
	t.Helper()
	logs := &g2LogHandler{}
	logger := slog.New(logs)
	pool := mxGapDBPool(t, errors.New("scripted lineage connection failure"))
	ledger := lineage.NewAsyncLedger(lineage.NewLedgerStore(pool), logger, t.Context())
	t.Cleanup(func() { ledger.Close(time.Second) })
	db := &mxGapEscrowDB{Pool: pool}
	store := budget.NewReservationStoreWithConfig(db, logger, budget.DefaultReservationConfig())
	admission := budget.NewAdmission(store, budget.ScopedRateSource{}, logger, "replica-mx", budget.ModeEnforce, nil, budget.AdmissionConfig{})
	gw := &gateway{drain: &DrainReadiness{}, lineageAsync: ledger, admission: admission}
	gw.drainServers(nil, nil, logger)
	require.False(t, gw.drain.Ready())
	require.True(t, logs.find(slog.LevelError, "final outbox relay pass failed"))
	require.True(t, logs.find(slog.LevelInfo, "gateway drain complete"))
	require.Contains(t, db.sql, "UPDATE budget_allowances SET status")
	require.Equal(t, []any{"replica-mx", budget.AllowanceDraining, budget.AllowanceActive}, db.args)
}
