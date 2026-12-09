package handlers

// Disclosure hardening of the request detail endpoint: a grant carrier that
// is empty, or in a query net/url cannot decode, is refused (never read as
// "no grant"), and no detail response may be stored by a cache. The one
// spelling of a grant that is redeemable is bound in
// request_detail_grant_spelling_test.go.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminauth"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

const disclosureIssueBody = `{"ttl_seconds":60,"org_id":"org-1","request_id":"req-1"}`

const disclosureDetailURL = "/api/organizations/org-1/requests/req-1"

// Read as "no grant", an empty carrier would be answered by the ordinary
// un-audited detail read, which a client could then present as disclosed.
func TestDetailPayloadGrantBlankCarrierIsRejectedNotDowngraded(t *testing.T) {
	cases := []struct {
		name   string
		target string
		header bool
	}{
		{name: "empty header", target: "/api/organizations/org-1/requests/req-1", header: true},
		{name: "empty query parameter", target: "/api/organizations/org-1/requests/req-1?payload_grant="},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &detailSeamStore{mockStore: newMockStore()}
			h := New(store, "", "", nil)
			t.Cleanup(h.Stop)
			token := issueExportGrant(t, h, disclosureIssueBody)
			req := rootPayloadRequest(http.MethodGet, tc.target, "")
			if tc.header {
				req.Header.Set("X-Request-Payload-Grant", "")
			}
			rec := httptest.NewRecorder()
			wrapWithParams(h.apiOrgRequestDetail(), "/api/organizations/{id}/requests/{request_id}")(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "invalid payload_grant: a non-empty grant is required")
			require.Empty(t, store.callsSoFar(), "a blank carrier must stop before the read and consume seams")
			require.NotContains(t, rec.Body.String(), "request_id", "a refused carrier must not answer with the row")
			require.True(t, grantAlive(store.mockStore, token), "a refused carrier must not burn any grant")
		})
	}

	// The refusal is about the grant being empty, not about the header: a
	// usable query grant still discloses, audited and consumed once.
	t.Run("empty header beside a usable query grant", func(t *testing.T) {
		store := &detailSeamStore{mockStore: newMockStore()}
		h := New(store, "", "", nil)
		t.Cleanup(h.Stop)
		token := issueExportGrant(t, h, disclosureIssueBody)
		req := rootPayloadRequest(http.MethodGet, "/api/organizations/org-1/requests/req-1?payload_grant="+token, "")
		req.Header.Set("X-Request-Payload-Grant", "")
		rec := httptest.NewRecorder()
		wrapWithParams(h.apiOrgRequestDetail(), "/api/organizations/{id}/requests/{request_id}")(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), `"arguments"`)
		require.Equal(t, []string{"read", "consume"}, store.callsSoFar())
	})
}

// Every detail read can carry payload — the grant-audited redemption, a
// role or own-history read — so no cache may store the response.
func TestRequestDetailResponsesAreNeverStored(t *testing.T) {
	const target = "/api/organizations/org-1/requests/req-1"
	ownPayloadCtx := func() context.Context {
		ctx := context.WithValue(context.Background(), adminauth.ContextKeyUserID{}, "subject-a")
		return WithOrgRole(ctx, "org-1", adminstore.RoleReader)
	}
	cases := []struct {
		name        string
		request     func(t *testing.T, h *AdminHandlers) *http.Request
		wantPayload bool
	}{
		{
			name: "grant-audited disclosure",
			request: func(t *testing.T, h *AdminHandlers) *http.Request {
				t.Helper()
				return rootPayloadRequest(http.MethodGet, target+"?payload_grant="+issueExportGrant(t, h, disclosureIssueBody), "")
			},
			wantPayload: true,
		},
		{
			name:    "metadata-only read",
			request: func(*testing.T, *AdminHandlers) *http.Request { return rootPayloadRequest(http.MethodGet, target, "") },
		},
		{
			name: "own-payload read",
			request: func(*testing.T, *AdminHandlers) *http.Request {
				return httptest.NewRequestWithContext(ownPayloadCtx(), http.MethodGet, target, nil)
			},
			wantPayload: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := New(&detailSeamStore{mockStore: newMockStore()}, "", "", nil)
			t.Cleanup(h.Stop)
			rec := httptest.NewRecorder()
			wrapWithParams(h.apiOrgRequestDetail(), "/api/organizations/{id}/requests/{request_id}")(rec, tc.request(t, h))

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			if tc.wantPayload {
				require.Contains(t, rec.Body.String(), `"arguments"`, "the case must really disclose payload")
			} else {
				require.NotContains(t, rec.Body.String(), `"arguments"`, "the case must stay metadata-only")
			}
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		})
	}
}

