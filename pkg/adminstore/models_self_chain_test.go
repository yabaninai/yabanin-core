package adminstore

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	pgconn "github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateModelWithParams_RejectsDirectSelfTargetsBeforeInsert(t *testing.T) {
	for _, tc := range []struct {
		field    string
		fallback *string
		failover []string
	}{
		{field: "fallback_model", fallback: strPtr("registry-name")},
		{field: "failover_models", failover: []string{"other", "registry-name"}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			called := false
			s := newForTest(&mockDB{queryRowFn: func(context.Context, string, ...interface{}) pgx.Row {
				called = true
				return &mockPGXRow{err: errors.New("unexpected insert")}
			}}, newTestLogger(), nil)
			_, err := s.CreateModelWithParams(context.Background(), CreateModelParams{
				ModelName: "registry-name", DisplayName: "A different display label",
				FallbackModel: tc.fallback, FailoverModels: tc.failover,
			})
			var validationErr *ChainValidationError
			require.ErrorAs(t, err, &validationErr)
			assert.Equal(t, "chain_cycle", validationErr.Reason)
			assert.Equal(t, tc.field, validationErr.Field)
			assert.False(t, called, "invalid configuration must be rejected before INSERT")
		})
	}
}

func TestUpdateModelWithParams_RejectsDirectSelfTargetBeforeUpdate(t *testing.T) {
	called := false
	s := newForTest(&mockDB{execFn: func(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
		called = true
		return pgconn.NewCommandTag("UPDATE 1"), nil
	}}, newTestLogger(), nil)
	err := s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName: "registry-name", FallbackModel: strPtr("registry-name"),
	})
	var validationErr *ChainValidationError
	require.ErrorAs(t, err, &validationErr)
	assert.Equal(t, "chain_cycle", validationErr.Reason)
	assert.Equal(t, "fallback_model", validationErr.Field)
	assert.False(t, called, "invalid configuration must be rejected before UPDATE")
}

func TestUpdateModelWithParams_RejectsSelfTargetInFailoverBeforeUpdate(t *testing.T) {
	called := false
	s := newForTest(&mockDB{execFn: func(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
		called = true
		return pgconn.NewCommandTag("UPDATE 1"), nil
	}}, newTestLogger(), nil)
	err := s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName: "registry-name", FailoverModels: []string{"other-target", "registry-name"},
	})
	var validationErr *ChainValidationError
	require.ErrorAs(t, err, &validationErr)
	assert.Equal(t, "chain_cycle", validationErr.Reason)
	assert.Equal(t, "failover_models", validationErr.Field)
	assert.False(t, called, "invalid configuration must be rejected before UPDATE")
}

func TestModelChainValidation_PreservesNilAndValidValues(t *testing.T) {
	assert.NoError(t, validateDirectSelfTarget("registry-name", nil, nil))
	assert.NoError(t, validateDirectSelfTarget("registry-name", strPtr(""), []string{}))
	assert.NoError(t, validateDirectSelfTarget("registry-name", strPtr("fallback-target"), []string{"failover-target"}))
}

func TestModelChainWrites_AcceptNonSelfReferences(t *testing.T) {
	inserted, updated := false, false
	db := &mockDB{
		queryRowFn: func(context.Context, string, ...interface{}) pgx.Row {
			inserted = true
			return &mockPGXRow{data: [][]interface{}{modelRow13("id-1", "registry-name", "")}}
		},
		execFn: func(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
			updated = true
			return pgconn.NewCommandTag("UPDATE 1"), nil
		},
	}
	s := newForTest(db, newTestLogger(), nil)
	_, err := s.CreateModelWithParams(context.Background(), CreateModelParams{
		ModelName: "registry-name", FallbackModel: strPtr("fallback-target"), FailoverModels: []string{"next-target"},
	})
	require.NoError(t, err)
	err = s.UpdateModelWithParams(context.Background(), UpdateModelParams{
		ModelName: "registry-name", FallbackModel: strPtr("fallback-target"), FailoverModels: []string{"next-target"},
	})
	require.NoError(t, err)
	assert.True(t, inserted)
	assert.True(t, updated)
}
