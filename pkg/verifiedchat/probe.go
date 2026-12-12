// Package verifiedchat binds a basic chat capability to an exact
// organization, provider, endpoint, model and credential revision.
package verifiedchat

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/reireirei/yabanin/pkg/upstream"
)

// Allowed checks exact configured URLs before constructing an authenticated
// request. A host match alone would also approve unrelated ports and paths.
func Allowed(cfg config.Gateway, adapter, endpoint string) bool {
	if !secureEndpoint(endpoint) {
		return false
	}
	switch adapter {
	case "zai-coding":
		pin := provider.ZAICodingEndpoint(cfg.ZAICodingBaseURL)
		return cfg.ZAICodingEnabled && endpoint == pin && pin == provider.PinZAICodingBaseURL(pin)
	case "openai", "openai-compat", "anthropic":
		if len(cfg.AllowedUpstreams) == 0 {
			return endpoint == cfg.Provider
		}
		return slices.Contains(cfg.AllowedUpstreams, endpoint)
	default:
		return false
	}
}

func secureEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())
}

var (
	// ErrDestination rejects invalid names, credentials or destinations before sending.
	ErrDestination = errors.New("verified chat destination not approved")
	// ErrProbe does not expose the upstream error body.
	ErrProbe = errors.New("provider did not confirm the requested chat model")
)

// Probe never includes an upstream error body or credential in its error.
func Probe(ctx context.Context, cfg config.Gateway, m adminstore.OrgCustomModel) error {
	if !Allowed(cfg, m.Provider, m.UpstreamURL) || !ValidName(m.ModelName) || m.UpstreamAPIKey == "" {
		return ErrDestination
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	pool := upstream.NewPinnedPool(upstream.Options{AllowedUpstreams: []string{m.UpstreamURL}})
	defer pool.Close()
	client, err := pool.Get(m.UpstreamURL, m.Provider)
	if err != nil {
		return ErrDestination
	}
	model, err := json.Marshal(m.ModelName)
	if err != nil {
		return ErrProbe
	}
	body := []byte(`{"model":` + string(model) + `,"messages":[{"role":"user","content":"Reply OK"}],"max_tokens":16}`)
	reply, err := client.ForwardJSON(ctx, body, m.ModelName, m.UpstreamAPIKey)
	if err != nil || !confirmed(reply, m.ModelName) {
		return ErrProbe
	}
	return nil
}

// ValidName excludes reserved routing words and wildcard alias definitions.
func ValidName(name string) bool {
	return adminstore.ValidModelAlias(name) && name != "auto" && !strings.ContainsAny(name, "*/") && name != "." && name != ".."
}

func confirmed(reply []byte, want string) bool {
	var out struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(reply, &out) != nil || out.Model != want || len(out.Choices) != 1 {
		return false
	}
	msg := out.Choices[0].Message
	return msg.Role == "assistant" && strings.TrimSpace(msg.Content) != ""
}
