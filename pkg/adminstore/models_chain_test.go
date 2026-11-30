package adminstore

// CUI-04-02: write-side chain validation (server). These tests pin the
// create/update rejections and the currently-valid requests that must keep
// working, using the in-package mockDB (no database needed): the registry
// snapshot query, the effective-chain merge and the write refusal are all
// observable through the mock's pluggable query/exec hooks.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	pgconn "github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// chainTestStore wires a store over a mockDB and records which write paths
// ran, so tests can assert a rejected write leaves no state change.
type chainTestStore struct {
	s            *Store
	insertCalled bool
	updateCalled bool
	registrySeen bool
	chainRowSeen bool
	insertArgs   []interface{}
}

// registryQuery is the registry snapshot the validation gate runs.
const registryQuery = "SELECT model_name, enabled FROM models_registry"

// storedChainRow implements pgx.Row for the effective-chain lookup
// (fallback **string, failover *[]string) — a local stand so the shared
// mockPGXRow type switch stays untouched.
type storedChainRow struct {
	fallback interface{} // *string, string or nil
	failover interface{} // []string or nil
}

func (r storedChainRow) Scan(dest ...interface{}) error {
	if f, ok := dest[0].(**string); ok {
		switch v := r.fallback.(type) {
		case *string:
			*f = v
		case string:
			*f = &v
		default:
			*f = nil
		}
	}
	if fl, ok := dest[1].(*[]string); ok {
		if s, ok2 := r.failover.([]string); ok2 {
			*fl = s
		}
	}
	return nil
}

func newChainTestStore(t *testing.T, registry [][]interface{}, storedRow []interface{}) *chainTestStore {
	t.Helper()
	c := &chainTestStore{}
	db := &mockDB{
		queryFn: func(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error) {
			if strings.Contains(sql, registryQuery) {
				c.registrySeen = true
				return rowWithData(registry), nil
			}
			return nil, errors.New("unexpected query: " + sql)
		},
		queryRowFn: func(ctx context.Context, sql string, args ...interface{}) pgx.Row {
			switch {
			case strings.Contains(sql, "INSERT INTO models_registry"):
				c.insertCalled = true
				c.insertArgs = args
				return &mockPGXRow{data: [][]interface{}{modelRow13("id-1", "m-x", "")}}
			case strings.Contains(sql, "fallback_model, failover_models"):
				c.chainRowSeen = true
				if storedRow == nil {
					return &mockPGXRow{err: pgx.ErrNoRows}
				}
				return storedChainRow{fallback: storedRow[0], failover: storedRow[1]}
			default:
				return &mockPGXRow{err: errors.New("unexpected query row: " + sql)}
			}
		},
		execFn: func(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
			c.updateCalled = true
			return pgconn.NewCommandTag("UPDATE 1"), nil
		},
	}
	c.s = newForTest(db, newTestLogger(), nil)
	return c
}

// requireChainError asserts err is a ChainValidationError with the given
// reason (the expected values are written here, independent of production
// code paths).
func requireChainError(t *testing.T, err error, reason string, msgPart string) {
	t.Helper()
	require.Error(t, err)
	var cv *ChainValidationError
	require.True(t, errors.As(err, &cv), "expected *ChainValidationError, got %T: %v", err, err)
	assert.Equal(t, reason, cv.Reason)
	assert.Contains(t, cv.Message, msgPart)
}

func TestCreateModelWithParams_RejectsUnknownFallbackTarget(t *testing.T) {
	c := newChainTestStore(t, [][]interface{}{{"m-1", true}, {"m-2", true}}, nil)
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FallbackModel: strPtr("ghost"),
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "fallback_model")
	assert.Contains(t, err.Error(), "ghost")
	assert.False(t, c.insertCalled, "rejected create must not insert")
}

func TestCreateModelWithParams_RejectsDisabledFailoverTarget(t *testing.T) {
	c := newChainTestStore(t, [][]interface{}{{"m-1", true}, {"m-2", false}}, nil)
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FailoverModels: []string{"m-2"},
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "failover_models")
	assert.Contains(t, err.Error(), "m-2")
	assert.False(t, c.insertCalled, "rejected create must not insert")
}

func TestCreateModelWithParams_RejectsSelfReferencingFallback(t *testing.T) {
	c := newChainTestStore(t, [][]interface{}{{"m-1", true}}, nil)
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FallbackModel: strPtr("m-x"),
	})
	requireChainError(t, err, ChainReasonCycle, "chain cycle")
	assert.False(t, c.insertCalled, "rejected create must not insert")
	assert.False(t, c.registrySeen, "cycle fires before the registry snapshot loads")
}

func TestCreateModelWithParams_RejectsDuplicateFailoverEntries(t *testing.T) {
	c := newChainTestStore(t, [][]interface{}{{"m-1", true}}, nil)
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FailoverModels: []string{"m-1", "m-1"},
	})
	requireChainError(t, err, ChainReasonCycle, "chain cycle")
	assert.False(t, c.insertCalled, "rejected create must not insert")
}

func TestCreateModelWithParams_RejectsTierPoolOutsideVocabulary(t *testing.T) {
	c := newChainTestStore(t, [][]interface{}{{"m-1", true}}, nil)
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		TierPool: []string{"easy", "ultra"},
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "tier_pool")
	assert.Contains(t, err.Error(), "ultra")
	assert.False(t, c.insertCalled, "rejected create must not insert")
	assert.False(t, c.registrySeen, "tier vocabulary needs no registry snapshot")
}

