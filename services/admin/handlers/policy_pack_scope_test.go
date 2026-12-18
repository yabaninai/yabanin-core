package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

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
	tag := func(p policystore.PackConfig) string {
		return `"` + p.UpdatedAt.Format(time.RFC3339Nano) + `"`
	}
	second := save(a, true)
	require.Equal(t, first.ID, second.ID)
	require.True(t, second.UpdatedAt.After(first.UpdatedAt))
	checkPackDelete(t, h, a+first.ID.String(), http.StatusPreconditionFailed, tag(first))
	checkPackDelete(t, h, b+first.ID.String(), http.StatusPreconditionFailed, tag(second))
	checkPackDelete(t, h, a+first.ID.String(), http.StatusBadRequest, tag(second), tag(second))
	remove(b, first.ID, http.StatusNotFound)
	require.True(t, active(first.ID))
	require.True(t, active(other.ID))
	require.Equal(t, first.ID, save(a, false).ID)
	require.False(t, active(first.ID))
	require.False(t, active(save(a, false).ID))
	restored := save(a, true)
	require.NotEqual(t, first.ID, restored.ID)
	checkPackDelete(t, h, a+restored.ID.String(), http.StatusOK, tag(restored))
	checkPackDelete(t, h, a+restored.ID.String(), http.StatusPreconditionFailed, tag(restored))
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

func checkPackDelete(t *testing.T, h *AdminHandlers, path string, want int, tags ...string) {
	t.Helper()
	response := doReq(http.MethodDelete, path, nil, func(w http.ResponseWriter, r *http.Request) {
		for _, tag := range tags {
			r.Header.Add("If-Match", tag)
		}
		h.DeletePolicyPack()(w, r)
	})
	require.Equal(t, want, response.Code)
}

func TestPolicyPackDeleteCondition(t *testing.T) {
	h, _, _ := newHandlerWithMocks()
	path := "/api/organizations/" + uuid.NewString() + "/policy-packs/" + uuid.NewString()
	for _, invalid := range []string{"", "*", "2026-01-01T00:00:00Z",
		`W/"2026-01-01T00:00:00Z"`, `"2026-01-01T00:00:00.1000001Z"`, `"2026-01-01T00:00:00+00:00"`, `"invalid"`} {
		checkPackDelete(t, h, path, http.StatusBadRequest, invalid)
	}
	checkPackDelete(t, h, path, http.StatusServiceUnavailable, `"2026-01-01T00:00:00.12Z"`)
}

func TestPolicyPackRestoreCondition(t *testing.T) {
	h, store, _ := newHandlerWithMocks()
	path := "/api/organizations/" + uuid.NewString() + "/policy-packs/SG"
	id := uuid.NewString()
	restore := map[string]any{"restore_id": id}
	put := func(body any, status int, keys ...string) {
		t.Helper()
		response := doReq(http.MethodPut, path, body, func(w http.ResponseWriter, r *http.Request) {
			for _, key := range keys {
				r.Header.Add(key, "*")
			}
			h.UpsertPolicyPack()(w, r)
		})
		require.Equal(t, status, response.Code)
	}
	const condition = "If-None-Match"
	put(restore, http.StatusBadRequest)
	put(restore, http.StatusBadRequest, condition, condition)
	put(restore, http.StatusBadRequest, "If-Match", condition)
	put(map[string]any{"config": map[string]any{}}, http.StatusBadRequest, "If-Match")
	for _, bad := range []map[string]any{
		{"restore_id": nil}, {"restore_id": "unknown"}, {"restore_id": uuid.Nil},
		{"restore_id": id, "config": nil}, {"restore_id": id, "config": map[string]any{}},
		{"restore_id": id, "enabled": true}, {"restore_id": id, "pack_id": "new"},
	} {
		put(bad, http.StatusBadRequest, condition)
	}
	put(restore, http.StatusServiceUnavailable, condition)
	require.Empty(t, store.upserts)
	response := doReq(http.MethodDelete, "/api/organizations/"+uuid.NewString()+"/policy-packs/"+id, nil, func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(condition, "*")
		h.DeletePolicyPack()(w, r)
	})
	require.Equal(t, http.StatusBadRequest, response.Code)
}
