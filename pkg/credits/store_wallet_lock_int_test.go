//go:build integration

// Real-PostgreSQL pins for the per-job deduct path's wallet serialization
// (store.go): applyMicroCharge reads the wallet FOR UPDATE and then writes
// an ABSOLUTE balance, while TopUp is an autocommit atomic increment that
// takes no lock of its own. Both orders of that pairing are pinned here:
// a top-up held under the deduct's read, and a top-up waiting on the
// deduct's held row lock. Observation is PID-paired via pg_stat_activity +
// pg_blocking_pids (bounded deadlines, never cluster-wide, never a sleep
// as proof). Values are hand-computed against applyMicroCharge's carry
// math: a 15000 µUSD charge takes 1 whole cent immediately and carries a
// 5000 µUSD residue (1.5¢), so 100¢ − 1.5¢ = 99¢/5000µ and 150¢ − 1.5¢ =
// 149¢/5000µ.
package credits

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/money"
	"github.com/stretchr/testify/require"
)

// dec26TopUpStatement is verbatim from (*Store).TopUp. The public method
// autocommits its single statement, so it cannot be held uncommitted from
// a test; the holder below re-runs the product's own statement inside a
// transaction the test controls instead of a lookalike.
const dec26TopUpStatement = `
	WITH updated AS (
		INSERT INTO org_credits (org_id, balance_cents, updated_at)
		VALUES ($1,
			COALESCE((SELECT balance_cents FROM org_credits WHERE org_id = $1), 0) + $2,
			now()
		)
		ON CONFLICT (org_id) DO UPDATE SET
			balance_cents = org_credits.balance_cents + $2,
			updated_at = now()
		RETURNING balance_cents, updated_at
	)
	INSERT INTO credit_transactions (org_id, amount_cents, balance_after, type, invoice_ref, created_at, amount_micro_usd)
	SELECT $1, $2, balance_cents, 'topup', $3, now(), $4 FROM updated;
	`