func TestCreateModelWithParams_AcceptsValidChain(t *testing.T) {
	c := newChainTestStore(t, [][]interface{}{{"m-1", true}, {"m-2", true}}, nil)
	m, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
		FallbackModel:  strPtr("m-1"),
		FailoverModels: []string{"m-2"},
		TierPool:       []string{"easy", "premium"},
	})
	require.NoError(t, err)
	require.NotNil(t, m)
	assert.True(t, c.insertCalled, "valid chain must persist")
	require.Len(t, c.insertArgs, 10)
	assert.Equal(t, strPtr("m-1"), c.insertArgs[6], "INSERT fallback arg")
	assert.Equal(t, []string{"m-2"}, c.insertArgs[7], "INSERT failover arg")
	assert.Equal(t, []string{"easy", "premium"}, c.insertArgs[8], "INSERT tier_pool arg")
}

func TestCreateModelWithParams_EmptyChainSkipsRegistrySnapshot(t *testing.T) {
	c := newChainTestStore(t, nil, nil)
	_, err := c.s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "m-x", DisplayName: "X", Tier: "smart",
	})
	require.NoError(t, err)
	assert.True(t, c.insertCalled)
	assert.False(t, c.registrySeen, "no chain fields means no snapshot query")
}

func TestUpdateModelWithParams_RejectsUnknownWrittenFallback(t *testing.T) {
	c := newChainTestStore(t, [][]interface{}{{"m-x", true}, {"b", true}}, []interface{}{nil, []string{"b"}})
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr("ghost"),
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "fallback_model")
	assert.True(t, c.chainRowSeen, "written chain merges over the stored row")
	assert.False(t, c.updateCalled, "rejected update must not write")
}

func TestUpdateModelWithParams_RejectsSelfReferencingFallback(t *testing.T) {
	c := newChainTestStore(t, [][]interface{}{{"m-x", true}, {"b", true}}, []interface{}{nil, []string{"b"}})
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr("m-x"),
	})
	requireChainError(t, err, ChainReasonCycle, "chain cycle")
	assert.False(t, c.updateCalled, "rejected update must not write")
}

func TestUpdateModelWithParams_RejectsFallbackDuplicatingRetainedFailover(t *testing.T) {
	// Effective chain becomes [m-x, b, b] — the gateway would skip the
	// repeated hop (the same shape the routing map warns chain_cycle for).
	c := newChainTestStore(t, [][]interface{}{{"m-x", true}, {"b", true}}, []interface{}{nil, []string{"b"}})
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr("b"),
	})
	requireChainError(t, err, ChainReasonCycle, "chain cycle")
	assert.False(t, c.updateCalled, "rejected update must not write")
}

func TestUpdateModelWithParams_RejectsTierPoolOutsideVocabulary(t *testing.T) {
	c := newChainTestStore(t, [][]interface{}{{"m-x", true}}, []interface{}{nil, []string{}})
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName: "m-x",
		TierPool:  []string{"ultra"},
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "tier_pool")
	assert.False(t, c.chainRowSeen, "tier-only write never loads the stored chain")
	assert.False(t, c.updateCalled, "rejected update must not write")
}

func TestUpdateModelWithParams_UnrelatedFieldsKeepLegacyChain(t *testing.T) {
	// A display-name change on a model whose stored chain names a model that
	// no longer exists stays valid: retained targets are not re-checked.
	c := newChainTestStore(t, [][]interface{}{{"m-x", true}}, []interface{}{strPtr("ghost"), []string{"ghost2"}})
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:   "m-x",
		DisplayName: strPtr("Renamed"),
	})
	require.NoError(t, err)
	assert.False(t, c.chainRowSeen, "no chain fields written means no chain query")
	assert.False(t, c.registrySeen, "no chain fields written means no snapshot query")
}

func TestUpdateModelWithParams_ClearingLegacyChainAllowed(t *testing.T) {
	// Clearing is a cleanup write: empty written values are inert, so a
	// legacy unknown target can be removed without tripping the gate.
	c := newChainTestStore(t, [][]interface{}{{"m-x", true}}, []interface{}{strPtr("ghost"), []string{"ghost2"}})
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:      "m-x",
		FallbackModel:  strPtr(""),
		FailoverModels: []string{},
	})
	require.NoError(t, err)
}

func TestUpdateModelWithParams_AcceptsValidChainUpdate(t *testing.T) {
	c := newChainTestStore(t, [][]interface{}{{"m-x", true}, {"b", true}, {"c", true}}, []interface{}{nil, []string{"c"}})
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr("b"),
	})
	require.NoError(t, err)
}

func TestUpdateModelWithParams_MissingRowValidatesWrittenValuesOnly(t *testing.T) {
	// No stored row: the merge treats the stored chain as empty and the
	// written values still go through the gate.
	c := newChainTestStore(t, [][]interface{}{{"m-x", true}, {"b", true}}, nil)
	err := c.s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName:     "m-x",
		FallbackModel: strPtr("ghost"),
	})
	requireChainError(t, err, ChainReasonInvalidTargets, "fallback_model")
	assert.False(t, c.updateCalled, "rejected update must not write")
}

func TestChainValidationError_Reasons(t *testing.T) {
	assert.Equal(t, "invalid_chain_targets", ChainReasonInvalidTargets)
	assert.Equal(t, "chain_cycle", ChainReasonCycle)
	err := &ChainValidationError{Reason: ChainReasonCycle, Message: "m"}
	assert.Equal(t, "m", err.Error(), "the human message is the error text")
}
