package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/resolver"
)

func TestWhitelistModel_UsesTargetForAlias(t *testing.T) {
	assert.Equal(t, "qwen-coder", whitelistModel(resolver.ModelInfo{ModelName: "qwen-coder", Alias: "claude-sonnet-4-6"}, "claude-sonnet-4-6"))
	assert.Equal(t, "gpt-4o", whitelistModel(resolver.ModelInfo{ModelName: "gpt-4o"}, "gpt-4o"))
}

func TestListModels_AliasUsesTargetForWhitelist(t *testing.T) {
	gw := modelsGateway(staticModelLister{}, allowExcept("qwen-coder"))
	gw.models = sliceLister{entries: []modelEntry{
		{ID: "qwen-coder", DisplayName: "Qwen", Provider: "vllm", CreatedAt: time.Unix(10, 0).UTC()},
		{ID: "claude-sonnet-4-6", DisplayName: "qwen-coder", Provider: "vllm", CreatedAt: time.Unix(10, 0).UTC(), AliasOf: "qwen-coder"},
		{ID: "other", DisplayName: "Other", Provider: "openai", CreatedAt: time.Unix(10, 0).UTC()},
	}}
	rec := httptest.NewRecorder()
	modelsHTTP(gw).ServeHTTP(rec, authed(t, http.MethodGet, "/v1/models"))
	require.Equal(t, http.StatusOK, rec.Code)
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	ids := make([]string, 0, len(body.Data))
	for _, row := range body.Data {
		ids = append(ids, row.ID)
	}
	assert.NotContains(t, ids, "qwen-coder")
	assert.NotContains(t, ids, "claude-sonnet-4-6")
	assert.Contains(t, ids, "other")
}

type sliceLister struct {
	entries []modelEntry
}

func (s sliceLister) ListEnabledModels(context.Context) ([]modelEntry, error) {
	return s.entries, nil
}

func TestListModels_CodingPlanUsesResolvedTarget(t *testing.T) {
	entries := fixedLister{
		{ID: "other", Provider: "openai"},
		{ID: "glm-5.3", Provider: "zai-coding"},
		{ID: "team", AliasOf: "glm-5.3", Provider: "zai-coding"},
		{ID: "unknown", Provider: "zai-coding"},
		{ID: "glm-4.7", AliasOf: "unknown", Provider: "zai-coding"},
	}
	for _, tc := range []struct {
		name    string
		enabled bool
		access  modelAccess
		want    []string
	}{
		{"plan disabled", false, nil, []string{"other"}},
		{"plan enabled", true, nil, []string{"other", "glm-5.3", "team"}},
		{"target denied", true, allowExcept("glm-5.3"), []string{"other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := modelsGateway(entries, tc.access)
			gw.cfg.ZAICodingEnabled = tc.enabled
			handler := modelsHTTP(gw)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, authed(t, http.MethodGet, "/v1/models"))
			require.Equal(t, http.StatusOK, rec.Code)
			var list openAIModelList
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
			ids := make([]string, 0, len(list.Data))
			for _, row := range list.Data {
				ids = append(ids, row.ID)
			}
			assert.Equal(t, tc.want, ids)
			for _, entry := range entries {
				detail := httptest.NewRecorder()
				handler.ServeHTTP(detail, authed(t, http.MethodGet, "/v1/models/"+entry.ID))
				want := http.StatusNotFound
				if slices.Contains(tc.want, entry.ID) {
					want = http.StatusOK
				}
				assert.Equal(t, want, detail.Code, entry.ID)
			}
		})
	}
}