// dec26WaitBlockedBackend returns the PID of the backend CURRENTLY blocked
// (state active, wait_event_type Lock) by the blocker's backend while
// executing a statement matching the ILIKE shape. The pairing is
// PID-scoped, not cluster-wide: a candidate only counts when
// pg_blocking_pids lists the given blocker, so sibling writers on the
// shared stand can never be mistaken for the parked statement. Bounded by
// the deadline; the pacing sleep only spaces retries, it is never the
// proof.
func dec26WaitBlockedBackend(ctx context.Context, tb testing.TB, pool *pgxpool.Pool, blockerPID int32, queryShape, what string) int32 {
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
			  AND query ILIKE $2
			  AND $1::int = ANY(pg_blocking_pids(pid))
			LIMIT 1`, blockerPID, queryShape).Scan(&pid)
		if err == nil {
			var ungranted int
			require.NoError(tb, pool.QueryRow(ctx,
				`SELECT count(*) FROM pg_locks WHERE pid = $1 AND NOT granted`, pid).Scan(&ungranted))
			require.Positive(tb, ungranted, "%s must wait on at least one ungranted lock", what)
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			tb.Fatalf("observe %s: %v", what, err)
		}
		if time.Now().After(deadline) {
			tb.Fatalf("no backend ever blocked on pid %d within 5s — %s never serialized (shape %s)",
				blockerPID, what, queryShape)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestDeductMicro_WalletRowLockPreservesConcurrentTopUp is order (a): the
// TopUp-shaped writer is first. The holder re-runs the product's own
// TopUp statement (an atomic increment — no FOR UPDATE, no advisory lock)
// and holds it uncommitted on the wallet row; the real deduct must block
// at its wallet SELECT ... FOR UPDATE, and may only proceed from the
// committed post-increment state.
//
// Hand-computed: wallet 100¢; holder +50¢ uncommitted; deduct blocks; the
// holder commits (150¢); the deduct charges 1.5¢ → 149¢/5000µ, and its
// usage row's balance_after is 149 — a post-top-up read. A mutant whose
// wallet read dropped FOR UPDATE reads the stale 100¢ instead, computes
// balance_after 99 and ends the wallet at 99 — the top-up is lost; such a
// mutant still blocks later, on its absolute `UPDATE org_credits`, a wait
// the `%FROM org_credits%FOR UPDATE%` shape filter excludes, so the
// observation deadline kills it (the 99 ≠ 149 raw reads are the second
// net).
func TestDeductMicro_WalletRowLockPreservesConcurrentTopUp(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := setupFixtureDB(t)
	setupTestTables(ctx, t, pool)
	defer teardownTestTables(ctx, t, pool)

	org := "dec26-lock-a"
	seedWallet(ctx, t, pool, org, 100)
	store := NewStoreWithConfig(pool, nil, Config{GracePeriodCents: -1_000_000})

	holder, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer holder.Release()
	holderPID := int32(holder.Conn().PgConn().PID())
	holderTx, err := holder.Begin(ctx)
	require.NoError(t, err)
	committed := false
	defer func() {
		if !committed {
			_ = holderTx.Rollback(context.Background())
		}
	}()
	micro50, err := money.FromCents(50)
	require.NoError(t, err)
	_, err = holderTx.Exec(ctx, dec26TopUpStatement, org, int64(50), "dec26-lock-a-invoice", int64(micro50))
	require.NoError(t, err, "the holder holds the wallet row lock with an uncommitted atomic increment")

	deductCtx, deductCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer deductCancel()
	deductDone := make(chan error, 1)
	go func() {
		deductDone <- store.DeductMicro(deductCtx, org, 15000, "dec26-lock-a-req", nil)
	}()

	dec26WaitBlockedBackend(ctx, t, pool, holderPID, `%FROM org_credits%FOR UPDATE%`,
		"the deduct's wallet FOR UPDATE read behind the top-up")
	require.NoError(t, holderTx.Commit(ctx), "the holder commits the +50¢ increment")
	committed = true

	select {
	case err := <-deductDone:
		require.NoError(t, err, "the deduct settles against the post-commit wallet")
	case <-time.After(15 * time.Second):
		t.Fatal("the deduct did not finish within 15s of the holder commit")
	}

	// Independent oracles: raw reads of wallet and ledger. The top-up is
	// preserved AND the charge applied: 150¢ − 1.5¢ = 149¢/5000µ.
	balanceCents, remainder := walletRow(ctx, t, pool, org)
	require.Equal(t, int64(149), balanceCents, "the atomic top-up survived the absolute deduct write")
	require.Equal(t, int64(5000), remainder)
	var usageCents, usageMicro, usageBalanceAfter int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT amount_cents, amount_micro_usd, balance_after FROM credit_transactions
		WHERE org_id = $1 AND type = 'usage' AND request_id = 'dec26-lock-a-req'`, org).
		Scan(&usageCents, &usageMicro, &usageBalanceAfter))
	require.Equal(t, int64(-1), usageCents)
	require.Equal(t, int64(-15000), usageMicro)
	require.Equal(t, int64(149), usageBalanceAfter,
		"the deduct charged the post-top-up balance, not a stale pre-commit read")
	var topupBalanceAfter int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT balance_after FROM credit_transactions
		WHERE org_id = $1 AND type = 'topup' AND invoice_ref = 'dec26-lock-a-invoice'`, org).
		Scan(&topupBalanceAfter))
	require.Equal(t, int64(150), topupBalanceAfter)
	requireReconciledSeeded(ctx, t, pool, org, 100)
}

// TestDeductMicro_TopUpWaitsOnDeductRowLock is order (b): the deduct is
// first. There is no product seam to park a real deduct mid-transaction
// (Store.db is a concrete *pgxpool.Pool and deductOnceMicro controls its
// own transaction), so the park point is built from the shipped schema
// alone: an uncommitted legacy-domain row under the charge's own request
// id blocks the deduct's ledger INSERT on the shipped
// uniq_credit_transactions_usage_legacy arbiter — after the wallet read,
// with the deduct's wallet row lock held. A real TopUp issued then must
// wait on the deduct's row lock and may only land on top of the charged
// balance.
//
// Hand-computed: wallet 100¢; the deduct charges 1.5¢ → 99¢/5000µ and its
// usage row's balance_after is 99 (it charged BEFORE the top-up); the
// real TopUp then lands 99 + 50 = 149¢/5000µ. A mutant whose wallet read
// dropped FOR UPDATE is not caught by this order alone — its absolute
// `UPDATE org_credits` holds the same row lock — which is exactly why
// order (a) exists.
func TestDeductMicro_TopUpWaitsOnDeductRowLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool := setupFixtureDB(t)
	setupTestTables(ctx, t, pool)
	defer teardownTestTables(ctx, t, pool)

	org := "dec26-lock-b"
	reqID := "dec26-lock-b-req"
	seedWallet(ctx, t, pool, org, 100)
	store := NewStoreWithConfig(pool, nil, Config{GracePeriodCents: -1_000_000})

	parker, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer parker.Release()
	parkerPID := int32(parker.Conn().PgConn().PID())
	parkerTx, err := parker.Begin(ctx)
	require.NoError(t, err)
	rolledBack := false
	defer func() {
		if !rolledBack {
			_ = parkerTx.Rollback(context.Background())
		}
	}()
	_, err = parkerTx.Exec(ctx, `
		INSERT INTO credit_transactions (org_id, amount_cents, balance_after, type, request_id, metadata, amount_micro_usd, invocation_id)
		VALUES ($1, -1, 99, 'usage', $2, '{}'::jsonb, -15000, NULL)`, org, reqID)
	require.NoError(t, err, "the parker holds an in-flight conflicting row under the charge's request id")

	deductCtx, deductCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer deductCancel()
	deductDone := make(chan error, 1)
	go func() {
		deductDone <- store.DeductMicro(deductCtx, org, 15000, reqID, nil)
	}()
	deductPID := dec26WaitBlockedBackend(ctx, t, pool, parkerPID, `%INSERT INTO credit_transactions%`,
		"the deduct's ledger insert behind the in-flight conflicting row")

	topupCtx, topupCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer topupCancel()
	topupDone := make(chan error, 1)
	go func() {
		topupDone <- store.TopUp(topupCtx, org, 50, "dec26-lock-b-invoice")
	}()
	dec26WaitBlockedBackend(ctx, t, pool, deductPID,
		`%ON CONFLICT (org_id)%balance_cents = org_credits.balance_cents%`,
		"the real TopUp behind the deduct's wallet row lock")

	require.NoError(t, parkerTx.Rollback(ctx), "the parker rolls back, releasing the parked deduct")
	rolledBack = true
	select {
	case err := <-deductDone:
		require.NoError(t, err, "a rolled-back conflicting writer must not poison the charge")
	case <-time.After(15 * time.Second):
		t.Fatal("the deduct did not finish within 15s of the parker rollback")
	}
	select {
	case err := <-topupDone:
		require.NoError(t, err, "the top-up lands on top of the charged balance")
	case <-time.After(15 * time.Second):
		t.Fatal("the top-up did not finish within 15s of the deduct commit")
	}

	// Independent oracles: raw reads of wallet and ledger. The deduct
	// committed first (usage balance_after 99), the top-up landed on top
	// (99 + 50 = 149).
	balanceCents, remainder := walletRow(ctx, t, pool, org)
	require.Equal(t, int64(149), balanceCents, "the top-up is preserved on top of the charged balance")
	require.Equal(t, int64(5000), remainder)
	var usageBalanceAfter int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT balance_after FROM credit_transactions
		WHERE org_id = $1 AND type = 'usage' AND request_id = $2`, org, reqID).Scan(&usageBalanceAfter))
	require.Equal(t, int64(99), usageBalanceAfter, "the deduct charged the pre-top-up balance")
	var topupBalanceAfter int64
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT balance_after FROM credit_transactions
		WHERE org_id = $1 AND type = 'topup' AND invoice_ref = 'dec26-lock-b-invoice'`, org).
		Scan(&topupBalanceAfter))
	require.Equal(t, int64(149), topupBalanceAfter)
	requireReconciledSeeded(ctx, t, pool, org, 100)
}
