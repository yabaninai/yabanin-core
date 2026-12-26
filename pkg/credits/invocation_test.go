package credits

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The invocation identity must be a canonical non-nil UUID before any
// database work: nil, URN, braced, compact and case-respelled spellings
// are all rejected — a malformed identity can never reach an idempotency
// key, and never silently downgrades onto the legacy domain.
func TestDeductMicroInvocation_CanonicalIDGate(t *testing.T) {
	store := NewStore(nil, nil)
	canonical := "0f0e0d0c-0b0a-4901-8203-040506070809"
	shapes := map[string]string{
		"nil uuid":     "00000000-0000-0000-0000-000000000000",
		"urn spelling": "urn:uuid:0f0e0d0c-0b0a-4901-8203-040506070809",
		"braced":       "{0f0e0d0c-0b0a-4901-8203-040506070809}",
		"compact":      "0f0e0d0c0b0a49018203040506070809",
		"uppercase":    "0F0E0D0C-0B0A-4901-8203-040506070809",
	}
	for name, id := range shapes {
		err := store.DeductMicroInvocation(context.Background(), "org-gate", 1000, "req-gate", id, nil)
		require.ErrorContains(t, err, "canonical", "%s must be rejected", name)
		require.NotErrorIs(t, err, ErrChargeIdentityConflict, "%s is malformed input, not an integrity conflict", name)
	}
	// Sanity: the canonical spelling passes the gate (and then fails only
	// on the nil-DB parameter check — never on the identity).
	err := store.DeductMicroInvocation(context.Background(), "org-gate", 1000, "req-gate", canonical, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "canonical")
}

// A replayed invocation charge is idempotent: the wallet moves exactly
// once, the ledger holds exactly one usage row under the invocation, and
// the books reconcile.
func TestDeductMicroInvocation_ReplayIsIdempotent(t *testing.T) {
	ctx := context.Background()
	pool := setupFixtureDB(t)
	setupTestTables(ctx, t, pool)
	defer teardownTestTables(ctx, t, pool)

	org := "inv-replay"
	seedWallet(ctx, t, pool, org, 0)
	store := NewStoreWithConfig(pool, nil, Config{GracePeriodCents: -1_000_000})

	inv := "0f0e0d0c-0b0a-4901-8203-040506070809"
	require.NoError(t, store.DeductMicroInvocation(ctx, org, 15000, "req-replay", inv, nil))
	require.NoError(t, store.DeductMicroInvocation(ctx, org, 15000, "req-replay", inv, nil), "a replayed charge is a no-op success")
	require.NoError(t, store.DeductMicroInvocation(ctx, org, 15000, "req-replay", inv, nil))

	balanceCents, remainder := walletRow(ctx, t, pool, org)
	assert.Equal(t, int64(-1), balanceCents, "three replays charged exactly $0.015 once")
	assert.Equal(t, int64(5000), remainder)
	assertLedger := `SELECT count(*) FROM credit_transactions WHERE invocation_id = $1 AND type = 'usage'`
	var rows int
	require.NoError(t, pool.QueryRow(ctx, assertLedger, inv).Scan(&rows))
	assert.Equal(t, 1, rows, "exactly one usage row under the invocation")
	requireReconciled(ctx, t, pool, org)
}

// The same invocation identity under another tenant is an integrity
// conflict — never an idempotent no-op for the second tenant, and never a
// charge against the first tenant's row.
func TestDeductMicroInvocation_WrongTenantIsIntegrityConflict(t *testing.T) {
	ctx := context.Background()
	pool := setupFixtureDB(t)
	setupTestTables(ctx, t, pool)
	defer teardownTestTables(ctx, t, pool)

	orgA, orgB := "inv-tenant-a", "inv-tenant-b"
	seedWallet(ctx, t, pool, orgA, 0)
	seedWallet(ctx, t, pool, orgB, 0)
	store := NewStoreWithConfig(pool, nil, Config{GracePeriodCents: -1_000_000})

	inv := "11111111-2222-4333-8444-555555555555"
	require.NoError(t, store.DeductMicroInvocation(ctx, orgA, 15000, "req-tenant", inv, nil))

	err := store.DeductMicroInvocation(ctx, orgB, 15000, "req-tenant", inv, nil)
	require.ErrorIs(t, err, ErrChargeIdentityConflict)

	balanceCents, _ := walletRow(ctx, t, pool, orgA)
	assert.Equal(t, int64(-1), balanceCents, "org A was charged exactly once")
	_, remainderB := walletRow(ctx, t, pool, orgB)
	assert.Equal(t, int64(0), remainderB, "org B was never charged")
	var rowOrg string
	require.NoError(t, pool.QueryRow(ctx, `SELECT org_id FROM credit_transactions WHERE invocation_id = $1 AND type = 'usage'`, inv).Scan(&rowOrg))
	assert.Equal(t, orgA, rowOrg, "the authoritative row keeps its original tenant")
}

