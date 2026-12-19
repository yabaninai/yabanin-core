package run

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/verifiedchat"
)

func TestAdminServerVerifiedChatInvalidConfig(t *testing.T) {
	pinAdminStartupEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("YABANIN_CONFIG", "selected.yaml")
	t.Setenv("YABANIN_VERIFIED_CHAT_ONLY", "true")
	require.NoError(t, os.WriteFile("config.yaml", []byte("gateway: {}"), 0o600))
	require.ErrorContains(t, AdminServer(t.Context()), "verified chat")

	require.NoError(t, os.WriteFile("selected.yaml", []byte("gateway: {allowed_upstreams: not-a-list}"), 0o600))
	err := AdminServer(t.Context())
	require.ErrorContains(t, err, "verified chat")
	require.NotContains(t, err.Error(), "not-a-list")

	require.NoError(t, os.WriteFile("selected.yaml", []byte("gateway: {verified_chat_only: false}"), 0o600))
	require.ErrorContains(t, AdminServer(t.Context()), "disables verified chat")

	t.Setenv("YABANIN_VERIFIED_CHAT_ONLY", "false")
	require.EqualError(t, AdminServer(t.Context()), "admin: YABANIN_PG_URI is required")
}

func TestAdminVerifiedChatSelectedDestinations(t *testing.T) {
	pinAdminStartupEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("YABANIN_CONFIG", "selected.yaml")
	t.Setenv("YABANIN_VERIFIED_CHAT_ONLY", "true")
	t.Setenv("YABANIN_PROVIDER_ADDR", "https://default.example")
	t.Setenv("YABANIN_MCP_ALLOWED_UPSTREAMS", "env.example")
	t.Setenv("YABANIN_ADMIN_LISTEN", ":8086")
	t.Setenv("YABANIN_GATEWAY_TRUSTED_PROXIES", "192.0.2.1")
	t.Setenv("YABANIN_ZAI_CODING_ENABLED", "false")
	require.NoError(t, os.WriteFile("config.yaml", []byte("gateway: {allowed_upstreams: [https://local.example]}"), 0o600))
	require.NoError(t, os.WriteFile("selected.yaml", []byte(`
gateway:
  allowed_upstreams: [https://first.example, https://second.example/v1, https://third.example/v1/*]
  trusted_proxies: [192.0.2.2]
  mcp_allowed_upstreams: [file.example]
  zai_coding_enabled: true
admin:
  listen_address: ':9086'
`), 0o600))

	cfg, err := adminLoadConfig()
	require.NoError(t, err)
	require.True(t, cfg.Gateway.VerifiedChatOnly)
	require.True(t, verifiedchat.Allowed(cfg.Gateway, "openai", "https://first.example"))
	require.True(t, verifiedchat.Allowed(cfg.Gateway, "openai-compat", "https://second.example/v1"))
	require.False(t, verifiedchat.Allowed(cfg.Gateway, "openai-compat", "https://second.example"))
	require.True(t, verifiedchat.Allowed(cfg.Gateway, "openai", "https://third.example/v1/*"))
	require.False(t, verifiedchat.Allowed(cfg.Gateway, "openai", "https://third.example/v1/other"))
	require.False(t, verifiedchat.Allowed(cfg.Gateway, "openai", "https://default.example"))
	require.False(t, verifiedchat.Allowed(cfg.Gateway, "openai", "https://local.example"))
	require.Equal(t, []string{"env.example"}, cfg.Gateway.MCPAllowedUpstreams)
	require.Equal(t, []string{"192.0.2.1"}, cfg.Gateway.TrustedProxies)
	require.False(t, cfg.Gateway.ZAICodingEnabled)
	require.Equal(t, ":8086", cfg.Admin.ListenAddr)
}

func TestAdminVerifiedChatInvalidLocalDestinations(t *testing.T) {
	pinAdminStartupEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("YABANIN_CONFIG", "")
	t.Setenv("YABANIN_VERIFIED_CHAT_ONLY", "true")
	require.NoError(t, os.Symlink("missing.yaml", "config.yaml"))
	require.ErrorContains(t, AdminServer(t.Context()), "verified chat configuration")
	require.NoError(t, os.Remove("config.yaml"))

	for _, invalid := range []string{
		"not-a-url", " https://other.example", "https://*.example.org",
		"https://other.example/v1#", "https://other.example/v1?",
	} {
		data := "gateway: {allowed_upstreams: [https://first.example, '" + invalid + "']}"
		require.NoError(t, os.WriteFile("config.yaml", []byte(data), 0o600))
		require.EqualError(t, AdminServer(t.Context()), "admin: invalid verified chat upstream URL")
	}
}

