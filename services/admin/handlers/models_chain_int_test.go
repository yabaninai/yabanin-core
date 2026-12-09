package handlers

// Write-side chain validation through the real handler stack over the real
// store on the disposable Postgres stand: every expected status and wire
// body is written out in the test as literal JSON, and every persisted
// effect is read back through the pool, not through the store under test.
// Needs the Docker stand; skipped in -short mode.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/encryption"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type modelChainRow struct {
	display  string
	fallback *string
	failover []string
	tierPool []string
}

// readModelChainRow is an independent read of exactly the columns a chain
// write touches; ok is false when the row does not exist.
func readModelChainRow(t *testing.T, pool *pgxpool.Pool, name string) (modelChainRow, bool) {
	t.Helper()
	var r modelChainRow
	err := pool.QueryRow(context.Background(),
		`SELECT display_name, fallback_model, failover_models, tier_pool FROM models_registry WHERE model_name = $1`,
		name).Scan(&r.display, &r.fallback, &r.failover, &r.tierPool)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false
	}
	require.NoError(t, err)
	return r, true
}

// postModel and putModel drive the real model handlers.
func postModel(t *testing.T, h *AdminHandlers, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/models", strings.NewReader(body))
	w := httptest.NewRecorder()
	h.CreateModel()(w, req)
	return w
}

func putModel(t *testing.T, h *AdminHandlers, name, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPut, "/api/models/"+name, strings.NewReader(body))
	w := httptest.NewRecorder()
	wrapWithParams(h.UpdateModel(), "/api/models/{name}")(w, req)
	return w
}

// requireChainRejection asserts the 400 status and the literal rejection
// body, independently of the struct that encodes it.
func requireChainRejection(t *testing.T, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	assert.Equal(t, http.StatusBadRequest, w.Code, "body: %s", w.Body.String())
	assert.JSONEq(t, want, w.Body.String())
}

