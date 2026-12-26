//go:build integration

// Real-PostgreSQL pins for the §5.5 batch executor's wallet serialization
// and grace-floor resolution (settlement_batch.go): the wallet row lock
// that makes the batch's absolute wallet UPDATE safe against concurrent
// atomic increments, and the override-beats-global precedence of
// grace_floor_cents. Values below are hand-computed against
// carryWalletCharge (ded_cents + (remainder + ded_rem)/10000; applied iff
// new_balance > floor, or == floor with a zero remainder).
package budget

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/money"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

// dec26LockOrgTag keeps this task's org ids and request ids disjoint from
// every sibling suite on the shared per-binary stand.
const dec26LockOrgTag uint32 = 0xdec26a01

// observeBlockedWalletBackend returns the PID of the backend that is
// CURRENTLY blocked by the holder's uncommitted wallet row lock while
// executing the batch's wallet SELECT ... FOR UPDATE shape. The scoping is
// PID-paired, not cluster-wide: the candidate must match the wallet-select
// statement shape AND be blocked by exactly the holder's backend
// (pg_blocking_pids), so sibling suites' parallel writers on this stand can
// never be mistaken for the batch. Bounded by deadline; never a blind sleep.
func observeBlockedWalletBackend(ctx context.Context, tb testing.TB, pool *pgxpool.Pool, holderPID int32) int32 {
	tb.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var pid int32
		err := pool.QueryRow(ctx, `
			SELECT pid FROM pg_stat_activity
			WHERE datname = current_database()
			  AND state = 'active'
			  AND wait_event_type = 'Lock'
			  AND pid <> pg_backend_pid()
			  AND query ILIKE '%FROM org_credits%FOR UPDATE%'
			  AND $1::int = ANY(pg_blocking_pids(pid))
			LIMIT 1`, holderPID).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			tb.Fatalf("observe blocked batch backend: %v", err)
		}
		if time.Now().After(deadline) {
			tb.Fatalf("no backend ever blocked on the holder's wallet row lock within 5s (holder pid %d) — the wallet read is not serialized", holderPID)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestSettleOrgBatch_WalletRowLockSerializesConcurrentTopUp pins the
// wallet read's FOR UPDATE against the exact concurrency it exists for:
// a TopUp-shaped ATOMIC increment (balance_cents = balance_cents + n) is
// left uncommitted holding the row lock while the batch runs. The batch
// must block on that row, read the committed post-increment state, and
// write its absolute UPDATE on top of it.
//
// Hand-computed: wallet 100¢; holder increments +50¢ uncommitted; the
// batch charges 40¢ (400_000 µUSD, remainder-clean). With the lock the
// batch reads 150¢ after the holder commits → wallet 110¢, ledger
// balance_after 110¢, amount_cents −40. A mutant reading without FOR
// UPDATE sees the stale 100¢ before the commit, records balance_after 60
// and lands the absolute update at 60 — the +50¢ increment is lost. Such
// a mutant does still block later — on its absolute `UPDATE org_credits`,
// a wait the `%FROM org_credits%FOR UPDATE%` shape filter excludes — so
// the PID-paired observation deadline is what kills it (the 60 ≠ 110 raw
// reads are the second net).
func TestSettleOrgBatch_WalletRowLockSerializesConcurrentTopUp(t *testing.T) {
	pool := testdb.PostgresPool(t, func(c *pgxpool.Config) { c.MaxConns = 8 })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	org := testUUID(dec26LockOrgTag, 5)
	seedBatchWallet(ctx, t, pool, org, 100, 0)
	amount := money.MicroUSD(400_000) // exactly 40¢
	payload := []byte(`{"model":"m"}`)
	jobID := seedBatchInvocationJob(ctx, t, pool, org, "dec26-lock-req-1", "", SettleKindResale, amount, payload)

	// The holder mirrors TopUp's committed shape: an atomic increment on
	// the wallet row (no advisory lock, no FOR UPDATE — exactly the
	// writer the batch must serialize against), left uncommitted.
	holder, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer holder.Release()
	holderPID := int32(holder.Conn().PgConn().PID())
	holderTx, err := holder.Begin(ctx)
	require.NoError(t, err)
	holderDone := false
	defer func() {
		if !holderDone {
			_ = holderTx.Rollback(context.Background())
		}
	}()
	_, err = holderTx.Exec(ctx,
		`UPDATE org_credits SET balance_cents = balance_cents + 50, updated_at = now() WHERE org_id = $1`, org)
	require.NoError(t, err, "the holder holds the wallet row lock with an uncommitted atomic increment")

	// Drive the batch concurrently: it may only proceed once the holder
	// commits, and then from the post-increment state.
	batchCtx, batchCancel := context.WithCancel(context.Background())
	defer batchCancel()
	type batchResult struct {
		disp map[int64]BatchDisposition
		err  error
	}
	done := make(chan batchResult, 1)
	go func() {
		disp, err := SettleOrgBatch(batchCtx, pool, org, 0, []SettleEntry{{
			JobID: jobID, Kind: SettleKindResale, RequestID: "dec26-lock-req-1", Amount: amount,
			Payload: payload,
		}}, BatchSpenders{})
		done <- batchResult{disp: disp, err: err}
	}()

	batchPID := observeBlockedWalletBackend(ctx, t, pool, holderPID)
	// PID-scoped confirmation: the holder is exactly the batch backend's
	// blocker, and the batch backend waits on at least one ungranted lock.
	var holderBlocks bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT $2::int = ANY(pg_blocking_pids($1::int))`, batchPID, holderPID).Scan(&holderBlocks))
	require.True(t, holderBlocks, "the holder's uncommitted increment is the batch backend's blocker")
	var ungranted int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_locks WHERE pid = $1 AND NOT granted`, batchPID).Scan(&ungranted))
	require.Positive(t, ungranted, "the batch backend waits on at least one ungranted lock")

	require.NoError(t, holderTx.Commit(ctx), "the holder commits the +50¢ increment")
	holderDone = true

	select {
	case r := <-done:
		require.NoError(t, r.err)
		got := r.disp[jobID]
		require.True(t, got.Settled, "the charge settles against the post-commit wallet")
		require.True(t, got.Applied, "the charge moves money")
	case <-time.After(10 * time.Second):
		t.Fatal("the batch did not finish within 10s of the holder commit")
	}

	// Independent oracle: raw reads of the wallet, the ledger row and the
	// job's terminal state. 150¢ − 40¢ = 110¢; one 40¢ ledger row.
	bal, rem := settlementWalletState(ctx, t, pool, org)
	require.EqualValues(t, 110, bal, "the batch preserved the concurrent atomic increment")
	require.EqualValues(t, 0, rem)
	rows, microSum := walletLedger(ctx, t, pool, org)
	require.EqualValues(t, 1, rows)
	require.EqualValues(t, -400_000, microSum)
	var balanceAfter int64
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT balance_after FROM credit_transactions WHERE org_id = $1 AND type = 'usage'`, org).Scan(&balanceAfter))
	require.EqualValues(t, 110, balanceAfter, "the ledger recorded the post-increment balance, not a stale pre-commit read")
	var status string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM settlement_jobs WHERE id = $1`, jobID).Scan(&status))
	require.Equal(t, "settled", status)
}

