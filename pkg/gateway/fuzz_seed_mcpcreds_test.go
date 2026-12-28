package cli

// The provider transport records forms synchronously: a refused grant, a failed
// exchange and a local revoke can be distinguished without opening a socket.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/mcpagg"
	"github.com/reireirei/yabanin/pkg/ssrf"
	"github.com/stretchr/testify/require"
)

func seedMcpCredsConfig(seedMcpCredsAgent string) string {
	return `{"client_id":"app","client_secret":"` + seedMcpCredsAgent + `","auth_url":"https://idp.invalid/auth?tenant=one","token_url":"https://idp.invalid/token","revocation_endpoint":"https://idp.invalid/revoke","redirect_uri":"https://gw.invalid/cb","scopes":"read write"}`
}

type seedMcpCredsProvider struct {
	seedMcpCredsStatus int
	seedMcpCredsBody   string
	seedMcpCredsForms  []url.Values
	seedMcpCredsPaths  []string
}

func (p *seedMcpCredsProvider) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	p.seedMcpCredsForms = append(p.seedMcpCredsForms, r.PostForm)
	p.seedMcpCredsPaths = append(p.seedMcpCredsPaths, r.URL.Path)
	if p.seedMcpCredsStatus == 0 {
		return nil, io.ErrClosedPipe
	}
	var seedMcpCredsReader io.Reader = strings.NewReader(p.seedMcpCredsBody)
	if p.seedMcpCredsBody == "broken stream" {
		seedMcpCredsReader = fuzzFailingReader{}
	}
	return &http.Response{StatusCode: p.seedMcpCredsStatus, Body: io.NopCloser(seedMcpCredsReader), Header: make(http.Header)}, nil
}

type seedMcpCredsFixture struct {
	*mcpCredsSource
	*fakeMCPCredsStore
	*seedMcpCredsProvider
	*captureLog
	seedMcpCredsAgent string
}

type seedMcpCredsExpiryStore struct{ *fakeMCPCredsStore }

func (s seedMcpCredsExpiryStore) UpdateMCPUserOAuthTokens(seedMcpCredsCtx context.Context, seedMcpCredsOrg, seedMcpCredsServer, seedMcpCredsAgent, seedMcpCredsPayload string, seedMcpCredsExpiry *time.Time) (adminstore.MCPUserCredential, error) {
	seedMcpCredsRow, seedMcpCredsErr := s.fakeMCPCredsStore.UpdateMCPUserOAuthTokens(seedMcpCredsCtx, seedMcpCredsOrg, seedMcpCredsServer, seedMcpCredsAgent, seedMcpCredsPayload, seedMcpCredsExpiry)
	if seedMcpCredsErr != nil {
		return seedMcpCredsRow, seedMcpCredsErr
	}
	s.userRow.ExpiresAt = seedMcpCredsExpiry
	return s.userRow, nil
}

func seedMcpCredsNew(seedMcpCredsID uint16) *seedMcpCredsFixture {
	seedMcpCredsAgent := "agent-" + strconv.Itoa(int(seedMcpCredsID))
	seedMcpCredsStore := &fakeMCPCredsStore{
		userOK: true, userKind: "oauth", userSecret: `{"access_token":"old","refresh_token":"continuation"}`,
		srvOK: true, srvKind: "oauth", srvSecret: seedMcpCredsConfig(seedMcpCredsAgent),
		userRow: adminstore.MCPUserCredential{ServerName: "docs", AgentKeyID: seedMcpCredsAgent, SecretLast4: "last"},
	}
	seedMcpCredsHTTP := &seedMcpCredsProvider{seedMcpCredsStatus: 200, seedMcpCredsBody: `{"access_token":"new","expires_in":60}`}
	seedMcpCredsLog := &captureLog{}
	seedMcpCredsSrc := newMCPCredsSource(mcpCredsSourceConfig{
		Store: seedMcpCredsStore, HTTPClient: &http.Client{Transport: seedMcpCredsHTTP},
		Now:   func() time.Time { return time.Unix(100, 0).UTC() },
		Allow: func(context.Context, string) error { return nil }, Log: slog.New(seedMcpCredsLog),
	})
	return &seedMcpCredsFixture{seedMcpCredsSrc, seedMcpCredsStore, seedMcpCredsHTTP, seedMcpCredsLog, seedMcpCredsAgent}
}

type seedMcpCredsPosture func(*testing.T, *seedMcpCredsFixture)

func seedMcpCredsReplay(f *fuzzSeedRegistrar, seedMcpCredsTable []seedMcpCredsPosture) {
	f.Helper()
	for seedMcpCredsIndex := range seedMcpCredsTable {
		f.Add(byte(seedMcpCredsIndex), uint16(37))
	}
	f.Fuzz(func(t *testing.T, seedMcpCredsSel byte, seedMcpCredsID uint16) {
		t.Helper()
		seedMcpCredsTable[int(seedMcpCredsSel)%len(seedMcpCredsTable)](t, seedMcpCredsNew(seedMcpCredsID))
	})
}

