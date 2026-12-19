package policystore

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/testdb"
)

type guardRevisionRow struct {
	active, previous         string
	activeHash, previousHash string
	revision                 int64
}

func requireGuardRevisionRow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, want guardRevisionRow) {
	t.Helper()
	var got guardRevisionRow
	err := pool.QueryRow(ctx, `SELECT active_version, previous_version, active_manifest_sha256, previous_manifest_sha256, revision FROM guard_pack_state WHERE id = 1`).Scan(
		&got.active, &got.previous, &got.activeHash, &got.previousHash, &got.revision,
	)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestGuardPolicyCASRevision(t *testing.T) {
	pool := testdb.Postgres(t)
	ctx := testCtx()
	resetGuardPackState(t, ctx, pool)
	t.Cleanup(func() { resetGuardPackState(t, context.Background(), pool) })
	cas := NewGuardPolicyCAS(pool)
	alphaHash := strings.Repeat("a", 64)
	betaHash := strings.Repeat("b", 64)
	core := guardhooks.PackRevision{Version: "core"}
	alpha := guardhooks.PackRevision{Version: "alpha@1", ManifestSHA256: alphaHash}
	beta := guardhooks.PackRevision{Version: "beta@1", ManifestSHA256: betaHash}

	require.NoError(t, cas.CompareAndSwapRevision(ctx, core, alpha))
	requireGuardRevisionRow(t, ctx, pool, guardRevisionRow{"alpha@1", "core", alphaHash, "", 1})
	alphaFirst := alpha
	alphaFirst.Revision = 1
	require.NoError(t, cas.CompareAndSwapRevision(ctx, alphaFirst, beta))
	requireGuardRevisionRow(t, ctx, pool, guardRevisionRow{"beta@1", "alpha@1", betaHash, alphaHash, 2})
	betaCurrent := beta
	betaCurrent.Revision = 2
	require.NoError(t, cas.CompareAndSwapRevision(ctx, betaCurrent, alpha))
	want := guardRevisionRow{"alpha@1", "beta@1", alphaHash, betaHash, 3}
	requireGuardRevisionRow(t, ctx, pool, want)

	err := cas.CompareAndSwapRevision(ctx, alphaFirst, beta)
	require.ErrorIs(t, err, ErrGuardPackConflict, "stale revision")
	requireGuardRevisionRow(t, ctx, pool, want)
	wrongHash := alpha
	wrongHash.Revision = 3
	wrongHash.ManifestSHA256 = betaHash
	err = cas.CompareAndSwapRevision(ctx, wrongHash, beta)
	require.ErrorIs(t, err, ErrGuardPackConflict, "wrong hash")
	requireGuardRevisionRow(t, ctx, pool, want)
	err = cas.CompareAndSwap(ctx, "alpha@1", "beta@1")
	require.ErrorIs(t, err, ErrGuardPackConflict, "legacy CAS")
	requireGuardRevisionRow(t, ctx, pool, want)

	current := alpha
	current.Revision = 3
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	state, err := cas.ActiveGuardPackState(canceled)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, GuardPackState{}, state)
	require.ErrorIs(t, cas.CompareAndSwapRevision(canceled, current, core), context.Canceled)
	requireGuardRevisionRow(t, ctx, pool, want)

	for _, hash := range []string{"", "abc", strings.Repeat("A", 64), strings.Repeat("g", 64)} {
		invalid := beta
		invalid.ManifestSHA256 = hash
		require.Error(t, cas.CompareAndSwapRevision(ctx, current, invalid), "invalid hash %q", hash)
		requireGuardRevisionRow(t, ctx, pool, want)
	}
}