// TestSettleOrgBatch_GraceFloorResolution pins the floor the batch
// enforces: the wallet's stored grace_floor_cents is the override and wins
// whenever present — including an explicit 0 — and a NULL override falls
// back to the executor's global grace floor. Wallet 100¢, one 150¢ charge
// (1_500_000 µUSD, remainder-clean): landing at −50¢ is allowed only when
// the effective floor is below −50 (refused at floor 0, allowed at −100).
func TestSettleOrgBatch_GraceFloorResolution(t *testing.T) {
	pool := testdb.Postgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	floor := func(v int64) *int64 { return &v }
	amount := money.MicroUSD(1_500_000) // exactly 150¢
	payload := []byte(`{"model":"m"}`)
	cases := []struct {
		name        string
		org         string
		reqID       string
		storedFloor *int64
		globalFloor int64
		wantApplied bool
		wantBalance int64
	}{
		{
			name: "null_override_global_zero_refuses", org: testUUID(dec26LockOrgTag, 1),
			reqID: "dec26-floor-req-null", storedFloor: nil, globalFloor: 0,
			wantApplied: false, wantBalance: 100,
		},
		{
			name: "null_override_falls_back_to_global_floor", org: testUUID(dec26LockOrgTag, 2),
			reqID: "dec26-floor-req-global", storedFloor: nil, globalFloor: -100,
			wantApplied: true, wantBalance: -50,
		},
		{
			name: "stored_override_beats_global", org: testUUID(dec26LockOrgTag, 3),
			reqID: "dec26-floor-req-override", storedFloor: floor(-100), globalFloor: 0,
			wantApplied: true, wantBalance: -50,
		},
		{
			name: "explicit_zero_override_beats_global", org: testUUID(dec26LockOrgTag, 4),
			reqID: "dec26-floor-req-zero", storedFloor: floor(0), globalFloor: -100,
			wantApplied: false, wantBalance: 100,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedBatchWallet(ctx, t, pool, tc.org, 100, 0)
			if tc.storedFloor != nil {
				_, err := pool.Exec(ctx,
					`UPDATE org_credits SET grace_floor_cents = $2 WHERE org_id = $1`, tc.org, *tc.storedFloor)
				require.NoError(t, err, "seed the stored override")
			}
			jobID := seedBatchInvocationJob(ctx, t, pool, tc.org, tc.reqID, "", SettleKindResale, amount, payload)

			disp, err := SettleOrgBatch(ctx, pool, tc.org, tc.globalFloor, []SettleEntry{{
				JobID: jobID, Kind: SettleKindResale, RequestID: tc.reqID, Amount: amount,
				Payload: payload,
			}}, BatchSpenders{})
			require.NoError(t, err)

			got := disp[jobID]
			bal, rem := settlementWalletState(ctx, t, pool, tc.org)
			require.EqualValues(t, tc.wantBalance, bal, "wallet balance after the floor decision")
			require.EqualValues(t, 0, rem)
			if tc.wantApplied {
				require.True(t, got.Settled)
				require.True(t, got.Applied, "the charge must move money")
				rows, microSum := walletLedger(ctx, t, pool, tc.org)
				require.EqualValues(t, 1, rows)
				require.EqualValues(t, -1_500_000, microSum)
				var status string
				require.NoError(t, pool.QueryRow(ctx,
					`SELECT status FROM settlement_jobs WHERE id = $1`, jobID).Scan(&status))
				require.Equal(t, "settled", status)
			} else {
				require.False(t, got.Settled)
				require.Equal(t, ReasonInsufficientCredits, got.Reason)
				rows, _ := walletLedger(ctx, t, pool, tc.org)
				require.Zero(t, rows, "a refused charge writes no ledger row")
				var status, lastErr string
				require.NoError(t, pool.QueryRow(ctx,
					`SELECT status, last_error FROM settlement_jobs WHERE id = $1`, jobID).Scan(&status, &lastErr))
				require.Equal(t, "requires_attention", status)
				require.Equal(t, ReasonInsufficientCredits, lastErr)
			}
		})
	}
}