// fuzzSeedMcpCredsResolution checks the scope, freshness and failure polarity of a resolution.
func fuzzSeedMcpCredsResolution(f *fuzzSeedRegistrar) {
	seedMcpCredsReplay(f, []seedMcpCredsPosture{
		seedMcpCredsNegative, seedMcpCredsRotation, seedMcpCredsVersionOutage, seedMcpCredsVersions, seedMcpCredsNoStore,
		seedMcpCredsMode("service", false, true, "service"),
		seedMcpCredsMode("service", true, false, ""),
		seedMcpCredsMode("delegated", true, true, "old"),
		seedMcpCredsMode("delegated", false, true, ""),
		seedMcpCredsMode(mcpagg.CredModeAuto, false, true, "service"),
		seedMcpCredsLookupError("mode"), seedMcpCredsLookupError("auto"), seedMcpCredsLookupError("delegated"),
		seedMcpCredsHeaderList,
		seedMcpCredsBadHeaders("headers", "{", "decode mcp headers"),
		seedMcpCredsBadHeaders("headers", `{"X":[false,""]}`, "no usable values"),
		seedMcpCredsBadHeaders("oauth", "[", "decode mcp oauth"),
		seedMcpCredsBadHeaders("oauth", "{}", "no access token"),
		seedMcpCredsBadHeaders("other", "{}", "unknown mcp credential kind"),
	})
}

func (s *seedMcpCredsFixture) seedMcpCredsResolve(t *testing.T, seedMcpCredsKind string) map[string][]string {
	t.Helper()
	seedMcpCredsHeaders, seedMcpCredsGot, err := s.AuthHeaders(t.Context(), "org", "docs", s.seedMcpCredsAgent)
	require.NoError(t, err)
	require.Equal(t, seedMcpCredsKind, seedMcpCredsGot)
	return seedMcpCredsHeaders
}

func seedMcpCredsNegative(t *testing.T, s *seedMcpCredsFixture) {
	t.Helper()
	s.userSecret = "{"
	require.Nil(t, s.seedMcpCredsResolve(t, mcpagg.CredKindNone))
	s.userSecret = `{"access_token":"restored"}`
	require.Nil(t, s.seedMcpCredsResolve(t, mcpagg.CredKindNone))
	s.now = func() time.Time { return time.Unix(130, 0) }
	require.Equal(t, []string{"Bearer restored"}, s.seedMcpCredsResolve(t, "oauth")["Authorization"])
}

func seedMcpCredsRotation(t *testing.T, s *seedMcpCredsFixture) {
	t.Helper()
	s.versions = &stubMCPCredsVersions{versions: map[string]int64{"org": 1}}
	require.Equal(t, []string{"Bearer old"}, s.seedMcpCredsResolve(t, "oauth")["Authorization"])
	s.userSecret = `{"access_token":"rotated"}`
	require.Equal(t, []string{"Bearer rotated"}, s.seedMcpCredsResolve(t, "oauth")["Authorization"])
	require.NoError(t, s.versions.SetMCPCredsVersion(t.Context(), "org", 2))
	_, seedMcpCredsFresh := s.cachedDecision(t.Context(), "org", "docs", s.seedMcpCredsAgent)
	require.False(t, seedMcpCredsFresh)
}

func seedMcpCredsVersionOutage(t *testing.T, s *seedMcpCredsFixture) {
	t.Helper()
	s.versions = NewMCPCredsVersionStore(rt06AffinityRedis{}, nil)
	require.Equal(t, []string{"Bearer old"}, s.seedMcpCredsResolve(t, "oauth")["Authorization"])
	require.Contains(t, s.String(), "probe degrades to TTL")
	_, err := s.SubmitUserHeaders(t.Context(), "org", "docs", s.seedMcpCredsAgent, `{"X":"rotated"}`, "")
	require.NoError(t, err)
	require.Contains(t, s.String(), "version bump failed")
	require.Equal(t, []string{"rotated"}, s.seedMcpCredsResolve(t, "headers")["X"])
}

func seedMcpCredsVersions(t *testing.T, s *seedMcpCredsFixture) {
	t.Helper()
	seedMcpCredsRedis := &stubMCPRedis{values: map[string]string{}}
	seedMcpCredsV := NewMCPCredsVersionStore(seedMcpCredsRedis, nil)
	seedMcpCredsN, err := seedMcpCredsV.GetMCPCredsVersion(t.Context(), s.seedMcpCredsAgent)
	require.NoError(t, err)
	require.Zero(t, seedMcpCredsN)
	require.NoError(t, seedMcpCredsV.SetMCPCredsVersion(t.Context(), s.seedMcpCredsAgent, 739))
	seedMcpCredsKey := "mcpcreds:ver:" + s.seedMcpCredsAgent
	require.Equal(t, "739", seedMcpCredsRedis.values[seedMcpCredsKey])
	seedMcpCredsN, err = seedMcpCredsV.GetMCPCredsVersion(t.Context(), s.seedMcpCredsAgent)
	require.NoError(t, err)
	require.Equal(t, int64(739), seedMcpCredsN)
	seedMcpCredsRedis.values[seedMcpCredsKey] = "1.5"
	_, err = seedMcpCredsV.GetMCPCredsVersion(t.Context(), s.seedMcpCredsAgent)
	require.ErrorContains(t, err, "parse mcp creds version")
}

func seedMcpCredsNoStore(t *testing.T, s *seedMcpCredsFixture) {
	t.Helper()
	seedMcpCredsSrc := newMCPCredsSource(mcpCredsSourceConfig{})
	seedMcpCredsHeaders, seedMcpCredsKind, err := seedMcpCredsSrc.AuthHeaders(t.Context(), "org", "docs", s.seedMcpCredsAgent)
	require.ErrorContains(t, err, "store is not available")
	require.Nil(t, seedMcpCredsHeaders)
	require.Equal(t, mcpagg.CredKindNone, seedMcpCredsKind)
	_, seedMcpCredsRetry, err := seedMcpCredsSrc.OnUpstreamUnauthorized(t.Context(), "org", "docs", s.seedMcpCredsAgent, "oauth")
	require.ErrorContains(t, err, "store is not available")
	require.False(t, seedMcpCredsRetry)
}

