//go:build integration

package handlers_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/services/admin/handlers"
	"github.com/stretchr/testify/require"
)

func TestModelChainSelfTarget_AuthenticatedHTTPAndSQLState_Integration(t *testing.T) {
	pool := modelChainJobPool(t)
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	store := newR067IntStore(t, pool, nil)
	env := newR067IntRouter(t, store, handlers.OrgCredentialHandlerOptions{}, nil)
	root := r067IntRoot(t, store, run)
	fallback, failover := "distinct-fallback-"+run, "distinct-failover-"+run
	for _, name := range []string{fallback, failover} {
		_, err := store.CreateModelWithParams(t.Context(), adminstore.CreateModelParams{
			ModelName: name, DisplayName: name, Tier: "standard",
		})
		require.NoError(t, err)
	}

	for _, tc := range []struct {
		field string
		body  string
	}{
		{"fallback_model", fmt.Sprintf(`{"model_name":"chain-post-fallback-%s","display_name":"Created","tier":"standard","fallback_model":"chain-post-fallback-%s"}`, run, run)},
		{"failover_models", fmt.Sprintf(`{"model_name":"chain-post-failover-%s","display_name":"Created","tier":"standard","failover_models":["other","chain-post-failover-%s"]}`, run, run)},
	} {
		t.Run("POST rejects self "+tc.field, func(t *testing.T) {
			w := credRequest(t, env.router, http.MethodPost, "/api/models", root, tc.body)
			require.Equal(t, http.StatusBadRequest, w.Code)
			name := fmt.Sprintf("chain-post-%s-%s", map[string]string{"fallback_model": "fallback", "failover_models": "failover"}[tc.field], run)
			assertModelChainCycle(t, tc.field, name, w.Body.String())
			require.Zero(t, modelChainRowCount(t, pool, name), "rejected POST must not create a registry row")
		})
	}

	for _, tc := range []struct {
		field string
		body  string
	}{
		{"fallback_model", fmt.Sprintf(`{"display_name":"Changed","fallback_model":"chain-put-fallback-%s"}`, run)},
		{"failover_models", fmt.Sprintf(`{"display_name":"Changed","failover_models":["other","chain-put-failover-%s"]}`, run)},
	} {
		t.Run("PUT rejects self "+tc.field+" without changing SQL state", func(t *testing.T) {
			name := fmt.Sprintf("chain-put-%s-%s", map[string]string{"fallback_model": "fallback", "failover_models": "failover"}[tc.field], run)
			_, err := store.CreateModelWithParams(context.Background(), adminstore.CreateModelParams{
				ModelName: name, DisplayName: "Original", Tier: "standard",
				FallbackModel: &fallback, FailoverModels: []string{failover},
			})
			require.NoError(t, err)
			before := readModelChainState(t, pool, name)

			w := credRequest(t, env.router, http.MethodPut, "/api/models/"+name, root, tc.body)
			require.Equal(t, http.StatusBadRequest, w.Code)
			assertModelChainCycle(t, tc.field, name, w.Body.String())
			require.Equal(t, before, readModelChainState(t, pool, name), "rejected PUT must preserve the exact row")
		})
	}

	validName := "chain-valid-" + run
	w := credRequest(t, env.router, http.MethodPost, "/api/models", root,
		fmt.Sprintf(`{"model_name":%q,"display_name":"Valid","tier":"standard","fallback_model":%q,"failover_models":[%q]}`, validName, fallback, failover))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	require.Equal(t, modelChainState{displayName: "Valid", fallback: fallback, failover: []string{failover}}, readModelChainState(t, pool, validName))
}

type modelChainState struct {
	displayName string
	fallback    string
	failover    []string
}

func readModelChainState(t *testing.T, pool *pgxpool.Pool, name string) modelChainState {
	t.Helper()
	var state modelChainState
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT display_name, fallback_model, failover_models FROM models_registry WHERE model_name = $1`, name).
		Scan(&state.displayName, &state.fallback, &state.failover))
	return state
}

func modelChainRowCount(t *testing.T, pool *pgxpool.Pool, name string) int {
	t.Helper()
	var count int
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT count(*) FROM models_registry WHERE model_name = $1`, name).Scan(&count))
	return count
}

func assertModelChainCycle(t *testing.T, field, target, body string) {
	t.Helper()
	require.JSONEq(t, fmt.Sprintf(`{"error":"chain_cycle","reason":"chain_cycle","field":%q,"targets":[%q]}`, field, target), body)
}
