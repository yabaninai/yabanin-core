package cli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/reireirei/yabanin/pkg/adminauth"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/auth"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/encryption"
	"github.com/reireirei/yabanin/pkg/testdb"
	adminhandlers "github.com/reireirei/yabanin/services/admin/handlers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type liveChat struct {
	admin             http.Handler
	root              *http.Cookie
	user              *http.Cookie
	org, token, other string
	gateways          []*httptest.Server
	store             *adminstore.Store
}

func chatUser(t *testing.T, store *adminstore.Store, secret string, root bool) *http.Cookie {
	t.Helper()
	ctx := context.Background()
	u, err := store.CreateAdminUser(ctx, uuid.NewString()+"@example.test", "Test operator", rand.Text(), root)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteAdminUser(ctx, u.ID) })
	c, err := adminauth.CreateAdminSessionCookie(adminauth.AdminSession{UserID: u.ID, Email: u.Email, SessionID: uuid.NewString(), IsRoot: root, IssuedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}, secret)
	require.NoError(t, err)
	return c
}

func chatTenant(t *testing.T, store *adminstore.Store) (string, string) {
	t.Helper()
	ctx := context.Background()
	org, err := store.CreateOrganization(ctx, "Chat test", "chat-"+uuid.NewString())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.DeleteOrganization(ctx, org.ID) })
	team, err := store.CreateTeam(ctx, org.ID, "Chat team", "team-"+uuid.NewString(), nil)
	require.NoError(t, err)
	require.NoError(t, store.UpsertTeamBudget(ctx, team.ID, 1000, true))
	token, err := auth.GeneratePersonalKey()
	require.NoError(t, err)
	_, err = store.CreateAPIKey(ctx, auth.HashKey(token), "chat-client", &org.ID, &team.ID)
	require.NoError(t, err)
	tag, err := testdb.Postgres(t).Exec(ctx, "UPDATE org_credits SET balance_cents=100000 WHERE org_id=$1", org.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
	return org.ID, token
}

func newLiveChat(t *testing.T, zai, second string) *liveChat {
	t.Helper()
	pg, rdb := testdb.Postgres(t), testdb.Redis(t)
	cfg := config.Gateway{ListenAddr: ":0", AuthMode: "header", Provider: second, FallbackModel: "never", EventStream: "chat-" + uuid.NewString(), EncryptionKey: encryption.EncodeKey(), ZAICodingEnabled: true, ZAICodingBaseURL: zai, VerifiedChatOnly: true}
	log := slog.New(slog.DiscardHandler)
	store := adminstore.New(pg, log, encryption.MustNew(cfg.EncryptionKey))
	secret := rand.Text() + rand.Text()
	admin := adminhandlers.New(store, secret, "", nil)
	admin.SetVerifiedChat(cfg, store)
	h := &liveChat{admin: admin.SetupRouter(), store: store, root: chatUser(t, store, secret, true), user: chatUser(t, store, secret, false)}
	h.org, h.token = chatTenant(t, store)
	_, h.other = chatTenant(t, store)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for range 2 {
		gw, err := buildGateway(cfg, rdb, pg, log, ctx, JWTWiring{}, CircuitScopeWiring{})
		require.NoError(t, err)
		mux, _, _ := newGatewayHTTPRouter(cfg, log)
		gw.routes(mux)
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		h.gateways = append(h.gateways, srv)
	}
	return h
}

func (h *liveChat) manage(t *testing.T, cookie *http.Cookie, method, suffix, body string, want int) string {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), method, "/api/orgs/"+h.org+"/verified-chat-models"+suffix, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Yabanin-Org-Id", h.org)
	req.AddCookie(cookie)
	req.AddCookie(&http.Cookie{Name: "yabanin_csrf_token", Value: "test-csrf", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	req.Header.Set("X-CSRF-Token", "test-csrf")
	w := httptest.NewRecorder()
	h.admin.ServeHTTP(w, req)
	require.Equal(t, want, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), "fixture-secret")
	return w.Body.String()
}