func seedMcpCredsMode(seedMcpCredsModeName string, seedMcpCredsUser, seedMcpCredsServer bool, seedMcpCredsWant string) seedMcpCredsPosture {
	return func(t *testing.T, s *seedMcpCredsFixture) {
		t.Helper()
		s.srvMode = seedMcpCredsModeName
		s.userOK = seedMcpCredsUser
		s.srvOK = seedMcpCredsServer
		s.srvSecret = `{"access_token":"service"}`
		if seedMcpCredsWant == "" {
			require.Nil(t, s.seedMcpCredsResolve(t, mcpagg.CredKindNone))
			return
		}
		require.Equal(t, []string{"Bearer " + seedMcpCredsWant}, s.seedMcpCredsResolve(t, "oauth")["Authorization"])
		if seedMcpCredsWant == "service" {
			_, seedMcpCredsRetry, err := s.OnUpstreamUnauthorized(t.Context(), "org", "docs", s.seedMcpCredsAgent, "oauth")
			require.NoError(t, err)
			require.False(t, seedMcpCredsRetry)
			require.Empty(t, s.statuses)
			require.Empty(t, s.seedMcpCredsForms)
		}
	}
}

func seedMcpCredsLookupError(seedMcpCredsLayer string) seedMcpCredsPosture {
	return func(t *testing.T, s *seedMcpCredsFixture) {
		t.Helper()
		s.srvMode = seedMcpCredsLayer
		if seedMcpCredsLayer == "mode" {
			s.modeErr = io.ErrUnexpectedEOF
		} else {
			s.store = &failingOnceStore{s.fakeMCPCredsStore, func() error { return io.ErrUnexpectedEOF }}
		}
		seedMcpCredsHeaders, seedMcpCredsKind, err := s.AuthHeaders(t.Context(), "org", "docs", s.seedMcpCredsAgent)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.Nil(t, seedMcpCredsHeaders)
		require.Equal(t, mcpagg.CredKindNone, seedMcpCredsKind)
		s.modeErr = nil
		s.store = s.fakeMCPCredsStore
		require.Equal(t, []string{"Bearer old"}, s.seedMcpCredsResolve(t, "oauth")["Authorization"])
	}
}

func seedMcpCredsHeaderList(t *testing.T, s *seedMcpCredsFixture) {
	t.Helper()
	s.userKind = "headers"
	s.userSecret = `{"Agent":"` + s.seedMcpCredsAgent + `","Group":["a",false,"","b"]}`
	require.Equal(t, map[string][]string{"Agent": {s.seedMcpCredsAgent}, "Group": {"a", "b"}}, s.seedMcpCredsResolve(t, "headers"))
}

func seedMcpCredsBadHeaders(seedMcpCredsKind, seedMcpCredsPayload, seedMcpCredsWhy string) seedMcpCredsPosture {
	return func(t *testing.T, s *seedMcpCredsFixture) {
		t.Helper()
		s.userKind, s.userSecret = seedMcpCredsKind, seedMcpCredsPayload
		if seedMcpCredsKind == "oauth" {
			seedMcpCredsHeaders, err := buildAuthHeaders(seedMcpCredsKind, seedMcpCredsPayload)
			require.ErrorContains(t, err, seedMcpCredsWhy)
			require.Nil(t, seedMcpCredsHeaders)
			return
		}
		seedMcpCredsHeaders, _, err := s.AuthHeaders(t.Context(), "org", "docs", s.seedMcpCredsAgent)
		require.ErrorContains(t, err, seedMcpCredsWhy)
		require.Nil(t, seedMcpCredsHeaders)
	}
}

// fuzzSeedMcpCredsLifecycle checks what is retried, marked, rotated or deleted after a provider verdict.
func fuzzSeedMcpCredsLifecycle(f *fuzzSeedRegistrar) {
	seedMcpCredsReplay(f, []seedMcpCredsPosture{
		seedMcpCredsRefreshSuccess(false), seedMcpCredsRefreshSuccess(true),
		seedMcpCredsEndpoint(429, "", "status 429"),
		seedMcpCredsEndpoint(307, "", "redirect refused"),
		seedMcpCredsEndpoint(0, "", "oauth token refresh"),
		seedMcpCredsEndpoint(200, "broken stream", "read oauth token response"),
		seedMcpCredsEndpoint(200, "{", "decode oauth token response"),
		seedMcpCredsEndpoint(101, "", "no access token"),
		seedMcpCredsRefreshStop("reject"), seedMcpCredsRefreshStop("empty"), seedMcpCredsRefreshStop("missing client"),
		seedMcpCredsRefreshStop("no guard"), seedMcpCredsRefreshStop("guard refusal"),
		seedMcpCredsRefreshStop("bad url"), seedMcpCredsRefreshStop("headers"),
		seedMcpCredsReadFailure("row missing", adminstore.ErrNotFound),
		seedMcpCredsReadFailure("row read", io.ErrClosedPipe),
		seedMcpCredsReadFailure("user read", io.ErrClosedPipe),
		seedMcpCredsReadFailure("server read", io.ErrClosedPipe),
		seedMcpCredsReadFailure("inactive", nil),
		seedMcpCredsReadFailure("write", adminstore.ErrNotFound),
		seedMcpCredsStatusFailure("headers", io.ErrClosedPipe),
		seedMcpCredsStatusFailure("headers", adminstore.ErrNotFound),
		seedMcpCredsStatusFailure("missing client", io.ErrClosedPipe),
		seedMcpCredsStatusFailure("rejected", io.ErrClosedPipe),
		seedMcpCredsDelete("ok", 200, "ok"),
		seedMcpCredsDelete("refused", 400, "failed"),
		seedMcpCredsDelete("offline", 0, "failed"),
		seedMcpCredsDelete("bad url", 200, "failed"),
		seedMcpCredsDelete("guard refusal", 200, "skipped(guard-refused)"),
		seedMcpCredsDelete("headers", 200, "skipped(no-token)"),
		seedMcpCredsDelete("malformed", 200, "skipped(no-token)"),
		seedMcpCredsDelete("no endpoint", 200, "skipped(no-endpoint)"),
		seedMcpCredsDeleteFailure, seedMcpCredsErrorContract, seedMcpCredsRedirect,
	})
}

