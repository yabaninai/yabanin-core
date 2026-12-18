package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/policystore"
	"github.com/reireirei/yabanin/pkg/testdb"
)

func TestPolicyPackScope(t *testing.T) {
	pool := testdb.Postgres(t)
	ctx := t.Context()
	create := func() string {
		name := "scope-" + uuid.NewString()
		var id string
		require.NoError(t, pool.QueryRow(ctx, "INSERT INTO organizations (name,slug) VALUES ($1,$1) RETURNING id::text", name).Scan(&id))
		t.Cleanup(func() {
			_, err := pool.Exec(context.WithoutCancel(ctx), "DELETE FROM organizations WHERE id=$1", id)
			require.NoError(t, err)
		})
		return "/api/organizations/" + id + "/policy-packs/"
	}
	a, b := create(), create()
	h, _, _ := newHandlerWithMocks()
	h.SetPolicyPackStore(policystore.New(pool))
	save := func(path string, enabled bool) policystore.PackConfig {
		w := doReq(http.MethodPut, path+"SG", upsertPolicyPackBody{Config: json.RawMessage(`{"test":true}`), Enabled: &enabled}, h.UpsertPolicyPack())
		require.Equal(t, http.StatusOK, w.Code)
		var result policystore.PackConfig
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.Equal(t, enabled, result.Enabled)
		require.Equal(t, "sg_pdpa_mas", result.PackID)
		return result
	}
	active := func(id uuid.UUID) bool {
		var enabled bool
		require.NoError(t, pool.QueryRow(ctx, "SELECT enabled FROM policy_packs WHERE id=$1", id).Scan(&enabled))
		return enabled
	}
	remove := func(path string, id uuid.UUID, want int) {
		response := doReq(http.MethodDelete, path+id.String(), nil, h.DeletePolicyPack())
		require.Equal(t, want, response.Code)
	}
	first := save(a, true)
	other := save(b, true)
	require.Equal(t, first.ID, save(a, true).ID)
	remove(b, first.ID, http.StatusNotFound)
	require.True(t, active(first.ID))
	require.True(t, active(other.ID))
	require.Equal(t, first.ID, save(a, false).ID)
	require.False(t, active(first.ID))
	require.False(t, active(save(a, false).ID))
	restored := save(a, true)
	require.NotEqual(t, first.ID, restored.ID)
	remove(a, restored.ID, http.StatusOK)
	require.False(t, active(restored.ID))
	remove(a, restored.ID, http.StatusNotFound)
	require.True(t, active(other.ID))
}

func TestLegacyPolicyStoreCannotDisableOrDelete(t *testing.T) {
	h, store, _ := newHandlerWithMocks()
	h.SetPolicyPackStore(struct{ PolicyPackStore }{store})
	path := "/api/organizations/" + uuid.NewString() + "/policy-packs/"
	enabled := false
	body := upsertPolicyPackBody{Config: json.RawMessage(`{}`), Enabled: &enabled}
	require.Equal(t, http.StatusServiceUnavailable, doReq(http.MethodPut, path+"SG", body, h.UpsertPolicyPack()).Code)
	require.Empty(t, store.upserts)
	require.Equal(t, http.StatusServiceUnavailable, doReq(http.MethodDelete, path+uuid.NewString(), nil, h.DeletePolicyPack()).Code)
	enabled = true
	require.Equal(t, http.StatusOK, doReq(http.MethodPut, path+"SG", body, h.UpsertPolicyPack()).Code)
	require.Len(t, store.upserts, 1)
}

type conditionalPackStore struct {
	*mockPolicyPackStore
	conflict bool
}

func (s *conditionalPackStore) CreateForOrg(ctx context.Context, c policystore.PackConfig) (policystore.PackConfig, error) {
	if s.conflict {
		return policystore.PackConfig{}, policystore.ErrPackExists
	}
	s.conflict = true
	return s.Upsert(ctx, c)
}

func TestPolicyPackCreateCondition(t *testing.T) {
	h, base, _ := newHandlerWithMocks()
	store := &conditionalPackStore{mockPolicyPackStore: base}
	h.SetPolicyPackStore(store)
	path := "/api/organizations/" + uuid.NewString() + "/policy-packs/SG"
	put := func(want int, enabled bool, headers ...string) {
		t.Helper()
		handler := func(w http.ResponseWriter, r *http.Request) {
			for _, value := range headers {
				r.Header.Add("If-None-Match", value)
			}
			h.UpsertPolicyPack()(w, r)
		}
		body := upsertPolicyPackBody{Config: json.RawMessage(`{"sentinel":true}`), Enabled: &enabled}
		response := doReq(http.MethodPut, path, body, handler)
		require.Equal(t, want, response.Code)
	}
	put(http.StatusBadRequest, false, "*")
	put(http.StatusBadRequest, true, "")
	put(http.StatusBadRequest, true, "another")
	put(http.StatusBadRequest, true, "*", "*")
	require.Empty(t, base.upserts)
	put(http.StatusOK, true, "*")
	put(http.StatusPreconditionFailed, true, "*")
	require.Len(t, base.upserts, 1)
	put(http.StatusOK, true)
	require.Len(t, base.upserts, 2)
	h.SetPolicyPackStore(base)
	put(http.StatusServiceUnavailable, true, "*")
	require.Len(t, base.upserts, 2)
}