func (h *liveChat) call(t *testing.T, srv *httptest.Server, token, path, model string, want int) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	method, body := "GET", ""
	if model != "" {
		method, body = "POST", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}]}`, model)
	}
	req, err := http.NewRequestWithContext(ctx, method, srv.URL+"/v1/"+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Org-Id", h.org)
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, want, resp.StatusCode, "%s %s %s", path, model, raw)
	require.NotContains(t, string(raw), "fixture-secret")
	return string(raw)
}

type chatRecorder struct {
	*httptest.Server
	hits          atomic.Int32
	name, adapter string
}

func recordChat(t *testing.T, model, adapter string) *chatRecorder {
	t.Helper()
	p := &chatRecorder{name: model, adapter: adapter}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.hits.Add(1)
		var body struct {
			Model string `json:"model"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, model, body.Model)
		assert.Equal(t, "POST", r.Method)
		w.Header().Set("Content-Type", "application/json")
		if adapter == "anthropic" {
			assert.Equal(t, "/v1/messages", r.URL.Path)
			assert.Equal(t, "fixture-secret-"+adapter, r.Header.Get("X-Api-Key"))
			_, _ = fmt.Fprintf(w, `{"id":"msg-1","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":"actual reply"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`, model)
			return
		}
		assert.Equal(t, "/chat/completions", r.URL.Path)
		assert.Equal(t, "Bearer fixture-secret-"+adapter, r.Header.Get("Authorization"))
		_, _ = fmt.Fprintf(w, `{"id":"cmpl-1","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"actual reply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`, model)
	}))
	t.Cleanup(p.Close)
	return p
}

func (h *liveChat) cycle(t *testing.T, p *chatRecorder) {
	t.Helper()
	const chat = "chat/completions"
	body := fmt.Sprintf(`{"model_name":%q,"provider":%q,"upstream_url":%q,"upstream_api_key":"fixture-secret-%s","revision":0}`, p.name, p.adapter, p.URL, p.adapter)
	h.manage(t, h.user, "POST", "", body, 403)
	h.manage(t, h.root, "POST", "", strings.Replace(body, p.URL, p.URL+"/other", 1), 422)
	for _, srv := range h.gateways {
		h.call(t, srv, h.token, chat, p.name, 404)
	}
	require.Zero(t, p.hits.Load())
	h.manage(t, h.root, "POST", "", body, 200)
	h.manage(t, h.root, "POST", "", body, 409)
	require.EqualValues(t, 1, p.hits.Load())
	require.Contains(t, h.manage(t, h.root, "GET", "", "", 200), "chat_verified_at")
	for _, srv := range h.gateways {
		require.Contains(t, h.call(t, srv, h.token, "models", "", 200), p.name)
		require.Contains(t, h.call(t, srv, h.token, "models/"+p.name, "", 200), p.adapter)
		h.call(t, srv, h.other, "models/"+p.name, "", 404)
		h.call(t, srv, h.other, chat, p.name, 404)
		require.Contains(t, h.call(t, srv, h.token, chat, p.name, 200), "actual reply")
	}
	require.EqualValues(t, 3, p.hits.Load())
	h.manage(t, h.root, "DELETE", "/"+p.name+"?revision=1", "", 200)
	changed := time.Now()
	for _, srv := range h.gateways {
		h.call(t, srv, h.token, chat, p.name, 404)
		require.NotContains(t, h.call(t, srv, h.token, "models", "", 200), p.name)
		h.call(t, srv, h.token, "models/"+p.name, "", 404)
	}
	t.Logf("%s first requests and catalog refused on both gateways after %v", p.adapter, time.Since(changed))
	require.EqualValues(t, 3, p.hits.Load())
	h.manage(t, h.root, "POST", "", strings.Replace(body, `"revision":0`, `"revision":2`, 1), 200)
	require.Contains(t, h.call(t, h.gateways[0], h.token, chat, p.name, 200), "actual reply")
	require.EqualValues(t, 5, p.hits.Load())
	endpoint := p.URL + "/retargeted"
	_, err := h.store.UpdateOrgCustomModel(context.Background(), h.org, p.name, adminstore.OrgCustomModelParams{UpstreamURL: &endpoint})
	require.NoError(t, err)
	require.NotContains(t, h.manage(t, h.root, "GET", "", "", 200), "chat_verified_at")
	h.call(t, h.gateways[1], h.token, chat, p.name, 404)
	require.EqualValues(t, 5, p.hits.Load())
}

func TestVerifiedChatTwoRunningGateways_Integration(t *testing.T) {
	zai := recordChat(t, "glm-5.4", "zai-coding")
	second := recordChat(t, "novel-text-2091", "anthropic")
	h := newLiveChat(t, zai.URL, second.URL)
	h.cycle(t, zai)
	h.cycle(t, second)
}