func (s *seedMcpCredsFixture) seedMcpCredsUnauthorized(t *testing.T, seedMcpCredsKind string) (map[string][]string, bool, error) {
	t.Helper()
	return s.OnUpstreamUnauthorized(t.Context(), "org", "docs", s.seedMcpCredsAgent, seedMcpCredsKind)
}

func seedMcpCredsRefreshSuccess(seedMcpCredsRotated bool) seedMcpCredsPosture {
	return func(t *testing.T, s *seedMcpCredsFixture) {
		t.Helper()
		s.store = seedMcpCredsExpiryStore{s.fakeMCPCredsStore}
		seedMcpCredsNext := "continuation"
		if seedMcpCredsRotated {
			s.seedMcpCredsBody = `{"access_token":"new","expires_in":60,"refresh_token":"next"}`
			seedMcpCredsNext = "next"
		}
		seedMcpCredsHeaders, seedMcpCredsRetry, err := s.seedMcpCredsUnauthorized(t, "oauth")
		require.NoError(t, err)
		require.True(t, seedMcpCredsRetry)
		require.Equal(t, []string{"Bearer new"}, seedMcpCredsHeaders["Authorization"])
		require.NotNil(t, s.userRow.ExpiresAt)
		require.Equal(t, int64(160), s.userRow.ExpiresAt.Unix())
		require.Equal(t, []url.Values{{"client_id": {"app"}, "client_secret": {s.seedMcpCredsAgent}, "grant_type": {"refresh_token"}, "refresh_token": {"continuation"}}}, s.seedMcpCredsForms)
		require.JSONEq(t, `{"access_token":"new","expires_in":60,"token_type":"Bearer","refresh_token":"`+seedMcpCredsNext+`"}`, s.tokensSet)
		require.Len(t, s.auditRows, 1)
		require.Equal(t, "mcp_user_credential_refresh", s.auditRows[0].Action)
	}
}

func seedMcpCredsEndpoint(seedMcpCredsStatus int, seedMcpCredsBody, seedMcpCredsWhy string) seedMcpCredsPosture {
	return func(t *testing.T, s *seedMcpCredsFixture) {
		t.Helper()
		s.seedMcpCredsStatus, s.seedMcpCredsBody = seedMcpCredsStatus, seedMcpCredsBody
		seedMcpCredsHeaders, seedMcpCredsRetry, err := s.seedMcpCredsUnauthorized(t, "oauth")
		require.ErrorContains(t, err, seedMcpCredsWhy)
		require.False(t, seedMcpCredsRetry)
		require.Nil(t, seedMcpCredsHeaders)
		require.Empty(t, s.statuses)
		require.Empty(t, s.tokensSet)
		require.Empty(t, s.auditRows)
		require.Len(t, s.seedMcpCredsForms, 1)
		if seedMcpCredsStatus == 0 {
			require.ErrorIs(t, err, io.ErrClosedPipe)
		}
		require.NotContains(t, s.String(), "continuation")
	}
}

func seedMcpCredsGuardRefusal(context.Context, string) error { return io.ErrClosedPipe }

func seedMcpCredsRefreshStop(seedMcpCredsCase string) seedMcpCredsPosture {
	return func(t *testing.T, s *seedMcpCredsFixture) {
		t.Helper()
		seedMcpCredsKind := "oauth"
		seedMcpCredsCalls := 0
		switch seedMcpCredsCase {
		case "reject":
			s.seedMcpCredsStatus = 400
			seedMcpCredsCalls = 1
		case "empty":
			s.seedMcpCredsBody = "{}"
			seedMcpCredsCalls = 1
		case "missing client":
			s.srvOK = false
		case "no guard":
			s.allow = nil
		case "guard refusal":
			s.allow = mcpTokenURLGuard(ssrf.AllowList{})
		case "bad url":
			s.srvSecret = strings.ReplaceAll(s.srvSecret, "https://idp.invalid/token", "%")
		case "headers":
			seedMcpCredsKind = "headers"
		}
		seedMcpCredsHeaders, seedMcpCredsRetry, err := s.seedMcpCredsUnauthorized(t, seedMcpCredsKind)
		require.NoError(t, err)
		require.False(t, seedMcpCredsRetry)
		require.Nil(t, seedMcpCredsHeaders)
		require.Equal(t, []string{"needs_reauth"}, s.statuses)
		require.Len(t, s.seedMcpCredsForms, seedMcpCredsCalls)
		require.Empty(t, s.tokensSet)
		require.Len(t, s.auditRows, 1)
		require.Equal(t, s.seedMcpCredsAgent, s.auditRows[0].AdminID)
	}
}

