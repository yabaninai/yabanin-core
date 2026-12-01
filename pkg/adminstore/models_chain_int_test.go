package adminstore

// Write-side chain validation against a real Postgres: the lock read, the
// effective-chain merge over stored values and the no-state-change refusal
// end to end, plus the serialization of concurrent partial updates and the
// target lock between validation and write. Like the package's other
// integration stands, this needs the disposable Docker stand and is skipped
// in -short mode.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	pgconn "github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/reireirei/yabanin/pkg/testdb"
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

// storedChain is an independent read of exactly the columns a chain write
// touches, taken through the pool rather than the store under test.
type storedChain struct {
	display  string
	enabled  bool
	fallback *string
	failover []string
	tierPool []string
}

func readChain(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name string) (storedChain, bool) {
	t.Helper()
	var c storedChain
	err := pool.QueryRow(ctx,
		`SELECT display_name, enabled, fallback_model, failover_models, tier_pool
		 FROM models_registry WHERE model_name = $1`, name,
	).Scan(&c.display, &c.enabled, &c.fallback, &c.failover, &c.tierPool)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, false
	}
	require.NoError(t, err)
	return c, true
}

func requireCycle(t *testing.T, err error) {
	t.Helper()
	var cv *ChainValidationError
	require.ErrorAs(t, err, &cv)
	assert.Equal(t, ChainReasonCycle, cv.Reason)
}

