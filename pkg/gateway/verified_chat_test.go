package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/encryption"
	"github.com/reireirei/yabanin/pkg/verifiedchat"
	"github.com/stretchr/testify/require"
)

type chatRows struct {
	row   adminstore.OrgCustomModel
	err   error
	reads int
}

func (s *chatRows) VerifiedChat(_ context.Context, org, name string) (adminstore.OrgCustomModel, error) {
	s.reads++
	if s.row.OrgID == org && s.row.ModelName == name && s.row.Enabled && s.row.ChatVerifiedAt != nil {
		return s.row, s.err
	}
	return adminstore.OrgCustomModel{}, s.err
}
func (s *chatRows) ListOrgCustomModels(context.Context, string) ([]adminstore.OrgCustomModel, error) {
	m := s.row
	m.UpstreamAPIKey = ""
	return []adminstore.OrgCustomModel{m}, s.err
}
func (s *chatRows) ChatAliases(context.Context, string) ([]adminstore.ModelAlias, error) {
	return []adminstore.ModelAlias{{Alias: "new-chat", TargetModel: s.row.ModelName}}, s.err
}
func verifiedRequest(gw *gateway, org, path, body string) *httptest.ResponseRecorder {
	mux := chi.NewRouter()
	mux.Use(verifiedScope)
	mux.Get("/v1/models", gw.listModels)
	mux.Get("/v1/models/{id}", gw.getModel)
	mux.Post("/v1/chat/completions", gw.chatCompletions)
	mux.Post("/v1/messages", gw.messages)
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	req := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Org-Id", org)
	rw := httptest.NewRecorder()
	mux.ServeHTTP(rw, req)
	return rw
}

func exerciseVerifiedChat(t *testing.T, suffix uint16) {
	t.Helper()
	u := newRT02Upstream(t)
	now := time.Now()
	name := fmt.Sprintf("glm-5.4-%d", suffix)
	s := &chatRows{row: adminstore.OrgCustomModel{OrgID: "org-a", ModelName: name, Provider: "zai-coding", UpstreamURL: u.srv.URL, UpstreamAPIKey: "verified-key", KeyVersion: 1, Enabled: true, ChatVerifiedAt: &now}}
	gw := rt02ChatGateway(t, u, nil)
	require.NoError(t, gw.configureVerifiedChat(&gatewayWiring{}))
	gw.cfg.VerifiedChatOnly = true
	_, bootErr := buildGateway(gw.cfg, nil, nil, gw.log, t.Context(), JWTWiring{}, CircuitScopeWiring{})
	require.ErrorContains(t, bootErr, "encrypted database registry")
	require.Error(t, gw.configureVerifiedChat(&gatewayWiring{}))
	gw.cfg.ZAICodingEnabled = true
	gw.cfg.ZAICodingBaseURL = u.srv.URL
	enc := encryption.MustNew(encryption.EncodeKey())
	require.NoError(t, gw.configureVerifiedChat(&gatewayWiring{adminStore: adminstore.New(nil, gw.log, enc), enc: enc}))
	gw.useVerifiedRegistry(s)
	defer gw.pool.Close()
	gw.auth = NewAuthMiddleware(gw.cfg, nil)
	r := chi.NewRouter()
	gw.routes(r)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
	req.Header.Set("X-Org-Id", "org-a")
	req.Header.Set("Authorization", "Bearer "+gw.cfg.APIKey)
	forged := httptest.NewRecorder()
	r.ServeHTTP(forged, req)
	require.Equal(t, 403, forged.Code)
	listing := verifiedRequest(gw, "org-a", "/v1/models", "")
	require.Equal(t, 200, listing.Code)
	require.Contains(t, listing.Body.String(), name)
	require.Contains(t, listing.Body.String(), "new-chat")
	require.NotContains(t, listing.Body.String(), "verified-key")
	require.Equal(t, 200, verifiedRequest(gw, "org-a", "/v1/models/new-chat", "").Code)
	// A registered primary model is still ineligible for a policy hop.
	judge := judgeHopRequest(name)
	judge.Meta.Org = "org-a"
	_, err := gw.policyJudgeClient().JudgeChat(t.Context(), judge)
	require.ErrorContains(t, err, "policy judge disabled in verified chat mode")
	require.Zero(t, u.totalCalls())
	require.Zero(t, s.reads)
	const chat = "/v1/chat/completions"
	const body = `{"model":"new-chat","messages":[{"role":"user","content":"ok"}]}`
	rec := verifiedRequest(gw, "org-a", chat, body)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, name, u.modelFor("/chat/completions"))
	require.Equal(t, 1, u.totalCalls())
	require.Equal(t, 403, verifiedRequest(gw, "", "/v1/models", "").Code)
	require.Equal(t, 403, verifiedRequest(gw, "org-a", "/v1/messages", body).Code)
	require.Equal(t, 400, verifiedRequest(gw, "org-a", chat, strings.Replace(body, `"messages"`, `"stream":true,"messages"`, 1)).Code)
	require.Equal(t, 404, verifiedRequest(gw, "org-b", chat, body).Code)
	require.Equal(t, 404, verifiedRequest(gw, "org-a", chat, strings.Replace(body, "new-chat", "discovered-only", 1)).Code)
	ctx := verifiedchat.WithScope(context.Background(), "org-a")
	id := candidateIdentity{OrgID: "org-a"}
	mi := gw.res.Resolve(ctx, "new-chat")
	s.row.KeyVersion++
	_, pe := gw.gateAttemptCandidate(ctx, id, "new-chat", mi)
	require.NotNil(t, pe)
	require.Equal(t, 403, pe.Status)
	s.row.Enabled = false
	require.Equal(t, 404, verifiedRequest(gw, "org-a", "/v1/models/new-chat", "").Code)
	require.Equal(t, 404, verifiedRequest(gw, "org-a", chat, body).Code)
	s.err = errors.New("registry offline")
	require.Equal(t, 503, verifiedRequest(gw, "org-a", "/v1/models", "").Code)
	require.Equal(t, 503, gw.gateCandidate(ctx, id, "new-chat", mi).Status)
	require.Equal(t, 1, u.totalCalls())
}

func TestVerifiedChatScope(t *testing.T) { exerciseVerifiedChat(t, 54) }
func fuzzSeedVerifiedChat(f *fuzzSeedRegistrar) {
	f.Add(uint16(50))
	f.Fuzz(func(t *testing.T, suffix uint16) { t.Helper(); exerciseVerifiedChat(t, suffix) })
}