type seedMcpCredsLoadFault struct {
	*fakeMCPCredsStore
	seedMcpCredsErr error
}

func (s seedMcpCredsLoadFault) GetMCPUserCredential(context.Context, string, string, string) (adminstore.MCPUserCredential, error) {
	return adminstore.MCPUserCredential{}, s.seedMcpCredsErr
}

type seedMcpCredsServerFault struct{ *fakeMCPCredsStore }

func (seedMcpCredsServerFault) ResolveMCPServerSecret(context.Context, string, string) (string, string, int64, bool, error) {
	return "", "", 0, false, io.ErrClosedPipe
}

type seedMcpCredsStatusFault struct {
	*fakeMCPCredsStore
	seedMcpCredsErr error
}

func (s seedMcpCredsStatusFault) SetMCPUserCredentialStatus(context.Context, string, string, string, string) error {
	return s.seedMcpCredsErr
}

func seedMcpCredsReadFailure(seedMcpCredsCase string, seedMcpCredsErr error) seedMcpCredsPosture {
	return func(t *testing.T, s *seedMcpCredsFixture) {
		t.Helper()
		seedMcpCredsExpected := seedMcpCredsErr
		switch seedMcpCredsCase {
		case "row missing", "row read":
			s.store = seedMcpCredsLoadFault{s.fakeMCPCredsStore, seedMcpCredsErr}
		case "user read":
			s.store = &failingOnceStore{s.fakeMCPCredsStore, func() error { return seedMcpCredsErr }}
		case "server read":
			s.store = seedMcpCredsServerFault{s.fakeMCPCredsStore}
		case "inactive":
			s.userOK = false
		case "write":
			s.updateErr = seedMcpCredsErr
		}
		if seedMcpCredsCase == "row missing" {
			seedMcpCredsExpected = nil
		}
		seedMcpCredsHeaders, seedMcpCredsRetry, err := s.seedMcpCredsUnauthorized(t, "oauth")
		require.ErrorIs(t, err, seedMcpCredsExpected)
		require.Nil(t, seedMcpCredsHeaders)
		require.False(t, seedMcpCredsRetry)
		require.Empty(t, s.auditRows)
		require.Empty(t, s.tokensSet)
		require.Empty(t, s.statuses)
	}
}

func seedMcpCredsStatusFailure(seedMcpCredsCase string, seedMcpCredsErr error) seedMcpCredsPosture {
	return func(t *testing.T, s *seedMcpCredsFixture) {
		t.Helper()
		s.store = seedMcpCredsStatusFault{s.fakeMCPCredsStore, seedMcpCredsErr}
		seedMcpCredsKind := "oauth"
		switch seedMcpCredsCase {
		case "headers":
			seedMcpCredsKind = "headers"
		case "missing client":
			s.srvOK = false
		case "rejected":
			s.seedMcpCredsStatus = 400
		}
		_, seedMcpCredsRetry, err := s.seedMcpCredsUnauthorized(t, seedMcpCredsKind)
		if errors.Is(seedMcpCredsErr, adminstore.ErrNotFound) {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, seedMcpCredsErr)
		}
		require.False(t, seedMcpCredsRetry)
		require.Empty(t, s.auditRows)
		require.Empty(t, s.tokensSet)
	}
}

func seedMcpCredsDelete(seedMcpCredsCase string, seedMcpCredsStatus int, seedMcpCredsOutcome string) seedMcpCredsPosture {
	return func(t *testing.T, s *seedMcpCredsFixture) {
		t.Helper()
		s.seedMcpCredsStatus = seedMcpCredsStatus
		switch seedMcpCredsCase {
		case "bad url":
			s.srvSecret = strings.ReplaceAll(s.srvSecret, "https://idp.invalid/revoke", "%")
		case "guard refusal":
			s.allow = seedMcpCredsGuardRefusal
		case "headers":
			s.userKind = "headers"
		case "malformed":
			s.userSecret = "{"
		case "no endpoint":
			s.srvOK = false
		}
		require.NoError(t, s.DeleteUserCredential(t.Context(), "org", "docs", s.seedMcpCredsAgent, "retired"))
		require.False(t, s.userOK)
		require.Len(t, s.auditRows, 1)
		require.Equal(t, "retired", s.auditRows[0].Reason)
		require.Contains(t, s.auditRows[0].Details, "revocation="+seedMcpCredsOutcome)
		seedMcpCredsRevocationWire(t, s, seedMcpCredsCase)
	}
}

func seedMcpCredsRevocationWire(t *testing.T, s *seedMcpCredsFixture, seedMcpCredsCase string) {
	t.Helper()
	switch seedMcpCredsCase {
	case "ok", "offline", "refused":
		require.Equal(t, []string{"/revoke"}, s.seedMcpCredsPaths)
		require.Equal(t, []url.Values{{"token": {"old"}, "token_type_hint": {"access_token"}, "client_id": {"app"}, "client_secret": {s.seedMcpCredsAgent}}}, s.seedMcpCredsForms)
	default:
		require.Empty(t, s.seedMcpCredsForms)
	}
}