func TestStore_ModelChainValidation_Integration(t *testing.T) {
	store, pool := newChainIntStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	n := func(label string) string { return "chain-" + label + "-" + run }
	mk := func(label string, fallback *string, failover []string) CreateModelParams {
		return CreateModelParams{
			ModelName: n(label), DisplayName: label, Tier: "smart",
			FallbackModel: fallback, FailoverModels: failover,
		}
	}
	a, b := mk("a", nil, nil), mk("b", nil, nil)
	_, err := store.CreateModelWithParams(ctx, a)
	require.NoError(t, err)
	_, err = store.CreateModelWithParams(ctx, b)
	require.NoError(t, err)

	t.Run("create with valid chain persists", func(t *testing.T) {
		p := mk("c", strPtr(a.ModelName), []string{b.ModelName})
		p.TierPool = []string{"easy"}
		m, err := store.CreateModelWithParams(ctx, p)
		require.NoError(t, err)
		require.NotNil(t, m)
		got, ok := readChain(t, ctx, pool, m.ModelName)
		require.True(t, ok, "the created model must be readable by an independent query")
		require.NotNil(t, got.fallback)
		assert.Equal(t, a.ModelName, *got.fallback)
		assert.Equal(t, []string{b.ModelName}, got.failover)
		assert.Equal(t, []string{"easy"}, got.tierPool)
	})

	t.Run("create naming a missing model is rejected", func(t *testing.T) {
		p := mk("d", strPtr(n("no-such-model")), nil)
		_, err := store.CreateModelWithParams(ctx, p)
		requireChainError(t, err, ChainReasonInvalidTargets, "fallback_model", n("no-such-model"))
		_, ok := readChain(t, ctx, pool, p.ModelName)
		assert.False(t, ok, "a rejected create must leave no row behind")
	})

	t.Run("create with self-referencing fallback is rejected", func(t *testing.T) {
		p := mk("e", nil, nil)
		p.FallbackModel = strPtr(p.ModelName)
		_, err := store.CreateModelWithParams(ctx, p)
		requireChainError(t, err, ChainReasonCycle, "fallback_model", p.ModelName)
		_, ok := readChain(t, ctx, pool, p.ModelName)
		assert.False(t, ok, "a rejected create must leave no row behind")
	})

	t.Run("create with an empty list member is rejected", func(t *testing.T) {
		p := mk("f", nil, []string{b.ModelName, ""})
		_, err := store.CreateModelWithParams(ctx, p)
		requireChainError(t, err, ChainReasonInvalidTargets, "failover_models")
		_, ok := readChain(t, ctx, pool, p.ModelName)
		assert.False(t, ok, "a rejected create must leave no row behind")
	})

	t.Run("update writing an unknown failover is rejected without a write", func(t *testing.T) {
		before, ok := readChain(t, ctx, pool, a.ModelName)
		require.True(t, ok)
		err := store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName:      a.ModelName,
			FailoverModels: []string{n("no-such-model")},
		})
		requireChainError(t, err, ChainReasonInvalidTargets, "failover_models", n("no-such-model"))
		after, ok := readChain(t, ctx, pool, a.ModelName)
		require.True(t, ok)
		assert.Equal(t, before, after, "a rejected update must leave the row unchanged")
	})

	t.Run("update with an empty failover member is rejected without a write", func(t *testing.T) {
		before, ok := readChain(t, ctx, pool, b.ModelName)
		require.True(t, ok)
		err := store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName:      b.ModelName,
			FailoverModels: []string{a.ModelName, ""},
		})
		requireChainError(t, err, ChainReasonInvalidTargets, "failover_models")
		after, ok := readChain(t, ctx, pool, b.ModelName)
		require.True(t, ok)
		assert.Equal(t, before, after, "a rejected update must leave the row unchanged")
	})

	t.Run("update with an empty tier_pool member is rejected without a write", func(t *testing.T) {
		before, ok := readChain(t, ctx, pool, b.ModelName)
		require.True(t, ok)
		err := store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName: b.ModelName,
			TierPool:  []string{"easy", ""},
		})
		requireChainError(t, err, ChainReasonInvalidTargets, "tier_pool")
		after, ok := readChain(t, ctx, pool, b.ModelName)
		require.True(t, ok)
		assert.Equal(t, before, after, "a rejected update must leave the row unchanged")
	})

	// PostgreSQL text cannot hold a NUL byte: the name must be refused as a
	// client error, not as the driver's encoding error on the way to SQL.
	t.Run("create naming a target with a NUL byte is rejected without a write", func(t *testing.T) {
		p := mk("g", strPtr(n("nul\x00name")), nil)
		_, err := store.CreateModelWithParams(ctx, p)
		requireChainError(t, err, ChainReasonInvalidTargets, "fallback_model", n("nul\x00name"))
		_, ok := readChain(t, ctx, pool, p.ModelName)
		assert.False(t, ok, "a rejected create must leave no row behind")
	})

	t.Run("update naming a NUL-byte failover is rejected without a write", func(t *testing.T) {
		before, ok := readChain(t, ctx, pool, b.ModelName)
		require.True(t, ok)
		err := store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName:      b.ModelName,
			FailoverModels: []string{n("nul\x00name")},
		})
		requireChainError(t, err, ChainReasonInvalidTargets, "failover_models", n("nul\x00name"))
		after, ok := readChain(t, ctx, pool, b.ModelName)
		require.True(t, ok)
		assert.Equal(t, before, after, "a rejected update must leave the row unchanged")
	})

	t.Run("update of a missing model with a valid chain is a no-op", func(t *testing.T) {
		err := store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName:     n("absent"),
			FallbackModel: strPtr(a.ModelName),
		})
		require.NoError(t, err, "updating a missing model keeps its historical no-op")
		_, ok := readChain(t, ctx, pool, n("absent"))
		assert.False(t, ok, "an update of a missing model must not create it")
	})

	t.Run("written fallback duplicating a retained failover is a cycle", func(t *testing.T) {
		require.NoError(t, store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName:      a.ModelName,
			FailoverModels: []string{b.ModelName},
		}))
		before, ok := readChain(t, ctx, pool, a.ModelName)
		require.True(t, ok)
		require.Nil(t, before.fallback)
		err := store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName:     a.ModelName,
			FallbackModel: strPtr(b.ModelName),
		})
		requireCycle(t, err)
		after, ok := readChain(t, ctx, pool, a.ModelName)
		require.True(t, ok)
		assert.Equal(t, before, after, "a rejected update must leave the row unchanged")
	})

	t.Run("unrelated update keeps a legacy dangling chain valid", func(t *testing.T) {
		// Seed the legacy row with raw SQL: the gate refuses to create it,
		// which is exactly the pre-gate data shape the tolerance covers.
		name := n("legacy")
		_, err := pool.Exec(ctx,
			`INSERT INTO models_registry (model_name, display_name, tier, fallback_model, failover_models)
			 VALUES ($1, $2, 'smart', $3, $4)`,
			name, "Legacy", n("gone-model"), []string{n("gone-too")})
		require.NoError(t, err)
		err = store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName:   name,
			DisplayName: strPtr("Legacy Renamed"),
		})
		require.NoError(t, err, "an unrelated field update must keep a legacy chain untouched")
		got, ok := readChain(t, ctx, pool, name)
		require.True(t, ok)
		assert.Equal(t, "Legacy Renamed", got.display, "the written field must be stored")
		require.NotNil(t, got.fallback)
		assert.Equal(t, n("gone-model"), *got.fallback, "retained legacy target must not be rewritten")
		assert.Equal(t, []string{n("gone-too")}, got.failover)
	})

	t.Run("clearing a legacy chain is stored", func(t *testing.T) {
		name := n("legacy-clear")
		_, err := pool.Exec(ctx,
			`INSERT INTO models_registry (model_name, display_name, tier, fallback_model, failover_models)
			 VALUES ($1, $2, 'smart', $3, $4)`,
			name, "Legacy", n("gone-model"), []string{n("gone-too")})
		require.NoError(t, err)
		require.NoError(t, store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName:      name,
			FallbackModel:  strPtr(""),
			FailoverModels: []string{},
		}))
		got, ok := readChain(t, ctx, pool, name)
		require.True(t, ok)
		require.NotNil(t, got.fallback)
		assert.Empty(t, *got.fallback)
		assert.Empty(t, got.failover)
	})
}

