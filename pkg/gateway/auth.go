package cli

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/reireirei/yabanin/pkg/auth"

	"github.com/reireirei/yabanin/pkg/config"
	apierrors "github.com/reireirei/yabanin/pkg/errors"
	"github.com/reireirei/yabanin/pkg/labels"
)

func (gw *gateway) authMiddlewareFunc(next http.Handler) http.Handler {
	return gw.auth.ServeHTTP(next)
}

// AuthMiddleware implements http.Handler for token-based auth.
type AuthMiddleware struct {
	mode        string
	apiKey      string
	fallbackKey string
	resolver    *auth.Resolver
	// lastUsed optionally records api_keys.last_used_at asynchronously
	// (). Nil = feature off. Touch is throttled and non-blocking, so
	// the hot path never waits on the database for it.
	lastUsed *auth.LastUsedTracker
	// accounts without static keys). Nil = feature off; the legacy API-key
	// path below is then bit-for-bit unchanged.
	jwt *JWTAuthenticator
}

// NewAuthMiddleware creates an auth middleware handler.
func NewAuthMiddleware(cfg config.Gateway, resolver *auth.Resolver) *AuthMiddleware {
	return &AuthMiddleware{
		mode:        cfg.AuthMode,
		apiKey:      cfg.APIKey,
		fallbackKey: cfg.FallbackKey,
		resolver:    resolver,
	}
}

// SetLastUsedTracker installs the last-used tracker before the middleware starts serving.
func (a *AuthMiddleware) SetLastUsedTracker(t *auth.LastUsedTracker) {
	a.lastUsed = t
}

// SetJWTAuthenticator installs the authenticator before the middleware starts serving; nil disables the JWT path.
func (a *AuthMiddleware) SetJWTAuthenticator(j *JWTAuthenticator) {
	a.jwt = j
}

func (a *AuthMiddleware) ServeHTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("X-Org-Id")
		r.Header.Del("X-API-Key-Id")
		r.Header.Del("X-Team-Id")
		// MCP-03: X-Agent-Id is set ONLY from the resolved yag_ principal
		// below (G1). A client-supplied copy must not survive — otherwise a
		// regular api_key could claim an agent identity and pass the
		// agent-only MCP tool-call gate (or spoof agent attribution).
		r.Header.Del("X-Agent-Id")
		// RM-44: X-User-Id is set only from the resolved personal key. A
		// client-supplied value must not attribute spend to another user.
		r.Header.Del("X-User-Id")
		// AT-14: X-Session-Key-Id is set only from a resolved ybs_ key.
		r.Header.Del("X-Session-Key-Id")

		authHeader := canonicalAuthorization(r.Header)
		if authHeader == "" {
			apierrors.Write(w, http.StatusUnauthorized, apierrors.ErrorCodeAuthentication,
				"missing or invalid Authorization header")
			return
		}

		token := bearerToken(authHeader)

		// optional JWT path. Recognition is by FORM only (three base64url
		// segments plus a kid JOSE header) and only while the JWT path is
		// wired — see tokenLooksLikeJWT for the collision contract. Gateway
		// API keys (yag_/ypk_/ybs_ + hex) never contain dots, so no real key
		// is ever mistaken for a JWT; conversely a JWT-shaped token never
		// falls through to the resolver (no legacy fallback for JWTs).
		// With jwt == nil this is one nil check: bit-for-bit legacy behavior.
		if a.jwt != nil && tokenLooksLikeJWT(token) {
			a.serveJWT(w, r, next, token)
			return
		}

		valid := a.matchesStaticKey(token)
		if a.mode == "strict" && !valid {
			apierrors.Write(w, http.StatusUnauthorized, apierrors.ErrorCodeAuthentication, "invalid API key")
			return
		}

		r, ok := a.resolveAPIKey(w, r, token)
		if !ok {
			return
		}

		if !valid && r.Header.Get("X-Org-Id") == "" {
			apierrors.Write(w, http.StatusUnauthorized, apierrors.ErrorCodeAuthentication,
				"invalid API key")
			return
		}

		next.ServeHTTP(w, r)
	})
}

// Authorization takes precedence over Claude Code's x-api-key, which is
// removed even when it is not used.
func canonicalAuthorization(headers http.Header) string {
	authHeader := headers.Get("Authorization")
	if key := headers.Get("x-api-key"); authHeader == "" && key != "" {
		authHeader = "Bearer " + key
		headers.Set("Authorization", authHeader)
	}
	headers.Del("x-api-key")
	return authHeader
}

func bearerToken(authHeader string) string {
	if token, ok := strings.CutPrefix(authHeader, "Bearer "); ok {
		return token
	}
	return strings.TrimPrefix(authHeader, "bearer ")
}

func (a *AuthMiddleware) matchesStaticKey(token string) bool {
	return (a.apiKey != "" && subtle.ConstantTimeCompare([]byte(token), []byte(a.apiKey)) == 1) ||
		(a.fallbackKey != "" && subtle.ConstantTimeCompare([]byte(token), []byte(a.fallbackKey)) == 1)
}

func (a *AuthMiddleware) resolveAPIKey(w http.ResponseWriter, r *http.Request, token string) (*http.Request, bool) {
	if a.resolver == nil || token == "" || r.Header.Get("X-Org-Id") != "" {
		return r, true
	}
	res, err := a.resolver.Resolve(r.Context(), token)
	switch {
	case errors.Is(err, auth.ErrKeyExpired):
		apierrors.WriteWithCode(w, http.StatusUnauthorized, apierrors.ErrorCodeAuthentication,
			"API key has expired", apierrors.CodeKeyExpired)
		return r, false
	case err != nil:
		apierrors.Write(w, http.StatusUnauthorized, apierrors.ErrorCodeAuthentication, "org resolution failed")
		return r, false
	case res == nil || res.OrgID == "":
		return r, true
	}
	return a.withResolvedIdentity(r, res), true
}

func (a *AuthMiddleware) withResolvedIdentity(r *http.Request, res *auth.ResolveResult) *http.Request {
	r.Header.Set("X-Org-Id", res.OrgID)
	r.Header.Set("X-API-Key-Id", res.APIKeyID)
	// Sessions keep the parent key fresh; agent principals have no api_keys row.
	if res.APIKeyID != "" {
		a.lastUsed.Touch(res.APIKeyID)
	}
	for _, identity := range []struct{ header, value string }{
		{"X-Team-Id", res.TeamID}, {"X-Agent-Id", res.AgentID},
		{"X-User-Id", res.UserID}, {"X-Session-Key-Id", res.SessionKeyID},
	} {
		if identity.value != "" {
			r.Header.Set(identity.header, identity.value)
		}
	}
	sources := []labels.Source{{Name: "key", Labels: res.Labels, Locked: res.LabelsLocked}}
	if res.SessionKeyID != "" {
		sources = append(sources, labels.Source{Name: "session", Labels: res.SessionLabels, Locked: res.SessionLabelsLocked})
	}
	ctx := withPrincipalLabelSources(r.Context(), sources)
	return r.WithContext(withPrincipal(ctx, principal{
		APIKeyID:          res.APIKeyID,
		AgentID:           res.AgentID,
		CanMintSessions:   res.CanMintSessions,
		CanReadUsage:      res.CanReadUsage,
		SessionKeyID:      res.SessionKeyID,
		SessionMaxTokens:  res.SessionMaxTokens,
		SessionMaxCostUSD: res.SessionMaxCostUSD,
		SessionExpiresAt:  res.SessionExpiresAt,
		KeyExpiresAt:      res.KeyExpiresAt,
	}))
}