func TestAdminVerifiedChatFallback(t *testing.T) {
	pinAdminStartupEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("YABANIN_CONFIG", "")
	t.Setenv("YABANIN_PROVIDER_ADDR", "https://env.example")
	t.Setenv("YABANIN_VERIFIED_CHAT_ONLY", "true")
	cfg, err := adminLoadConfig()
	require.NoError(t, err)
	require.True(t, verifiedchat.Allowed(cfg.Gateway, "anthropic", "https://env.example"))
	require.False(t, verifiedchat.Allowed(cfg.Gateway, "anthropic", "https://file.example"))

	require.NoError(t, os.WriteFile("config.yaml", []byte(`
gateway:
  verified_chat_only: true
  provider: https://file.example
  allowed_upstreams: []
`), 0o600))
	cfg, err = adminLoadConfig()
	require.NoError(t, err)
	require.True(t, verifiedchat.Allowed(cfg.Gateway, "anthropic", "https://file.example"))
	require.False(t, verifiedchat.Allowed(cfg.Gateway, "anthropic", "https://env.example"))

	t.Setenv("YABANIN_VERIFIED_CHAT_ONLY", "false")
	cfg, err = adminLoadConfig()
	require.NoError(t, err)
	require.False(t, cfg.Gateway.VerifiedChatOnly)
	require.Equal(t, "https://env.example", cfg.Gateway.Provider)
}

func TestAdminServerVerifiedChatInvalidFallback(t *testing.T) {
	for _, source := range []string{"environment", "selected.yaml", "config.yaml"} {
		t.Run(source, func(t *testing.T) {
			pinAdminStartupEnv(t)
			t.Chdir(t.TempDir())
			t.Setenv("YABANIN_CONFIG", "")
			t.Setenv("YABANIN_VERIFIED_CHAT_ONLY", "true")
			t.Setenv("YABANIN_PROVIDER_ADDR", "https://valid.example")
			if source == "selected.yaml" {
				t.Setenv("YABANIN_CONFIG", source)
			}
			for _, invalid := range []string{
				"localhost:8081",
				"https://*.example.org",
				" https://other.example",
				"http://other.example",
				"https://other.example?bad=value",
				"https://other.example/v1?",
				"https://other.example/v1#",
			} {
				if source == "environment" {
					t.Setenv("YABANIN_PROVIDER_ADDR", invalid)
				} else {
					data := "gateway: {provider: '" + invalid + "', allowed_upstreams: []}"
					require.NoError(t, os.WriteFile(source, []byte(data), 0o600))
				}
				require.EqualError(t, AdminServer(t.Context()), "admin: invalid verified chat upstream URL")
			}
		})
	}
}

func TestAdminServerVerifiedChatFallbackPrecedence(t *testing.T) {
	pinAdminStartupEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("YABANIN_CONFIG", "")
	t.Setenv("YABANIN_VERIFIED_CHAT_ONLY", "true")
	t.Setenv("YABANIN_PROVIDER_ADDR", "http://127.0.0.1:8081")
	require.EqualError(t, AdminServer(t.Context()), "admin: YABANIN_PG_URI is required")
	t.Setenv("YABANIN_PROVIDER_ADDR", "https://other.example/v1%3F%23")
	require.EqualError(t, AdminServer(t.Context()), "admin: YABANIN_PG_URI is required")

	t.Setenv("YABANIN_PROVIDER_ADDR", "localhost:8081")
	require.NoError(t, os.WriteFile("config.yaml", []byte("gateway: {provider: https://file.example}"), 0o600))
	require.EqualError(t, AdminServer(t.Context()), "admin: YABANIN_PG_URI is required")

	data := "gateway: {allowed_upstreams: [https://listed.example]}"
	require.NoError(t, os.WriteFile("config.yaml", []byte(data), 0o600))
	require.EqualError(t, AdminServer(t.Context()), "admin: YABANIN_PG_URI is required")

	require.NoError(t, os.Remove("config.yaml"))
	t.Setenv("YABANIN_VERIFIED_CHAT_ONLY", "false")
	require.EqualError(t, AdminServer(t.Context()), "admin: YABANIN_PG_URI is required")
}
