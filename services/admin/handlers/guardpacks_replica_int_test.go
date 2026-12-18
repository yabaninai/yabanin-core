package handlers_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	cli "github.com/reireirei/yabanin/pkg/gateway"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/reireirei/yabanin/services/admin/handlers"
	"github.com/stretchr/testify/require"
)

func replicaGuardRouter(t *testing.T, pool *pgxpool.Pool, dir string) (http.Handler, *guardhooks.PackLifecycle) {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	durable, err := cli.HydrateGuardPackLifecycle(t.Context(), pool, logger, guardhooks.ModeDeny, dir, nil)
	require.NoError(t, err)
	h := handlers.New(&stubStore{}, gpSecret, "localhost", nil)
	h.SetGuardPackHandlers(handlers.NewGuardPackHandlers(dir, durable.Lifecycle, durable.Policy, nil).WithReload(
		func(ctx context.Context) (*guardhooks.PackLifecycle, error) {
			d, err := cli.HydrateGuardPackLifecycle(ctx, pool, logger, guardhooks.ModeDeny, dir, nil)
			return d.Lifecycle, err
		}))
	return h.SetupRouter(), durable.Lifecycle
}

func replicaGuardState(t *testing.T, store *policystore.GuardPolicyCAS, revision int64, active, activeHash, previous, previousHash string) {
	t.Helper()
	state, err := store.ActiveGuardPackState(t.Context())
	require.NoError(t, err)
	require.Equal(t, revision, state.Revision)
	require.Equal(t, active, state.ActiveVersion)
	require.Equal(t, activeHash, state.ActiveManifestSHA256)
	require.Equal(t, previous, state.PreviousVersion)
	require.Equal(t, previousHash, state.PreviousManifestSHA256)
}

func replicaGuardPost(t *testing.T, router http.Handler, cookie, path, body string, status int) {
	t.Helper()
	w := guardPackRequest(t, router, http.MethodPost, path, cookie, body)
	require.Equal(t, status, w.Code, "%s", w.Body.String())
}

func replicaGuardXmin(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var xmin string
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT xmin::text FROM guard_pack_state WHERE id = 1`).Scan(&xmin))
	return xmin
}

func replicaGuardManifestHash(t *testing.T, dir, id string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, id, "manifest.json")) // #nosec G304 -- test fixture path.
	require.NoError(t, err)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestGuardPacks_ReplicaRevisionConflicts(t *testing.T) {
	pool := testdb.Postgres(t)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), `DELETE FROM guard_pack_state WHERE id = 1`)
		require.NoError(t, err)
	})
	dir := t.TempDir()
	writeGuardPackFixture(t, dir, "alpha", "1", gpDetect)
	writeGuardPackFixture(t, dir, "beta", "1", "GPBETA_[A-Z]+")
	alphaHash := pinManifestHash(t, dir)
	betaHash := replicaGuardManifestHash(t, dir, "beta")
	a, _ := replicaGuardRouter(t, pool, dir)
	b, initialB := replicaGuardRouter(t, pool, dir)
	store := policystore.NewGuardPolicyCAS(pool)
	cookie := makeSessionCookie(t, "root@x.test", true, gpSecret)
	initial, err := store.ActiveGuardPackState(t.Context())
	require.NoError(t, err)
	require.Zero(t, initial.Revision)

	replicaGuardPost(t, a, cookie, gpActivatePath, `{"pack_id":"alpha","version":"1","expected_revision":0}`, http.StatusOK)
	replicaGuardState(t, store, 1, "alpha@1", alphaHash, "core", "")
	xmin := replicaGuardXmin(t, pool)
	replicaGuardPost(t, b, cookie, gpActivatePath, `{"pack_id":"beta","version":"1","expected_revision":0}`, http.StatusConflict)
	require.Empty(t, initialB.StagedVersion())
	require.Equal(t, xmin, replicaGuardXmin(t, pool), "conflict must not write")
	replicaGuardState(t, store, 1, "alpha@1", alphaHash, "core", "")

	replicaGuardPost(t, b, cookie, gpRollbackPath, `{"expected_revision":1}`, http.StatusOK)
	replicaGuardState(t, store, 2, "core", "", "alpha@1", alphaHash)
	replicaGuardPost(t, b, cookie, gpActivatePath, `{"pack_id":"alpha","version":"1","expected_revision":2}`, http.StatusOK)
	replicaGuardState(t, store, 3, "alpha@1", alphaHash, "core", "")
	xmin = replicaGuardXmin(t, pool)
	replicaGuardPost(t, a, cookie, gpRollbackPath, `{"expected_revision":1}`, http.StatusConflict)
	require.Equal(t, xmin, replicaGuardXmin(t, pool), "ABA conflict must not write")
	replicaGuardState(t, store, 3, "alpha@1", alphaHash, "core", "")
	replicaGuardPost(t, b, cookie, gpActivatePath, `{"pack_id":"beta","version":"1","expected_revision":3}`, http.StatusOK)
	replicaGuardState(t, store, 4, "beta@1", betaHash, "alpha@1", alphaHash)
	xmin = replicaGuardXmin(t, pool)
	replicaGuardPost(t, a, cookie, gpRollbackPath, `{"expected_revision":3}`, http.StatusConflict)
	require.Equal(t, xmin, replicaGuardXmin(t, pool), "stale rollback must not write")
	replicaGuardState(t, store, 4, "beta@1", betaHash, "alpha@1", alphaHash)
}
