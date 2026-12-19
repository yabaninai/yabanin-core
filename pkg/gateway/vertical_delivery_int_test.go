package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/auth"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/guardhooks"
)

const (
	verticalOrgA              = "ab12cd34-1111-4111-8111-111111111111"
	verticalOrgB              = "22222222-2222-4222-8222-222222222222"
	verticalShippedAssignment = verticalOrgA + "=legal_privilege@3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424"
)

type verticalChat struct {
	Model    string              `json:"model"`
	Messages []map[string]string `json:"messages"`
	Stream   bool                `json:"stream"`
}

func verticalPrompt(system, user string, stream bool) verticalChat {
	return verticalChat{
		Model: "gpt-4o-mini",
		Messages: []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		Stream: stream,
	}
}

type verticalDelivery struct {
	server   *httptest.Server
	received rt04Capture
}

func (d *verticalDelivery) upstream(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	d.received.add(string(body))
	var chat verticalChat
	if err != nil || json.Unmarshal(body, &chat) != nil {
		http.Error(w, "invalid provider request", http.StatusBadRequest)
		return
	}
	if chat.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"c1","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(completeResp("gpt-4o-mini"))
}

func startVerticalDelivery(t *testing.T, assignment string) *verticalDelivery {
	t.Helper()
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", assignment)
	registry, err := loadVerticalRegistry(config.Gateway{}, true, testLogger())
	require.NoError(t, err)
	require.NotNil(t, registry)

	orgs := map[string]string{
		fmt.Sprintf("%x", sha256.Sum256([]byte("account-a"))):     verticalOrgA,
		fmt.Sprintf("%x", sha256.Sum256([]byte("account-b"))):     verticalOrgB,
		fmt.Sprintf("%x", sha256.Sum256([]byte("account-upper"))): strings.ToUpper(verticalOrgA),
	}
	db := &mockDBForGateway{queryRowFn: func(_ context.Context, _ string, args ...any) pgx.Row {
		if len(args) == 1 {
			if org := orgs[fmt.Sprint(args[0])]; org != "" {
				return &mockRowForGateway{orgID: org}
			}
		}
		return &mockRowForGateway{err: pgx.ErrNoRows}
	}}

	d := &verticalDelivery{}
	up := httptest.NewServer(http.HandlerFunc(d.upstream))
	t.Cleanup(up.Close)
	gw := rt04Gateway(up.URL, guardhooks.ModeRedact, registry)
	gw.cfg.AuthMode = "header"
	gw.auth = NewAuthMiddleware(gw.cfg, auth.NewResolver(db, nil, 300, nil))
	router := chi.NewRouter()
	gw.routes(router)
	d.server = httptest.NewServer(router)
	t.Cleanup(d.server.Close)
	return d
}

func (d *verticalDelivery) post(t *testing.T, account, claimedOrg string, chat verticalChat, status int) string {
	t.Helper()
	body, err := json.Marshal(chat)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.server.URL+"/v1/chat/completions", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+account)
	req.Header.Set("X-Org-Id", claimedOrg)

	before := d.received.count()
	resp, err := d.server.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, status, resp.StatusCode, "response: %s", out)
	if status != http.StatusOK {
		require.Equal(t, before, d.received.count(), "rejected request reached provider")
		require.Contains(t, resp.Header.Get("Content-Type"), "application/json")
		return string(out)
	}
	require.Equal(t, before+1, d.received.count())
	var sent verticalChat
	require.NoError(t, json.Unmarshal([]byte(d.received.last()), &sent))
	require.Equal(t, chat, sent)
	if chat.Stream {
		require.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
		require.Contains(t, string(out), `"content":"ok"`)
		require.Contains(t, string(out), "data: [DONE]")
	} else {
		require.JSONEq(t, `{"id":"c1","object":"chat.completion","model":"gpt-4o-mini",
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, string(out))
	}
	return string(out)
}

func (d *verticalDelivery) deny(t *testing.T, account string, chat verticalChat) {
	t.Helper()
	body := d.post(t, account, verticalOrgB, chat, http.StatusForbidden)
	require.JSONEq(t, `{"error":{"type":"permission_denied_error","message":"compliance check failed"}}`, body)
}

func TestVerticalDeliveryTenantScope_Integration(t *testing.T) {
	verticalTestEnv(t)
	d := startVerticalDelivery(t, verticalShippedAssignment)
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			privileged := verticalPrompt("Review", "Summarize ATTORNEY-CLIENT notes", stream)
			d.deny(t, "account-a", privileged)
			d.deny(t, "account-upper", privileged)
			d.deny(t, "account-a", verticalPrompt("Confidential legal advice", "Summarize notes", stream))
			d.post(t, "account-b", verticalOrgA, privileged, http.StatusOK)
			neutral := verticalPrompt("Review", "Summarize notes", stream)
			d.post(t, "account-a", verticalOrgB, neutral, http.StatusOK)
			d.post(t, "account-upper", verticalOrgB, neutral, http.StatusOK)
			d.post(t, "unknown", verticalOrgA, privileged, http.StatusUnauthorized)
		})
	}
}

func TestVerticalDeliveryProfileRestart_Integration(t *testing.T) {
	dir := verticalTestEnv(t)
	old := verticalPrompt("Review", "Attorney-client notes", false)
	next := verticalPrompt("Review", "Project Lighthouse notes", false)
	t.Run("inactive", func(t *testing.T) {
		startVerticalDelivery(t, "").post(t, "account-a", verticalOrgB, old, http.StatusOK)
	})
	t.Run("shipped", func(t *testing.T) {
		original := startVerticalDelivery(t, verticalShippedAssignment)
		original.deny(t, "account-a", old)
		original.post(t, "account-a", verticalOrgB, next, http.StatusOK)
	})

	data := verticalAsset(t, dir, legalID)
	revised := bytes.Replace(data, []byte(`"attorney-client"`), []byte(`"project lighthouse"`), 1)
	require.NotEqual(t, data, revised)
	revised = bytes.Replace(revised, []byte(`"pack_version": "1"`), []byte(`"pack_version": "2"`), 1)
	require.Contains(t, string(revised), `"pack_version": "2"`)
	external := t.TempDir()
	writeVerticalAsset(t, external, legalID, revised)
	t.Setenv("YABANIN_VERTICAL_PACK_DIR", external)
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", verticalPin(legalID, revised))

	restarted := startVerticalDelivery(t, fmt.Sprintf("%s=legal_privilege@%x", verticalOrgA, sha256.Sum256(revised)))
	restarted.deny(t, "account-a", next)
	restarted.post(t, "account-a", verticalOrgB, old, http.StatusOK)

	// Replacing the file on disk must not change the running snapshot.
	writeVerticalAsset(t, external, legalID, data)
	restarted.deny(t, "account-a", next)
	restarted.post(t, "account-a", verticalOrgB, old, http.StatusOK)
}