func TestModelChainWrites_RealStore(t *testing.T) {
	pool := testdb.Postgres(t)
	h := New(adminstore.New(pool, slog.Default(), nil), "", "", []string{})
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	n := func(label string) string { return "chain-write-" + label + "-" + run }
	a, b, missing, ghost := n("a"), n("b"), n("missing"), n("ghost")
	const (
		bodyMissingFallback     = `{"error":"invalid_chain_targets","reason":"invalid_chain_targets","field":"fallback_model","targets":[%q]}`
		bodyMissingFailover     = `{"error":"invalid_chain_targets","reason":"invalid_chain_targets","field":"failover_models","targets":[%q]}`
		bodyEmptyFailoverMember = `{"error":"invalid_chain_targets","reason":"invalid_chain_targets","field":"failover_models","targets":[]}`
		bodyTierPoolEmptyMember = `{"error":"invalid_chain_targets","reason":"invalid_chain_targets","field":"tier_pool","targets":[]}`
		bodySelfCycle           = `{"error":"chain_cycle","reason":"chain_cycle","field":"fallback_model","targets":[%q]}`
		bodyNulFallback         = `{"error":"invalid_chain_targets","reason":"invalid_chain_targets","field":"fallback_model","targets":["nul\u0000name"]}`
		bodyNulFailover         = `{"error":"invalid_chain_targets","reason":"invalid_chain_targets","field":"failover_models","targets":["nul\u0000name"]}`
	)

	t.Run("seed targets are created through the handler", func(t *testing.T) {
		for _, name := range []string{a, b} {
			w := postModel(t, h, fmt.Sprintf(`{"model_name":%q,"display_name":%q,"tier":"smart"}`, name, name))
			require.Equal(t, http.StatusCreated, w.Code, "body: %s", w.Body.String())
			_, ok := readModelChainRow(t, pool, name)
			assert.True(t, ok, "%s must exist after its 201", name)
		}
	})

	t.Run("create with a valid chain answers 201 and persists exactly the chain", func(t *testing.T) {
		c := n("c")
		w := postModel(t, h, fmt.Sprintf(
			`{"model_name":%q,"display_name":"C","tier":"premium","fallback_model":%q,"failover_models":[%q],"tier_pool":["easy","premium"]}`,
			c, a, b))
		assert.Equal(t, http.StatusCreated, w.Code, "body: %s", w.Body.String())
		row, ok := readModelChainRow(t, pool, c)
		require.True(t, ok, "the created model must be readable by an independent query")
		require.NotNil(t, row.fallback)
		assert.Equal(t, a, *row.fallback)
		assert.Equal(t, []string{b}, row.failover)
		assert.Equal(t, []string{"easy", "premium"}, row.tierPool)
	})

	t.Run("create naming a missing model answers 400 invalid_chain_targets and leaves no row", func(t *testing.T) {
		d := n("d")
		w := postModel(t, h, fmt.Sprintf(
			`{"model_name":%q,"display_name":"D","tier":"smart","fallback_model":%q}`, d, missing))
		requireChainRejection(t, w, fmt.Sprintf(bodyMissingFallback, missing))
		_, ok := readModelChainRow(t, pool, d)
		assert.False(t, ok, "a rejected create must leave no row behind")
	})

	t.Run("create with a self-referencing fallback answers 400 chain_cycle and leaves no row", func(t *testing.T) {
		e := n("e")
		w := postModel(t, h, fmt.Sprintf(
			`{"model_name":%q,"display_name":"E","tier":"smart","fallback_model":%q}`, e, e))
		requireChainRejection(t, w, fmt.Sprintf(bodySelfCycle, e))
		_, ok := readModelChainRow(t, pool, e)
		assert.False(t, ok, "a rejected create must leave no row behind")
	})

	t.Run("create with an empty list member answers 400 and leaves no row", func(t *testing.T) {
		f := n("f")
		w := postModel(t, h, fmt.Sprintf(
			`{"model_name":%q,"display_name":"F","tier":"smart","failover_models":[%q,null]}`, f, b))
		requireChainRejection(t, w, bodyEmptyFailoverMember)
		_, ok := readModelChainRow(t, pool, f)
		assert.False(t, ok, "a rejected create must leave no row behind")
	})

	t.Run("create with a null member in a repeated field answers 400 and leaves no row", func(t *testing.T) {
		g := n("g")
		w := postModel(t, h, fmt.Sprintf(
			`{"model_name":%q,"display_name":"G","tier":"smart","tier_pool":["easy"],"tier_pool":[null]}`, g))
		requireChainRejection(t, w, bodyTierPoolEmptyMember)
		_, ok := readModelChainRow(t, pool, g)
		assert.False(t, ok, "a rejected create must leave no row behind")
	})

	// PostgreSQL text cannot hold a NUL byte: the name must be refused as a
	// client error, not as the driver's encoding error on the way to SQL.
	t.Run("create naming a target with a NUL byte answers 400 and leaves no row", func(t *testing.T) {
		k := n("k")
		w := postModel(t, h, fmt.Sprintf(
			`{"model_name":%q,"display_name":"K","tier":"smart","fallback_model":"nul\u0000name"}`, k))
		requireChainRejection(t, w, bodyNulFallback)
		_, ok := readModelChainRow(t, pool, k)
		assert.False(t, ok, "a rejected create must leave no row behind")
	})

	t.Run("rejected update leaves the stored row unchanged", func(t *testing.T) {
		before, ok := readModelChainRow(t, pool, a)
		require.True(t, ok)
		w := putModel(t, h, a, fmt.Sprintf(`{"display_name":"Renamed","failover_models":[%q]}`, ghost))
		requireChainRejection(t, w, fmt.Sprintf(bodyMissingFailover, ghost))
		after, ok := readModelChainRow(t, pool, a)
		require.True(t, ok)
		assert.Equal(t, before, after, "a rejected update must change nothing, not even the fields it also carried")
	})

	t.Run("update with a null member in a repeated field answers 400 and leaves the row unchanged", func(t *testing.T) {
		before, ok := readModelChainRow(t, pool, a)
		require.True(t, ok)
		w := putModel(t, h, a, fmt.Sprintf(`{"display_name":"Renamed","failover_models":[%q],"failover_models":[null]}`, b))
		requireChainRejection(t, w, bodyEmptyFailoverMember)
		after, ok := readModelChainRow(t, pool, a)
		require.True(t, ok)
		assert.Equal(t, before, after, "a rejected update must change nothing, not even the fields it also carried")
	})

	t.Run("update naming a NUL-byte failover answers 400 and leaves the row unchanged", func(t *testing.T) {
		before, ok := readModelChainRow(t, pool, b)
		require.True(t, ok)
		w := putModel(t, h, b, `{"failover_models":["nul\u0000name"]}`)
		requireChainRejection(t, w, bodyNulFailover)
		after, ok := readModelChainRow(t, pool, b)
		require.True(t, ok)
		assert.Equal(t, before, after, "a rejected update must leave the row unchanged")
	})

	t.Run("update of a missing model with a valid chain answers 200 and creates nothing", func(t *testing.T) {
		w := putModel(t, h, missing, fmt.Sprintf(`{"fallback_model":%q}`, a))
		assert.Equal(t, http.StatusOK, w.Code, "updating a missing model keeps its historical no-op: %s", w.Body.String())
		_, ok := readModelChainRow(t, pool, missing)
		assert.False(t, ok, "an update of a missing model must not create it")
	})

	// The credential check that refuses an unstorable key preceded every
	// update before chain validation existed; a missing model must not turn
	// it into an acknowledged 200.
	t.Run("update of a missing model with an unstorable key answers 500 and creates nothing", func(t *testing.T) {
		restore := encryption.SetPlaintextPolicyForTest(func() bool { return false })
		defer restore()
		w := putModel(t, h, missing, fmt.Sprintf(`{"upstream_api_key":"sk-plain","fallback_model":%q}`, a))
		assert.Equal(t, http.StatusInternalServerError, w.Code, "the credential refusal must not depend on the row: %s", w.Body.String())
		_, ok := readModelChainRow(t, pool, missing)
		assert.False(t, ok, "a refused update must not create the model")
	})

	t.Run("accepted update persists the chain", func(t *testing.T) {
		w := putModel(t, h, a, fmt.Sprintf(`{"failover_models":[%q]}`, b))
		assert.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
		row, ok := readModelChainRow(t, pool, a)
		require.True(t, ok)
		assert.Equal(t, []string{b}, row.failover)
	})

	t.Run("clearing the chain is stored", func(t *testing.T) {
		w := putModel(t, h, a, `{"fallback_model":"","failover_models":[]}`)
		assert.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
		row, ok := readModelChainRow(t, pool, a)
		require.True(t, ok)
		require.NotNil(t, row.fallback)
		assert.Empty(t, *row.fallback)
		assert.Empty(t, row.failover)
	})

	// failover_models is NOT NULL as an array but may hold a NULL element.
	// No product write produces the shape, so the legacy target is seeded
	// with raw SQL; a create naming it must not fail on the target's list.
	t.Run("create naming a legacy target with a NULL failover member answers 201", func(t *testing.T) {
		legacy, l := n("legacy"), n("l")
		_, err := pool.Exec(context.Background(),
			`INSERT INTO models_registry (model_name, display_name, tier, failover_models)
			 VALUES ($1, 'Legacy', 'smart', ARRAY[NULL]::text[])`, legacy)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := pool.Exec(context.Background(), `DELETE FROM models_registry WHERE model_name IN ($1, $2)`, l, legacy)
			assert.NoError(t, err)
		})
		w := postModel(t, h, fmt.Sprintf(`{"model_name":%q,"display_name":"L","tier":"smart","fallback_model":%q}`, l, legacy))
		assert.Equal(t, http.StatusCreated, w.Code, "body: %s", w.Body.String())
		row, ok := readModelChainRow(t, pool, l)
		require.True(t, ok, "the created model must be readable by an independent query")
		require.NotNil(t, row.fallback)
		assert.Equal(t, legacy, *row.fallback)
	})
}