// The same invocation identity with a different amount is an integrity
// conflict: identity and amount are one fact, not two idempotency keys.
func TestDeductMicroInvocation_ChangedAmountIsIntegrityConflict(t *testing.T) {
	ctx := context.Background()
	pool := setupFixtureDB(t)
	setupTestTables(ctx, t, pool)
	defer teardownTestTables(ctx, t, pool)

	org := "inv-amount"
	seedWallet(ctx, t, pool, org, 0)
	store := NewStoreWithConfig(pool, nil, Config{GracePeriodCents: -1_000_000})

	inv := "22222222-3333-4444-8555-666666666666"
	require.NoError(t, store.DeductMicroInvocation(ctx, org, 15000, "req-amount", inv, nil))
	require.ErrorIs(t, store.DeductMicroInvocation(ctx, org, 16000, "req-amount", inv, nil),
		ErrChargeIdentityConflict, "a re-keyed amount under the same identity conflicts")

	balanceCents, _ := walletRow(ctx, t, pool, org)
	assert.Equal(t, int64(-1), balanceCents, "the conflicting replay charged nothing")
}

// A legacy charge under a correlation an invoked row already holds is a
// genuine, independent charge on the shipped baseline. The idempotency
// lookups are domain-scoped (deductAlreadyApplied matches the legacy
// (org, request) pair only with invocation_id IS NULL) and the two partial
// arbiters (uniq_credit_transactions_usage_legacy,
// uniq_credit_transactions_invocation) never collide across domains — the
// same coexistence the batch executor pins in pkg/budget. The fixture used
// to add the interim global usage index, which made this charge fail with
// 23505; that index is not part of production, so the shipped behavior is:
// neither suppressed into a silent no-op nor misreported as a conflict —
// it settles as its own legacy-domain row.
func TestDeductMicro_LegacyAfterInvokedSettlesIndependently(t *testing.T) {
	ctx := context.Background()
	pool := setupFixtureDB(t)
	setupTestTables(ctx, t, pool)
	defer teardownTestTables(ctx, t, pool)

	org := "inv-domains"
	seedWallet(ctx, t, pool, org, 0)
	store := NewStoreWithConfig(pool, nil, Config{GracePeriodCents: -1_000_000})

	inv := "33333333-4444-4555-8666-777777777777"
	require.NoError(t, store.DeductMicroInvocation(ctx, org, 15000, "req-domains", inv, nil))
	require.NoError(t, store.DeductMicro(ctx, org, 15000, "req-domains", nil),
		"the legacy charge settles as its own charge under the shipped domain split")

	// Two independent 1.5¢ charges under one correlation: 0 → −1¢/5000µ →
	// −3¢/0µ, one row per identity domain.
	balanceCents, remainder := walletRow(ctx, t, pool, org)
	assert.Equal(t, int64(-3), balanceCents, "the legacy charge moved money on its own")
	assert.Equal(t, int64(0), remainder)
	var invokedRows, legacyRows int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM credit_transactions WHERE request_id = $1 AND type = 'usage' AND invocation_id IS NOT NULL`,
		"req-domains").Scan(&invokedRows))
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM credit_transactions WHERE request_id = $1 AND type = 'usage' AND invocation_id IS NULL`,
		"req-domains").Scan(&legacyRows))
	assert.Equal(t, 1, invokedRows, "exactly one invoked-domain row under the correlation")
	assert.Equal(t, 1, legacyRows, "exactly one legacy-domain row under the correlation")
	requireReconciled(ctx, t, pool, org)
}

// The mirrored direction: an invoked charge under a correlation a legacy
// row already holds is its own invocation-domain charge on the shipped
// baseline — not swallowed by the legacy row as a replay and not a
// collision (the interim global index that made this a 23505 is not part
// of production).
func TestDeductMicro_InvokedAfterLegacySettlesIndependently(t *testing.T) {
	ctx := context.Background()
	pool := setupFixtureDB(t)
	setupTestTables(ctx, t, pool)
	defer teardownTestTables(ctx, t, pool)

	org := "inv-domains-2"
	seedWallet(ctx, t, pool, org, 0)
	store := NewStoreWithConfig(pool, nil, Config{GracePeriodCents: -1_000_000})

	require.NoError(t, store.DeductMicro(ctx, org, 15000, "req-domains-2", nil))
	inv := "44444444-5555-4666-8777-888888888888"
	require.NoError(t, store.DeductMicroInvocation(ctx, org, 15000, "req-domains-2", inv, nil),
		"the invoked charge is its own charge under the shipped domain split")

	// Two independent 1.5¢ charges: 0 → −1¢/5000µ → −3¢/0µ, one row per
	// identity domain under the shared correlation.
	balanceCents, remainder := walletRow(ctx, t, pool, org)
	assert.Equal(t, int64(-3), balanceCents, "the invoked charge moved money on its own")
	assert.Equal(t, int64(0), remainder)
	var invokedRows, legacyRows int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM credit_transactions WHERE request_id = $1 AND type = 'usage' AND invocation_id IS NOT NULL`,
		"req-domains-2").Scan(&invokedRows))
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM credit_transactions WHERE request_id = $1 AND type = 'usage' AND invocation_id IS NULL`,
		"req-domains-2").Scan(&legacyRows))
	assert.Equal(t, 1, invokedRows, "exactly one invoked-domain row under the correlation")
	assert.Equal(t, 1, legacyRows, "exactly one legacy-domain row under the correlation")
	requireReconciled(ctx, t, pool, org)
}