// rendezvousDB wraps the pool so a test can hold every model transaction at
// a chosen statement of the store's control flow before it runs.
type rendezvousDB struct {
	*pgxpool.Pool
	reach func(sql string)
}

func (b *rendezvousDB) BeginAuditTx(ctx context.Context) (auditTx, error) {
	tx, err := b.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &rendezvousTx{Tx: tx, reach: b.reach}, nil
}

type rendezvousTx struct {
	pgx.Tx
	reach func(sql string)
}

func (t *rendezvousTx) Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
	t.reach(sql)
	return t.Tx.Query(ctx, sql, args...)
}

func (t *rendezvousTx) Exec(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	t.reach(sql)
	return t.Tx.Exec(ctx, sql, args...)
}

func (t *rendezvousTx) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	t.reach(sql)
	return t.Tx.QueryRow(ctx, sql, args...)
}

// rendezvousProbeTx is a pgx.Tx on which only QueryRow is reachable: the
// probe drives exactly the one statement it checks.
type rendezvousProbeTx struct {
	pgx.Tx
	queryRow func(ctx context.Context, sql string, args ...interface{}) pgx.Row
}

func (t *rendezvousProbeTx) QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row {
	return t.queryRow(ctx, sql, args...)
}

// The INSERT of a create runs through QueryRow: a wrapper intercepting only
// Query and Exec never sees it, so a barrier keyed on the INSERT would wait
// for its own timeout.
func TestRendezvousTx_ReportsQueryRow(t *testing.T) {
	var reached []string
	forwarded := 0
	probe := &rendezvousProbeTx{queryRow: func(context.Context, string, ...interface{}) pgx.Row {
		forwarded++
		return nil
	}}
	tx := &rendezvousTx{Tx: probe, reach: func(sql string) { reached = append(reached, sqlHead(sql)) }}

	tx.QueryRow(context.Background(), "INSERT INTO models_registry (model_name) VALUES ($1)", "m-x")

	assert.Equal(t, []string{"INSERT INTO models_registry (model_name) VALUES ($1)"}, reached,
		"the INSERT must reach the rendezvous hook before it runs")
	assert.Equal(t, 1, forwarded, "the statement is forwarded to the real transaction exactly once")
}

// seedChainRows inserts registry rows with no hops through raw SQL, so the
// store under test is only exercised by the writes being verified.
func seedChainRows(t *testing.T, pool *pgxpool.Pool, names ...string) {
	t.Helper()
	for _, name := range names {
		_, err := pool.Exec(context.Background(),
			`INSERT INTO models_registry (model_name, display_name, tier, provider)
			 VALUES ($1, $1, 'smart', 'openai-compat')`, name)
		require.NoError(t, err, "seed model %s", name)
	}
}