// The denials stay out of caches as well: what this URL answers depends on
// the caller's grant, role and visibility, so a stored 404 or grant denial
// would answer a later legitimate read.
func TestRequestDetailDenialsAreNeverStored(t *testing.T) {
	const target = "/api/organizations/org-1/requests/req-1"
	cases := []struct {
		name     string
		rowGone  bool // the row vanished: the row read answers 404
		failRead bool // the row read fails with a store error
		request  func(t *testing.T, h *AdminHandlers) *http.Request
		want     int
	}{
		{
			name:    "404 on the metadata read",
			rowGone: true,
			request: func(*testing.T, *AdminHandlers) *http.Request { return rootPayloadRequest(http.MethodGet, target, "") },
			want:    http.StatusNotFound,
		},
		{
			name:    "404 on a grant redemption",
			rowGone: true,
			request: func(t *testing.T, h *AdminHandlers) *http.Request {
				t.Helper()
				return rootPayloadRequest(http.MethodGet, target+"?payload_grant="+issueExportGrant(t, h, disclosureIssueBody), "")
			},
			want: http.StatusNotFound,
		},
		{
			name: "400 on an empty grant carrier",
			request: func(*testing.T, *AdminHandlers) *http.Request {
				return rootPayloadRequest(http.MethodGet, target+"?payload_grant=", "")
			},
			want: http.StatusBadRequest,
		},
		{
			name: "403 on an unusable grant",
			request: func(t *testing.T, h *AdminHandlers) *http.Request {
				t.Helper()
				// A bearer grant is a root self-grant: any other caller is refused.
				ctx := context.WithValue(context.Background(), adminauth.ContextKeyUserID{}, "human-owner")
				return httptest.NewRequestWithContext(ctx, http.MethodGet, target+"?payload_grant="+issueExportGrant(t, h, disclosureIssueBody), nil)
			},
			want: http.StatusForbidden,
		},
		{
			name:     "500 on a store failure",
			failRead: true,
			request:  func(*testing.T, *AdminHandlers) *http.Request { return rootPayloadRequest(http.MethodGet, target, "") },
			want:     http.StatusInternalServerError,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &detailSeamStore{mockStore: newMockStore(), rowGone: tc.rowGone, failRead: tc.failRead}
			h := New(store, "", "", nil)
			t.Cleanup(h.Stop)
			rec := httptest.NewRecorder()
			wrapWithParams(h.apiOrgRequestDetail(), "/api/organizations/{id}/requests/{request_id}")(rec, tc.request(t, h))

			require.Equal(t, tc.want, rec.Code, rec.Body.String())
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			require.NotContains(t, rec.Body.String(), `"arguments"`, "a denial must not disclose payload bytes")
		})
	}
}

// A query net/url cannot decode — a bad escape, a stray ";" — is refused
// before any read: no fallback to the ordinary un-audited read, no
// disclosure, and no grant burned beside or inside the malformed pair.
// TOKEN stands for a real, usable grant.
func TestDetailPayloadGrantMalformedQueryFailsClosed(t *testing.T) {
	cases := []struct {
		name   string
		query  string
		header bool // a usable grant also travels in the header
	}{
		{name: "undecodable value", query: "?payload_grant=%ZZ"},
		{name: "dangling escape", query: "?payload_grant=abc%"},
		{name: "usable grant behind a bad escape", query: "?payload_grant=TOKEN%ZZ"},
		{name: "semicolon inside the value", query: "?payload_grant=TOKEN;scope=payload.read"},
		{name: "semicolon-separated carrier", query: "?scope=payload.read;payload_grant=TOKEN"},
		{name: "mangled carrier name", query: "?payload_grant%ZZ=TOKEN"},
		{name: "malformed sibling pair", query: "?payload_grant=TOKEN&payload_grant=%ZZ"},
		{name: "beside a usable header grant", query: "?payload_grant=%ZZ", header: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &detailSeamStore{mockStore: newMockStore()}
			h := New(store, "", "", nil)
			t.Cleanup(h.Stop)
			token := issueExportGrant(t, h, disclosureIssueBody)
			req := rootPayloadRequest(http.MethodGet, disclosureDetailURL+strings.ReplaceAll(tc.query, "TOKEN", token), "")
			if tc.header {
				req.Header.Set("X-Request-Payload-Grant", token)
			}
			rec := httptest.NewRecorder()
			wrapWithParams(h.apiOrgRequestDetail(), "/api/organizations/{id}/requests/{request_id}")(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "invalid payload_grant: the query cannot be decoded")
			require.Empty(t, store.callsSoFar(), "a malformed carrier must stop before the read and consume seams: no fallback read")
			require.NotContains(t, rec.Body.String(), "request_id", "a refused carrier must not answer with the row")
			require.True(t, grantAlive(store.mockStore, token), "a refused carrier must not burn any grant")
		})
	}
}

// A query that net/url decodes keeps the reading net/url gives it: the
// carrier may follow other pairs.
func TestDetailPayloadGrantWellFormedQueryStillDiscloses(t *testing.T) {
	cases := []struct{ name, query string }{
		{name: "plain pair", query: "?payload_grant=TOKEN"},
		{name: "after another pair", query: "?scope=payload.read&payload_grant=TOKEN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &detailSeamStore{mockStore: newMockStore()}
			h := New(store, "", "", nil)
			t.Cleanup(h.Stop)
			token := issueExportGrant(t, h, disclosureIssueBody)
			rec := runRootDetail(h, disclosureDetailURL+strings.ReplaceAll(tc.query, "TOKEN", token))

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), `"arguments"`, "the well-formed pair must really disclose")
			require.Equal(t, []string{"read", "consume"}, store.callsSoFar())
		})
	}
}

// The refusal is the routed behavior: a root session asking the production
// router with a malformed carrier gets the 400, never the ordinary read.
func TestDetailPayloadGrantMalformedQueryIsRefusedByTheRouter(t *testing.T) {
	store := &detailSeamStore{mockStore: newMockStore()}
	h := New(store, disclosureTestSessionKey, "", nil)
	t.Cleanup(h.Stop)
	rec := httptest.NewRecorder()
	h.SetupRouter().ServeHTTP(rec, gateProbe(t, http.MethodGet, disclosureDetailTarget+"?payload_grant=%ZZ", "root", false))

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	require.Empty(t, store.callsSoFar(), "no row may be read for a malformed carrier")
}