type seedMcpCredsDeleteFault struct{ *fakeMCPCredsStore }

func (seedMcpCredsDeleteFault) DeleteMCPUserCredential(context.Context, string, string, string) error {
	return io.ErrClosedPipe
}
func seedMcpCredsDeleteFailure(t *testing.T, s *seedMcpCredsFixture) {
	t.Helper()
	s.store = seedMcpCredsDeleteFault{s.fakeMCPCredsStore}
	require.ErrorIs(t, s.DeleteUserCredential(t.Context(), "org", "docs", s.seedMcpCredsAgent, ""), io.ErrClosedPipe)
	require.Empty(t, s.seedMcpCredsForms)
	require.Empty(t, s.auditRows)
	require.True(t, s.userOK)
}

func seedMcpCredsErrorContract(t *testing.T, _ *seedMcpCredsFixture) {
	t.Helper()
	seedMcpCredsErr := &tokenEndpointError{}
	require.EqualError(t, seedMcpCredsErr, "oauth token endpoint unreachable (transient)")
	require.NoError(t, seedMcpCredsErr.Unwrap())
}
func seedMcpCredsRedirect(t *testing.T, _ *seedMcpCredsFixture) {
	t.Helper()
	seedMcpCredsSrc := newMCPCredsSource(mcpCredsSourceConfig{})
	seedMcpCredsReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "https://idp.invalid/next", nil)
	require.NotNil(t, seedMcpCredsSrc.client.CheckRedirect)
	require.ErrorIs(t, seedMcpCredsSrc.client.CheckRedirect(seedMcpCredsReq, nil), http.ErrUseLastResponse)
}

// fuzzSeedMcpCredsFlow checks the authenticated writes and the public callback response.
func fuzzSeedMcpCredsFlow(f *fuzzSeedRegistrar) {
	seedMcpCredsReplay(f, []seedMcpCredsPosture{
		seedMcpCredsFlowOK, seedMcpCredsSubmit, seedMcpCredsAuditDown,
		seedMcpCredsWire("submit", "disabled", 404, ""), seedMcpCredsWire("begin", "disabled", 404, ""), seedMcpCredsWire("callback", "disabled", 404, ""),
		seedMcpCredsWire("submit", "no agent", 403, "agent_only"), seedMcpCredsWire("begin", "no org", 401, "org resolution failed"), seedMcpCredsWire("submit", "no server", 400, "server name is required"), seedMcpCredsWire("begin", "no server", 400, "server name is required"),
		seedMcpCredsWire("submit", "oversize", 400, "invalid request body"), seedMcpCredsWire("submit", "unknown field", 400, "at least one header"), seedMcpCredsWire("callback", "no query", 400, "org, state and code are required"), seedMcpCredsWire("callback", "missing state", 401, "could not be completed"),
		seedMcpCredsWire("begin", "not oauth", 409, "no enabled oauth"), seedMcpCredsWire("begin", "invalid config", 500, "internal error"), seedMcpCredsWire("submit", "grant lost", 404, "no grant"),
		seedMcpCredsBeginFault(false), seedMcpCredsBeginFault(true),
		seedMcpCredsCallbackFailure("wrong server", "not found"), seedMcpCredsCallbackFailure("server read", "closed pipe"), seedMcpCredsCallbackFailure("no config", "no enabled oauth"), seedMcpCredsCallbackFailure("guard refusal", "refused by the egress guard"), seedMcpCredsCallbackFailure("no guard", "guard is not wired"), seedMcpCredsCallbackFailure("consume", "consume pkce verifier"), seedMcpCredsCallbackFailure("provider down", "status 503"), seedMcpCredsCallbackFailure("provider refused", "no access token"), seedMcpCredsCallbackFailure("grant lost", "not found"),
	})
}

func (s *seedMcpCredsFixture) seedMcpCredsRequest(t *testing.T, seedMcpCredsMethod, seedMcpCredsPath, seedMcpCredsBody string) *http.Request {
	t.Helper()
	seedMcpCredsReq := httptest.NewRequestWithContext(t.Context(), seedMcpCredsMethod, seedMcpCredsPath, strings.NewReader(seedMcpCredsBody))
	seedMcpCredsReq.SetPathValue("server", "docs")
	seedMcpCredsReq.Header.Set("X-Org-Id", "org")
	seedMcpCredsReq.Header.Set("X-Agent-Id", s.seedMcpCredsAgent)
	return seedMcpCredsReq
}