// seedLegacyNullMember inserts an enabled row whose stored failover_models
// holds a NULL element: NOT NULL constrains the array, not its members, and
// no product write produces the shape, so it is seeded with raw SQL.
func seedLegacyNullMember(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name string) {
	t.Helper()
	_, err := pool.Exec(ctx,
		`INSERT INTO models_registry (model_name, display_name, tier, failover_models)
		 VALUES ($1, 'Legacy', 'smart', ARRAY[NULL]::text[])`, name)
	require.NoError(t, err, "seed legacy row %s", name)
}

// readStoredFailover reads a stored failover list member by member, a NULL
// element included, through the pool rather than the store under test.
func readStoredFailover(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name string) []*string {
	t.Helper()
	var members []*string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT failover_models FROM models_registry WHERE model_name = $1`, name).Scan(&members))
	return members
}

// A stored failover list with a NULL element is a legacy shape the gate
// must tolerate: a create naming that row is valid, an update can write a
// fallback over the malformed list, and the list can be replaced. pgx
// refuses to scan a NULL element into a plain string slice, which is what
// the lock read would otherwise ask of every row it locks.
func TestStore_ModelChain_LegacyNullFailoverMember(t *testing.T) {
	store, pool := newChainIntStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	a, b := "chain-legacy-a-"+run, "chain-legacy-b-"+run
	x, c := "chain-legacy-x-"+run, "chain-legacy-c-"+run
	seedChainRows(t, pool, a, b)
	seedLegacyNullMember(t, ctx, pool, x)
	legacyList := []*string{nil}
	require.Equal(t, legacyList, readStoredFailover(t, ctx, pool, x), "the seeded row must hold the NULL element")

	t.Run("create naming the legacy row as fallback persists", func(t *testing.T) {
		m, err := store.CreateModelWithParams(ctx, CreateModelParams{
			ModelName: c, DisplayName: "C", Tier: "smart", FallbackModel: strPtr(x),
		})
		require.NoError(t, err)
		require.NotNil(t, m)
		got, ok := readChain(t, ctx, pool, c)
		require.True(t, ok, "the created model must be readable by an independent query")
		require.NotNil(t, got.fallback)
		assert.Equal(t, x, *got.fallback)
		assert.Equal(t, legacyList, readStoredFailover(t, ctx, pool, x), "a create must not touch the target's own list")
	})

	t.Run("a fallback written over the malformed list persists", func(t *testing.T) {
		require.NoError(t, store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName: x, FallbackModel: strPtr(a),
		}))
		// readChain scans the list into []string, so it cannot read this
		// row until the list is repaired: read the written column alone.
		var fallback *string
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT fallback_model FROM models_registry WHERE model_name = $1`, x).Scan(&fallback))
		require.NotNil(t, fallback)
		assert.Equal(t, a, *fallback, "the written fallback must be stored")
		assert.Equal(t, legacyList, readStoredFailover(t, ctx, pool, x), "the retained list is not rewritten")
	})

	t.Run("replacing the malformed list persists", func(t *testing.T) {
		require.NoError(t, store.UpdateModelWithParams(ctx, UpdateModelParams{
			ModelName: x, FailoverModels: []string{b},
		}))
		got, ok := readChain(t, ctx, pool, x)
		require.True(t, ok)
		assert.Equal(t, []string{b}, got.failover, "the written list must replace the NULL element")
		assert.Equal(t, []*string{strPtr(b)}, readStoredFailover(t, ctx, pool, x), "no NULL element may remain")
	})
}

