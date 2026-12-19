package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/reireirei/yabanin/pkg/testdb"
)

func TestGuardPackBootstrapDurablePrecedence_Integration(t *testing.T) {
	pool := testdb.Postgres(t)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), `DELETE FROM guard_pack_state WHERE id = 1`)
		require.NoError(t, err)
	})
	ctx := t.Context()
	cas := policystore.NewGuardPolicyCAS(pool)
	root := t.TempDir()
	const golden, alpha = "GOLDEN123", "ALPHA123"
	writeVersionedPack(t, root, "golden", "1", golden)
	writeVersionedPack(t, root, "alpha", "2", alpha)
	signedWiringEnv(t, root, "")
	t.Setenv("YABANIN_GUARD_PACK_STARTUP", "")
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "golden")
	w := &gatewayWiring{pool: pool, l: testLogger()}
	w.cfg.GuardMode = "deny"

	assertGuardPackBootstrapEgress(t, w, golden, alpha)
	bootstrapped, err := cas.ActiveGuardPackState(ctx)
	require.NoError(t, err)
	require.Equal(t, "golden@1", bootstrapped.ActiveVersion)
	require.Equal(t, "core", bootstrapped.PreviousVersion)
	require.NotEmpty(t, bootstrapped.Selection().ManifestSHA256)

	admin := mustHydrated(t, ctx, cas, root)
	_, err = stageAndActivate(t, admin, root, "alpha")
	require.NoError(t, err)
	activated, err := cas.ActiveGuardPackState(ctx)
	require.NoError(t, err)
	require.Equal(t, "alpha@2", activated.ActiveVersion)
	require.Equal(t, "golden@1", activated.PreviousVersion)
	require.NotEmpty(t, activated.Selection().ManifestSHA256)
	activationRow := guardPackBootstrapRow(t, pool)
	assertGuardPackBootstrapEgress(t, w, alpha, golden)
	require.Equal(t, activationRow, guardPackBootstrapRow(t, pool), "restart with golden env rewrote the activation row")

	require.NoError(t, mustHydrated(t, ctx, cas, root).Rollback(ctx))
	rolledBack, err := cas.ActiveGuardPackState(ctx)
	require.NoError(t, err)
	require.Equal(t, "golden@1", rolledBack.ActiveVersion)
	require.Equal(t, "alpha@2", rolledBack.PreviousVersion)
	require.Equal(t, bootstrapped.Selection().ManifestSHA256, rolledBack.Selection().ManifestSHA256)
	rollbackRow := guardPackBootstrapRow(t, pool)
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "alpha")
	assertGuardPackBootstrapEgress(t, w, golden, alpha)
	require.Equal(t, rollbackRow, guardPackBootstrapRow(t, pool), "restart with alpha env rewrote the rollback row")

	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "removed")
	assertGuardPackBootstrapEgress(t, w, golden, alpha)
	t.Setenv("YABANIN_GUARD_ACTIVE_PACKS", "alpha")
	require.NoError(t, os.Remove(filepath.Join(root, "golden", "manifest.json")))
	_, err = startGuardPackBootstrapGateway(t, w)
	require.Error(t, err, "cold start accepted a missing pinned golden@1 manifest")
	require.Equal(t, rollbackRow, guardPackBootstrapRow(t, pool), "refused startup rewrote the rollback row")
}

func startGuardPackBootstrapGateway(t *testing.T, w *gatewayWiring) (*gateway, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gw := &gateway{gatewayCore: gatewayCore{log: w.l}}
	err := loadGuardHooks(ctx, w, gw)
	return gw, err
}

func assertGuardPackBootstrapEgress(t *testing.T, w *gatewayWiring, denied, allowed string) {
	t.Helper()
	gw, err := startGuardPackBootstrapGateway(t, w)
	require.NoError(t, err)
	// The watcher's immediate probe must not mask a wrong startup hook.
	require.NotNil(t, gw.guardHooks)
	assertGuardPackRevisionEffects(t, gw.guardHooks, "startup hook", denied, allowed)
	_, err = gw.applyEgressGuards([]byte(denied))
	require.ErrorIs(t, err, guardhooks.ErrDenied, "expected %q to be denied", denied)
	got, err := gw.applyEgressGuards([]byte(allowed))
	require.NoError(t, err, "expected %q to pass", allowed)
	require.Equal(t, allowed, string(got))
}

func guardPackBootstrapRow(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var row string
	err := pool.QueryRow(t.Context(), `SELECT to_jsonb(s)::text FROM guard_pack_state AS s WHERE s.id = 1`).Scan(&row)
	require.NoError(t, err)
	return row
}

func TestGuardPackBootstrapMissingRootKeepsBuiltinMode_Integration(t *testing.T) {
	pool := testdb.Postgres(t)
	signedWiringEnv(t, filepath.Join(t.TempDir(), "missing"), "")
	t.Setenv("YABANIN_GUARD_PACK_STARTUP", "")
	t.Setenv("YABANIN_GUARD_PACK_MODE", "shadow")
	w := &gatewayWiring{pool: pool, l: testLogger()}
	w.cfg.GuardMode = "deny"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gw := &gateway{gatewayCore: gatewayCore{log: w.l}}
	require.NoError(t, loadGuardHooks(ctx, w, gw))
	require.NotNil(t, gw.guardWatch)
	require.Equal(t, guardhooks.ModeLog, gw.guardWatch.mode)
	const sample = "card 4242 4242 4242 4242"
	assertGuardPackRevisionEffects(t, gw.guardHooks, "initial built-ins", sample)
	require.Eventually(t, func() bool {
		return gw.guardWatch.appliedVersion() == coreDurableVersion
	}, 5*time.Second, 10*time.Millisecond)
	out, err := gw.applyEgressGuards([]byte(sample))
	require.ErrorIs(t, err, guardhooks.ErrDenied, "watcher changed built-in enforcement")
	require.Nil(t, out)
}