func seedMcpCredsFlowOK(t *testing.T, s *seedMcpCredsFixture) {
	t.Helper()
	s.store = seedMcpCredsExpiryStore{s.fakeMCPCredsStore}
	seedMcpCredsGW := &gateway{log: s.log, mcpCredsSrc: s.mcpCredsSource}
	seedMcpCredsReq := s.seedMcpCredsRequest(t, "POST", "http://localhost/api/mcp/auth/docs/begin", "")
	seedMcpCredsW := httptest.NewRecorder()
	seedMcpCredsGW.mcpOAuthBegin(seedMcpCredsW, seedMcpCredsReq)
	require.Equal(t, 200, seedMcpCredsW.Code)
	var seedMcpCredsBegin map[string]string
	require.NoError(t, json.Unmarshal(seedMcpCredsW.Body.Bytes(), &seedMcpCredsBegin))
	require.Equal(t, "http://localhost/api/mcp/auth/docs/callback", seedMcpCredsBegin["redirect"])
	require.Len(t, s.pendingState, 32)
	require.Equal(t, s.pendingState, seedMcpCredsBegin["state"])
	seedMcpCredsURL, err := url.Parse(seedMcpCredsBegin["url"])
	require.NoError(t, err)
	seedMcpCredsVerifier := s.verifierStored
	require.Len(t, seedMcpCredsVerifier, 43)
	seedMcpCredsHash := sha256.Sum256([]byte(seedMcpCredsVerifier))
	require.Equal(t, url.Values{"tenant": {"one"}, "response_type": {"code"}, "client_id": {"app"}, "state": {s.pendingState}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(seedMcpCredsHash[:])}, "redirect_uri": {"https://gw.invalid/cb"}, "scope": {"read write"}}, seedMcpCredsURL.Query())
	require.NotContains(t, seedMcpCredsBegin["url"], seedMcpCredsVerifier)
	seedMcpCredsReq = httptest.NewRequestWithContext(t.Context(), "GET", "/callback?org=org&code=approved&state="+s.pendingState, nil)
	seedMcpCredsReq.SetPathValue("server", "docs")
	seedMcpCredsW = httptest.NewRecorder()
	seedMcpCredsGW.mcpOAuthCallback(seedMcpCredsW, seedMcpCredsReq)
	require.Equal(t, 200, seedMcpCredsW.Code)
	require.JSONEq(t, `{"status":"authorized","server":"docs","agent_id":"`+s.seedMcpCredsAgent+`","expires_at":"1970-01-01T00:02:40Z"}`, seedMcpCredsW.Body.String())
	require.Empty(t, s.verifierStored)
	require.Equal(t, []url.Values{{"grant_type": {"authorization_code"}, "client_id": {"app"}, "client_secret": {s.seedMcpCredsAgent}, "code": {"approved"}, "code_verifier": {seedMcpCredsVerifier}, "redirect_uri": {"https://gw.invalid/cb"}}}, s.seedMcpCredsForms)
	require.JSONEq(t, `{"access_token":"new","expires_in":60,"token_type":"Bearer"}`, s.tokensSet)
	require.Len(t, s.auditRows, 2)
	require.Equal(t, "mcp_user_credential_authorized", s.auditRows[1].Action)
}

func seedMcpCredsSubmit(t *testing.T, s *seedMcpCredsFixture) {
	t.Helper()
	seedMcpCredsGW := &gateway{log: s.log, mcpCredsSrc: s.mcpCredsSource}
	seedMcpCredsValue := "submitted-" + s.seedMcpCredsAgent
	seedMcpCredsReq := s.seedMcpCredsRequest(t, "POST", "/submit", `{"headers":{"X":"`+seedMcpCredsValue+`"}}`)
	seedMcpCredsReq.Header.Set("X-Audit-Reason", " "+strings.Repeat("界", 513)+" ")
	seedMcpCredsW := httptest.NewRecorder()
	seedMcpCredsGW.mcpSubmitUserCredential(seedMcpCredsW, seedMcpCredsReq)
	require.Equal(t, 200, seedMcpCredsW.Code)
	require.Equal(t, "nosniff", seedMcpCredsW.Header().Get("X-Content-Type-Options"))
	var seedMcpCredsRow adminstore.MCPUserCredential
	require.NoError(t, json.Unmarshal(seedMcpCredsW.Body.Bytes(), &seedMcpCredsRow))
	require.Equal(t, "last", seedMcpCredsRow.SecretLast4)
	require.NotContains(t, seedMcpCredsW.Body.String(), seedMcpCredsValue)
	require.Equal(t, []string{seedMcpCredsValue}, s.seedMcpCredsResolve(t, "headers")["X"])
	require.Len(t, s.auditRows, 1)
	require.Equal(t, strings.Repeat("界", 512), s.auditRows[0].Reason)
}

type seedMcpCredsWriteFault struct{ *fakeMCPCredsStore }

func (seedMcpCredsWriteFault) UpsertMCPUserCredential(context.Context, string, string, string, string, string, *time.Time) (adminstore.MCPUserCredential, error) {
	return adminstore.MCPUserCredential{}, adminstore.ErrNotFound
}
func (seedMcpCredsWriteFault) CreatePendingMCPUserCredential(context.Context, string, string, string, string) (adminstore.MCPUserCredential, error) {
	return adminstore.MCPUserCredential{}, io.ErrClosedPipe
}
func (seedMcpCredsWriteFault) InsertAuditLogEntry(context.Context, adminstore.AuditLogEntryRecord) error {
	return io.ErrClosedPipe
}

type seedMcpCredsVerifierFault struct{ *fakeMCPCredsStore }

func (seedMcpCredsVerifierFault) StoreMCPUserCredVerifier(context.Context, string, string, string, string) error {
	return io.ErrClosedPipe
}
func (seedMcpCredsVerifierFault) ConsumeMCPUserCredVerifier(context.Context, string, string, string) (string, bool, error) {
	return "", false, io.ErrClosedPipe
}

func seedMcpCredsAuditDown(t *testing.T, s *seedMcpCredsFixture) {
	t.Helper()
	s.store = seedMcpCredsWriteFault{s.fakeMCPCredsStore}
	s.srvOK = false
	require.NoError(t, s.DeleteUserCredential(t.Context(), "org", "docs", s.seedMcpCredsAgent, ""))
	require.False(t, s.userOK)
	require.Contains(t, s.String(), "mcp credential audit write failed")
	require.Empty(t, s.auditRows)
}