// Two writers that each pass validation alone cannot compose a chain a
// single write would refuse: one sets the fallback, the other the failover
// list, both naming the same target. The first writer is held after its
// validation, right before its UPDATE, and the second is observed waiting
// on the lock before the first is released, so the second one's lock read is
// guaranteed to see the first one's committed chain: it must be refused with
// chain_cycle, and the stored row names the target exactly once. The second
// writer runs on its own pool so its wait is observable by name.
func TestStore_ModelChain_ConcurrentPartialUpdatesSerialize(t *testing.T) {
	pool := openAdminTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	c, a := "chain-race-c-"+run, "chain-race-a-"+run
	seedChainRows(t, pool, c, a)

	locked, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	first := newForTest(&rendezvousDB{Pool: pool, reach: func(sql string) {
		if strings.HasPrefix(sql, "UPDATE models_registry SET") {
			once.Do(func() {
				close(locked)
				select {
				case <-proceed:
				case <-ctx.Done():
				}
			})
		}
	}}, slog.Default(), nil)
	const secondApp = "chain-race-second"
	second := newForTest(&rendezvousDB{Pool: testdb.PostgresPool(t, namedPool(secondApp)), reach: func(string) {}}, slog.Default(), nil)

	firstErr := make(chan error, 1)
	go func() {
		firstErr <- first.UpdateModelWithParams(ctx, UpdateModelParams{ModelName: c, FallbackModel: strPtr(a)})
	}()
	select {
	case <-locked:
	case <-ctx.Done():
		t.Fatalf("the first writer never reached its UPDATE: %v", ctx.Err())
	}
	secondErr := make(chan error, 1)
	go func() {
		secondErr <- second.UpdateModelWithParams(ctx, UpdateModelParams{ModelName: c, FailoverModels: []string{a}})
	}()
	waitForLockWait(t, ctx, pool, secondApp)
	close(proceed)

	require.NoError(t, requireFinished(t, ctx, "first writer", firstErr))
	requireCycle(t, requireFinished(t, ctx, "second writer", secondErr))

	got, ok := readChain(t, ctx, pool, c)
	require.True(t, ok)
	require.NotNil(t, got.fallback)
	assert.Equal(t, a, *got.fallback, "the first writer's fallback is stored")
	assert.Empty(t, got.failover, "the refused writer's failover list is not stored")
	assert.Equal(t, 1, countTarget(got, a), "exactly the accepted writer's field names the target: %+v", got)
}

// A create of c with failover [a] and a partial update of c writing fallback
// a race. The update's lock read starts before the create commits: its
// snapshot has no c, so it waits on a and, once the create commits, locks a
// without seeing c — validating fallback a against an empty stored chain.
// The UPDATE would take a newer snapshot and find c, storing a over [a]. The
// update must write nothing: c keeps exactly the chain the create stored.
// The update runs on its own pool so its lock wait is observable by name.
func TestStore_ModelChain_RowCreatedDuringUpdateIsNotWritten(t *testing.T) {
	pool := openAdminTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	c, a := "chain-appear-c-"+run, "chain-appear-a-"+run
	seedChainRows(t, pool, a)

	// Hold the create before its INSERT: it holds a's row lock and c is
	// invisible to every other snapshot.
	locked, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	creator := newForTest(&rendezvousDB{Pool: pool, reach: func(sql string) {
		if strings.HasPrefix(sql, "INSERT INTO models_registry") {
			once.Do(func() {
				close(locked)
				select {
				case <-proceed:
				case <-ctx.Done():
				}
			})
		}
	}}, slog.Default(), nil)
	createErr := make(chan error, 1)
	go func() {
		_, err := creator.CreateModelWithParams(ctx, CreateModelParams{
			ModelName: c, DisplayName: "C", Tier: "smart", FailoverModels: []string{a},
		})
		createErr <- err
	}()
	select {
	case <-locked:
	case <-ctx.Done():
		t.Fatalf("the create never reached its INSERT: %v", ctx.Err())
	}

	const updateApp = "chain-appear-update"
	updater := newForTest(&rendezvousDB{Pool: testdb.PostgresPool(t, namedPool(updateApp)), reach: func(string) {}}, slog.Default(), nil)
	updateErr := make(chan error, 1)
	go func() {
		updateErr <- updater.UpdateModelWithParams(ctx, UpdateModelParams{ModelName: c, FallbackModel: strPtr(a)})
	}()
	waitForLockWait(t, ctx, pool, updateApp)
	close(proceed)

	require.NoError(t, requireFinished(t, ctx, "create", createErr))
	require.NoError(t, requireFinished(t, ctx, "update", updateErr))

	got, ok := readChain(t, ctx, pool, c)
	require.True(t, ok, "the created model must be readable")
	assert.Nil(t, got.fallback, "the update must not write the row its lock read never saw")
	assert.Equal(t, []string{a}, got.failover, "the created chain must stay as the create stored it")
}

