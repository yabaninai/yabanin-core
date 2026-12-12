package verifiedchat

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProbeCredentialsAndExactModel(t *testing.T) {
	for _, tc := range []struct{ provider, path, header, value string }{
		{"openai", "/v1/chat/completions", "Authorization", "Bearer fixture-secret"},
		{"openai-compat", "/v1/chat/completions", "Authorization", "Bearer fixture-secret"},
		{"zai-coding", "/chat/completions", "Authorization", "Bearer fixture-secret"},
		{"anthropic", "/v1/messages", "X-Api-Key", "fixture-secret"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				assert.Equal(t, tc.path, r.URL.Path)
				assert.Equal(t, "POST", r.Method)
				assert.Equal(t, tc.value, r.Header.Get(tc.header))
				var req struct {
					Model string `json:"model"`
				}
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				assert.Equal(t, "unseen-2050", req.Model)
				if tc.provider == "anthropic" {
					_, _ = io.WriteString(w, `{"id":"msg-1","type":"message","role":"assistant","model":"unseen-2050","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":1}}`)
					return
				}
				_, _ = io.WriteString(w, `{"model":"unseen-2050","choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
			}))
			defer s.Close()
			cfg := config.Gateway{ZAICodingEnabled: true, ZAICodingBaseURL: s.URL, AllowedUpstreams: []string{s.URL}}
			m := adminstore.OrgCustomModel{Provider: tc.provider, UpstreamURL: s.URL, UpstreamAPIKey: "fixture-secret", ModelName: "unseen-2050"}
			require.NoError(t, Probe(context.Background(), cfg, m))
			m.UpstreamURL += "/other"
			require.ErrorIs(t, Probe(context.Background(), cfg, m), ErrDestination)
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestProbeRejectsSubstitutionAndRedirect(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Store(true) }))
	defer other.Close()
	for _, code := range []int{200, 307, 401, 503} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", other.URL)
			w.WriteHeader(code)
			_, _ = io.WriteString(w, `{"model":"other","choices":[{"message":{"role":"assistant","content":"OK"}}]}`)
		}))
		cfg := config.Gateway{AllowedUpstreams: []string{s.URL, other.URL}}
		m := adminstore.OrgCustomModel{Provider: "openai", UpstreamURL: s.URL, UpstreamAPIKey: "fixture-secret", ModelName: "wanted"}
		require.ErrorIs(t, Probe(context.Background(), cfg, m), ErrProbe)
		s.Close()
	}
	require.False(t, leaked.Load())
}

func TestBasicChatRejectsUnverifiedFeatures(t *testing.T) {
	for _, extra := range []string{`,"stream":true`, `,"tools":[]`, `,"reasoning_effort":"high"`, `,"audio":{}`, `,"response_format":{}`} {
		_, ok := BasicChat([]byte(`{"model":"a","messages":[{"role":"user","content":"Hello"}]` + extra + `}`))
		require.False(t, ok)
	}
	for _, body := range []string{
		`{"model":"auto","messages":[{"role":"user","content":"test"}]}`,
		`{"model":"a","messages":[{"role":"tool","content":"test"}]}`,
		`{"model":"a","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`,
		`{"model":"a","messages":[{"role":"user","content":"ok"}]}{}`,
	} {
		_, ok := BasicChat([]byte(body))
		require.False(t, ok)
	}
	raw, ok := BasicChat([]byte(`{"model":"old","model":"new","messages":[{"role":"user","content":"ok"}],"stream":false}`))
	require.True(t, ok)
	require.JSONEq(t, `{"model":"new","messages":[{"role":"user","content":"ok"}]}`, string(raw))
}
