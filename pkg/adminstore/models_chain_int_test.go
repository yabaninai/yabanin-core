package adminstore

// CUI-04-02: write-side chain validation against a real Postgres — the
// registry snapshot, the effective-chain merge over stored values and the
// no-state-change refusal, end to end. DB-gated like the package's other
// integration stands (QG2-B3: Docker required; skipped only in -short mode).

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newChainIntStore opens the shared disposable stand; unique suffixed names
// keep the fixtures independent of any rows other tests left behind.
func newChainIntStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	pool := openAdminTestPool(t)
	return New(pool, slog.Default(), nil), pool
}

func TestStore_ModelChainValidation_Integration(t *testing.T) {
	store, pool := newChainIntStore(t)
	ctx := context.Background()
	suffix := fmt.Sprintf("cui0402-%d", time.Now().UnixNano())
	mk := func(name string, fallback *string, failover []string) CreateModelParams {
		return CreateModelParams{
			ModelName: name + suffix, DisplayName: name, Tier: "smart",
			FallbackModel: fallback, FailoverModels: failover,
		}
	}
	a, b := mk("chain-a", nil, nil), mk("chain-b", nil, nil)
	_, err := store.CreateModelWithParams(ctx, a)
	require.NoError(t, err)
	_, err = store.CreateModelWithParams(ctx, b)
	require.NoError(t, err)

	t.Run("create with valid chain persists", func(t *testing.T) {
		m, err := store.CreateModelWithParams(ctx, mk("chain-c", strPtr(a.ModelName), []string{b.ModelName}))
		require.NoError(t, err)
		require.NotNil(t, m)
		assert.Equal(t, a.ModelName, *m.FallbackModel)
		assert.Equal(t, []string{b.ModelName}, m.FailoverModels)
	})

	t.Run("create naming a missing model is rejected (audit §15.1)", func(t *testing.T) {
		name := "chain-d" + suffix
		_, err := store.CreateModelWithParams(ctx, mk("chain-d", strPtr("no-such-model"+suffix), nil))
		var cv *ChainValidationError
		require.ErrorAs(t, err, &cv)
		assert.Equal(t, ChainReasonInvalidTargets, cv.Reason)
		assert.Contains(t, cv.Message, "fallback_model")
		var count int
		require.NoError(t, pool.QueryRow(ctx,
			"SELECT count(*) FROM models_registry WHERE model_name = $1", name).Scan(&count))
		assert.Zero(t, count, "a rejected create must leave no row behind")
	})

	t.Run("create with self-referencing fallback is rejected (audit §15.4)", func(t *testing.T) {
		self := mk("chain-e", nil, nil)
		self.FallbackModel = strPtr(self.ModelName)
		_, err := store.CreateModelWithParams(ctx, self)
		var cv *ChainValidationError
		require.ErrorAs(t, err, &cv)
		assert.Equal(t, ChainReasonCycle, cv.Reason)
	})

	t.Run("update writing an unknown failover is rejected without a write", func(t *testing.T) {
		err := store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName:      a.ModelName,
			FailoverModels: []string{"no-such-model" + suffix},
		})
		var cv *ChainValidationError
		require.ErrorAs(t, err, &cv)
		assert.Equal(t, ChainReasonInvalidTargets, cv.Reason)
		assert.Contains(t, cv.Message, "failover_models")
	})

	t.Run("written fallback duplicating a retained failover is a cycle", func(t *testing.T) {
		require.NoError(t, store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName:      a.ModelName,
			FailoverModels: []string{b.ModelName},
		}))
		err := store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName:     a.ModelName,
			FallbackModel: strPtr(b.ModelName),
		})
		var cv *ChainValidationError
		require.ErrorAs(t, err, &cv)
		assert.Equal(t, ChainReasonCycle, cv.Reason)
	})

	t.Run("unrelated update keeps a legacy dangling chain valid", func(t *testing.T) {
		// Seed the legacy row with raw SQL — the gate now refuses to create
		// it, which is exactly the pre-gate data shape the tolerance covers.
		name := "chain-legacy" + suffix
		_, err := pool.Exec(ctx,
			`INSERT INTO models_registry (model_name, display_name, tier, fallback_model, failover_models)
			 VALUES ($1, $2, 'smart', $3, $4)`,
			name, "Legacy", "gone-model"+suffix, []string{"gone-too" + suffix})
		require.NoError(t, err)
		err = store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName:   name,
			DisplayName: strPtr("Legacy Renamed"),
		})
		require.NoError(t, err, "an unrelated field update must keep a legacy chain untouched")
		var fallback *string
		require.NoError(t, pool.QueryRow(ctx,
			"SELECT fallback_model FROM models_registry WHERE model_name = $1", name).Scan(&fallback))
		require.NotNil(t, fallback)
		assert.Equal(t, "gone-model"+suffix, *fallback, "retained legacy target must not be rewritten")
	})
}