// namedPool tags every connection of a test pool with appName, so a backend
// of that pool is identifiable in pg_stat_activity.
func namedPool(appName string) func(*pgxpool.Config) {
	return func(cfg *pgxpool.Config) {
		cfg.ConnConfig.RuntimeParams["application_name"] = appName
	}
}

// requireFinished returns the write's result, failing unless it arrives
// before ctx ends.
func requireFinished(t *testing.T, ctx context.Context, what string, res <-chan error) error {
	t.Helper()
	select {
	case err := <-res:
		return err
	case <-ctx.Done():
		t.Fatalf("the %s did not finish: %v", what, ctx.Err())
		return nil
	}
}

// countTarget counts how many chain fields of the stored row name target.
func countTarget(c storedChain, target string) int {
	n := 0
	if c.fallback != nil && *c.fallback == target {
		n++
	}
	for _, f := range c.failover {
		if f == target {
			n++
		}
	}
	return n
}

// A target that is enabled when validation reads it must still be enabled
// when the chain write commits: the lock read holds the target row until
// then, so a concurrent disable waits instead of landing in between.
func TestStore_ModelChain_TargetHeldUntilWriteCommits(t *testing.T) {
	pool := openAdminTestPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	c, a := "chain-hold-c-"+run, "chain-hold-a-"+run
	seedChainRows(t, pool, c, a)

	// Hold the chain write after its validation, right before the UPDATE.
	locked, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	store := newForTest(&rendezvousDB{Pool: pool, reach: func(sql string) {
		if strings.HasPrefix(sql, "UPDATE models_registry SET") {
			once.Do(func() {
				close(locked)
				select {
				case <-proceed:
				case <-ctx.Done():
				}
			})
		}
	}}, slog.Default(), nil)

	writeErr := make(chan error, 1)
	go func() {
		writeErr <- store.UpdateModelWithParams(ctx, UpdateModelParams{ModelName: c, FallbackModel: strPtr(a)})
	}()
	select {
	case <-locked:
	case <-ctx.Done():
		t.Fatalf("the chain write never reached its UPDATE: %v", ctx.Err())
	}

	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	const appName = "chain-write-lock-probe"
	var previous string
	require.NoError(t, conn.QueryRow(ctx, `SHOW application_name`).Scan(&previous))
	// application_name is session-scoped: restore it on this connection
	// before the connection returns to the pool.
	t.Cleanup(func() {
		_, _ = conn.Exec(context.Background(), `SELECT set_config('application_name', $1, false)`, previous)
		conn.Release()
	})
	_, err = conn.Exec(ctx, `SELECT set_config('application_name', $1, false)`, appName)
	require.NoError(t, err)

	disableErr := make(chan error, 1)
	go func() {
		_, err := conn.Exec(ctx, `UPDATE models_registry SET enabled = false WHERE model_name = $1`, a)
		disableErr <- err
	}()
	waitForLockWait(t, ctx, pool, appName)
	close(proceed)
	select {
	case err := <-writeErr:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatalf("the chain write did not finish: %v", ctx.Err())
	}
	select {
	case err := <-disableErr:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatalf("the disable never completed after the chain write committed: %v", ctx.Err())
	}

	got, ok := readChain(t, ctx, pool, c)
	require.True(t, ok)
	require.NotNil(t, got.fallback)
	assert.Equal(t, a, *got.fallback, "the chain write commits while the target is still enabled")
	target, ok := readChain(t, ctx, pool, a)
	require.True(t, ok)
	assert.False(t, target.enabled, "the later independent disable still takes effect")
}

// waitForLockWait fails unless a backend with the given application_name is
// observed waiting on a lock before ctx ends.
func waitForLockWait(t *testing.T, ctx context.Context, pool *pgxpool.Pool, appName string) {
	t.Helper()
	for {
		if ctx.Err() != nil {
			t.Fatalf("backend %q never waited on a lock: the chain write does not hold the target row", appName)
		}
		var waiting int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM pg_stat_activity WHERE application_name = $1 AND wait_event_type = 'Lock'`,
			appName).Scan(&waiting))
		if waiting > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}