func seedMcpCredsWire(seedMcpCredsRoute, seedMcpCredsCase string, seedMcpCredsStatus int, seedMcpCredsMessage string) seedMcpCredsPosture {
	return func(t *testing.T, s *seedMcpCredsFixture) {
		t.Helper()
		seedMcpCredsGW := &gateway{log: s.log, mcpCredsSrc: s.mcpCredsSource}
		seedMcpCredsReq := s.seedMcpCredsRequest(t, "POST", "/submit", `{"headers":{"X":"synthetic"}}`)
		if seedMcpCredsRoute == "callback" {
			seedMcpCredsReq = s.seedMcpCredsRequest(t, "GET", "/callback?org=org&state=missing&code=unused", "")
		}
		seedMcpCredsWireRequest(seedMcpCredsReq, seedMcpCredsCase)
		seedMcpCredsWireStore(seedMcpCredsGW, s, seedMcpCredsCase)
		seedMcpCredsW := httptest.NewRecorder()
		map[string]http.HandlerFunc{"submit": seedMcpCredsGW.mcpSubmitUserCredential, "begin": seedMcpCredsGW.mcpOAuthBegin, "callback": seedMcpCredsGW.mcpOAuthCallback}[seedMcpCredsRoute](seedMcpCredsW, seedMcpCredsReq)
		require.Equal(t, seedMcpCredsStatus, seedMcpCredsW.Code)
		if seedMcpCredsMessage != "" {
			require.Contains(t, seedMcpCredsW.Body.String(), seedMcpCredsMessage)
		} else {
			require.Empty(t, seedMcpCredsW.Body.String())
		}
		require.Empty(t, s.auditRows)
		require.Empty(t, s.seedMcpCredsForms)
	}
}

func seedMcpCredsWireRequest(r *http.Request, seedMcpCredsCase string) {
	switch seedMcpCredsCase {
	case "no server":
		r.SetPathValue("server", "")
	case "no org":
		r.Header.Del("X-Org-Id")
	case "no agent":
		r.Header.Del("X-Agent-Id")
	case "oversize":
		r.Body = io.NopCloser(strings.NewReader(strings.Repeat(" ", 16385)))
	case "unknown field":
		r.Body = io.NopCloser(strings.NewReader(`{"extra":1,"headers":{"X":"ok"}}`))
	case "no query":
		r.URL.RawQuery = ""
	}
}
func seedMcpCredsWireStore(seedMcpCredsGW *gateway, s *seedMcpCredsFixture, seedMcpCredsCase string) {
	switch seedMcpCredsCase {
	case "disabled":
		seedMcpCredsGW.mcpCredsSrc = nil
	case "not oauth":
		s.srvKind = "headers"
	case "invalid config":
		s.srvSecret = "{"
	case "grant lost":
		s.store = seedMcpCredsWriteFault{s.fakeMCPCredsStore}
	}
}

func seedMcpCredsBeginFault(seedMcpCredsVerifier bool) seedMcpCredsPosture {
	return func(t *testing.T, s *seedMcpCredsFixture) {
		t.Helper()
		s.store = seedMcpCredsWriteFault{s.fakeMCPCredsStore}
		if seedMcpCredsVerifier {
			s.store = seedMcpCredsVerifierFault{s.fakeMCPCredsStore}
		}
		seedMcpCredsURL, seedMcpCredsState, err := s.BeginUserOAuth(t.Context(), "org", "docs", s.seedMcpCredsAgent, "/cb")
		require.ErrorIs(t, err, io.ErrClosedPipe)
		require.Empty(t, seedMcpCredsURL)
		require.Empty(t, seedMcpCredsState)
		require.Empty(t, s.auditRows)
		require.Empty(t, s.verifierStored)
	}
}

func seedMcpCredsCallbackFailure(seedMcpCredsCase, seedMcpCredsWhy string) seedMcpCredsPosture {
	return func(t *testing.T, s *seedMcpCredsFixture) {
		t.Helper()
		s.pendingState = "pending"
		seedMcpCredsTarget := "docs"
		switch seedMcpCredsCase {
		case "wrong server":
			seedMcpCredsTarget = "other"
		case "server read":
			s.store = seedMcpCredsServerFault{s.fakeMCPCredsStore}
		case "no config":
			s.srvOK = false
		case "guard refusal":
			s.allow = seedMcpCredsGuardRefusal
		case "no guard":
			s.allow = nil
		case "consume":
			s.store = seedMcpCredsVerifierFault{s.fakeMCPCredsStore}
		}
		seedMcpCredsCalls := seedMcpCredsCallbackProvider(s, seedMcpCredsCase)
		_, err := s.CompleteUserOAuth(t.Context(), "org", seedMcpCredsTarget, "code", "pending")
		require.ErrorContains(t, err, seedMcpCredsWhy)
		require.Len(t, s.seedMcpCredsForms, seedMcpCredsCalls)
		require.Empty(t, s.tokensSet)
		require.Empty(t, s.auditRows)
	}
}
func seedMcpCredsCallbackProvider(s *seedMcpCredsFixture, seedMcpCredsCase string) int {
	switch seedMcpCredsCase {
	case "provider down":
		s.seedMcpCredsStatus = 503
	case "provider refused":
		s.seedMcpCredsStatus = 401
	case "grant lost":
		s.updateErr = adminstore.ErrNotFound
	default:
		return 0
	}
	return 1
}
