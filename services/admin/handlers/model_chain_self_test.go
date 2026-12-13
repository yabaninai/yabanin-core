package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type modelChainStore struct {
	StoreInterface
	create  adminstore.CreateModelParams
	update  adminstore.UpdateModelParams
	updates int
}

func (s *modelChainStore) CreateModelWithParams(_ context.Context, p adminstore.CreateModelParams) (*adminstore.ModelRegistry, error) {
	s.create = p
	if field := directSelfTargetField(p.ModelName, p.FallbackModel, p.FailoverModels); field != "" {
		return nil, &adminstore.ChainValidationError{Reason: "chain_cycle", Field: field}
	}
	return &adminstore.ModelRegistry{ModelName: p.ModelName}, nil
}

func (s *modelChainStore) UpdateModelWithParams(_ context.Context, p adminstore.UpdateModelParams) error {
	s.update = p
	if field := directSelfTargetField(p.ModelName, p.FallbackModel, p.FailoverModels); field != "" {
		return &adminstore.ChainValidationError{Reason: "chain_cycle", Field: field}
	}
	s.updates++
	return nil
}

func directSelfTargetField(modelName string, fallback *string, failover []string) string {
	if fallback != nil && *fallback != "" && *fallback == modelName {
		return "fallback_model"
	}
	for _, target := range failover {
		if target == modelName {
			return "failover_models"
		}
	}
	return ""
}

func TestCreateModel_DirectSelfTargetIsFieldSpecificBadRequest(t *testing.T) {
	for _, tc := range []struct {
		field string
		body  string
	}{
		{"fallback_model", `{"model_name":"registry-name","display_name":"Other Label","fallback_model":"registry-name"}`},
		{"failover_models", `{"model_name":"registry-name","display_name":"Other Label","failover_models":["registry-name"]}`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			store := &modelChainStore{StoreInterface: newMockStore()}
			h := newTestAdminHStore(store)
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/models", strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			h.CreateModel()(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.Contains(t, w.Body.String(), "chain_cycle")
			assert.Contains(t, w.Body.String(), tc.field)
			assert.Equal(t, "registry-name", store.create.ModelName)
		})
	}
}

func TestUpdateModel_DirectSelfTargetUsesRegistryModelName(t *testing.T) {
	store := &modelChainStore{StoreInterface: newMockStore()}
	h := newTestAdminHStore(store)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPut, "/api/models/registry-name",
		strings.NewReader(`{"display_name":"uuid-123","fallback_model":"registry-name"}`))
	w := httptest.NewRecorder()
	wrapWithParams(h.UpdateModel(), "/api/models/{name}")(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "chain_cycle")
	assert.Contains(t, w.Body.String(), "fallback_model")
	assert.Equal(t, "registry-name", store.update.ModelName)
	assert.Equal(t, "uuid-123", *store.update.DisplayName)
}

func TestUpdateModel_FailoverSelfTargetIsRejectedBeforeMutation(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		wantStatus  int
		wantUpdates int
		wantField   string
	}{
		{
			name:       "self target in failover list",
			body:       `{"display_name":"Changed","failover_models":["other-target","registry-name"]}`,
			wantStatus: http.StatusBadRequest,
			wantField:  "failover_models",
		},
		{
			name:        "different failover target is accepted",
			body:        `{"display_name":"Changed","failover_models":["other-target","next-target"]}`,
			wantStatus:  http.StatusOK,
			wantUpdates: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := &modelChainStore{StoreInterface: newMockStore()}
			h := newTestAdminHStore(store)
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPut, "/api/models/registry-name", strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			wrapWithParams(h.UpdateModel(), "/api/models/{name}")(w, req)

			assert.Equal(t, tc.wantStatus, w.Code)
			assert.Equal(t, tc.wantUpdates, store.updates, "only valid updates mutate the store")
			if tc.wantField != "" {
				assert.Contains(t, w.Body.String(), tc.wantField)
				assert.Contains(t, w.Body.String(), "chain_cycle")
			}
		})
	}
}

func TestUpdateModel_NullAndOmittedChainFieldsRemainUnchanged(t *testing.T) {
	for _, body := range []string{`{"display_name":"Changed"}`, `{"display_name":"Changed","fallback_model":null,"failover_models":null}`} {
		t.Run(body, func(t *testing.T) {
			store := &modelChainStore{StoreInterface: newMockStore()}
			h := newTestAdminHStore(store)
			req := httptest.NewRequestWithContext(context.Background(), http.MethodPut, "/api/models/registry-name", strings.NewReader(body))
			w := httptest.NewRecorder()
			wrapWithParams(h.UpdateModel(), "/api/models/{name}")(w, req)
			require.Equal(t, http.StatusOK, w.Code)
			assert.Nil(t, store.update.FallbackModel)
			assert.Nil(t, store.update.FailoverModels)
		})
	}
}
