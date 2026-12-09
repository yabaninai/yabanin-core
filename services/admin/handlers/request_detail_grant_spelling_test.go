package handlers

// A grant reaches the store in one spelling only: the one issuance minted.
// Either carrier, any other spelling is a 400 decided before any store call,
// consume or journal entry.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/require"
)

// grantCarrierStore records every seam a redemption can reach and the token
// each seam was asked for.
type grantCarrierStore struct {
	*detailSeamStore
	tokens []string
}

func newGrantCarrierStore() *grantCarrierStore {
	return &grantCarrierStore{detailSeamStore: &detailSeamStore{mockStore: newMockStore()}}
}

func (s *grantCarrierStore) asked(stage, token string) {
	s.record(stage)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens = append(s.tokens, token)
}

func (s *grantCarrierStore) PeekRequestPayloadGrantTarget(ctx context.Context, token, orgID, requestID, rootID string, now time.Time) (int64, error) {
	s.asked("peek", token)
	return s.mockStore.PeekRequestPayloadGrantTarget(ctx, token, orgID, requestID, rootID, now)
}

func (s *grantCarrierStore) ConsumeRequestPayloadGrantScope(token, orgID, requestID string, rowKey int64, rootID, scope string, now time.Time) (adminstore.RequestPayloadGrant, error) {
	s.asked("consume", token)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mockStore.ConsumeRequestPayloadGrantScope(token, orgID, requestID, rowKey, rootID, scope, now)
}

func (s *grantCarrierStore) ListRequests(ctx context.Context, f adminstore.RequestListFilters) ([]adminstore.RequestListRow, int, error) {
	s.record("list")
	return s.mockStore.ListRequests(ctx, f)
}

func (s *grantCarrierStore) StreamRequestExport(ctx context.Context, f adminstore.RequestListFilters, access adminstore.RequestPayloadAccess, maxRows int, emit func(*adminstore.RequestDetail) error) (int, error) {
	s.record("stream")
	return s.mockStore.StreamRequestExport(ctx, f, access, maxRows, emit)
}

// journalledRedemptions lists the request_detail / request_export entries of
// the journal: a refused spelling must add none.
func (s *grantCarrierStore) journalledRedemptions() []string {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	var actions []string
	for _, record := range s.auditRecords {
		if strings.HasPrefix(record.Action, "request_detail") || strings.HasPrefix(record.Action, "request_export") {
			actions = append(actions, record.Action)
		}
	}
	return actions
}

type grantSpelling struct {
	name   string
	header []string                  // X-Request-Payload-Grant values; nil sends no header
	query  func(token string) string // the query pairs exactly as spelled on the wire
	reason string                    // what the 400 names
}

// percent spells one byte the way a client library would escape it.
func percent(byte string) string { return fmt.Sprintf("%%%02X", byte[0]) }

// grantSpellings lists every spelling but the issued one. `token` is the
// grant the request tries to redeem; `other` a second, real grant.
func grantSpellings(token, other string) []grantSpelling {
	pair := func(value string) func(string) string { return func(string) string { return "payload_grant=" + value } }
	undecodable, misspelled, repeated := "the query cannot be decoded", "the grant is not spelled as issued", "exactly one grant may be presented"
	return []grantSpelling{
		{name: "undecodable value", query: pair("%ZZ"), reason: undecodable},
		{name: "dangling escape", query: pair("abc%"), reason: undecodable},
		{name: "undecodable carrier name", query: func(tok string) string { return "payload_grant%ZZ=" + tok }, reason: undecodable},
		{name: "semicolon inside the value", query: pair(token + ";scope=payload.read"), reason: undecodable},
		{name: "undecodable sibling pair", query: func(tok string) string { return "payload_grant=" + tok + "&scope=payload.read%ZZ" }, reason: undecodable},
		{name: "a NUL alone", query: pair("%00"), reason: misspelled},
		{name: "embedded NUL", query: pair(token[:8] + "%00" + token[8:]), reason: misspelled},
		{name: "percent-encoded digit", query: pair(percent(token[:1]) + token[1:]), reason: misspelled},
		{name: "double-encoded digit", query: pair("%25" + strings.ToLower(percent(token[:1])[1:]) + token[1:]), reason: misspelled},
		{name: "percent-encoded carrier name", query: func(tok string) string { return "payload%5Fgrant=" + tok }, reason: misspelled},
		{name: "leading space as %20", query: pair("%20" + token), reason: misspelled},
		{name: "trailing space as %20", query: pair(token + "%20"), reason: misspelled},
		{name: "inner space as +", query: pair(token[:32] + "+" + token[32:]), reason: misspelled},
		{name: "inner tab", query: pair(token[:16] + "%09" + token[16:]), reason: misspelled},
		{name: "uppercase hex", query: pair(strings.ToUpper(token)), reason: misspelled},
		{name: "one digit short", query: pair(token[:63]), reason: misspelled},
		{name: "one digit long", query: pair(token + "0"), reason: misspelled},
		{name: "far too long", query: pair(token + strings.Repeat("0", 8192)), reason: misspelled},
		{name: "not hex", query: pair("g" + token[1:]), reason: misspelled},
		{name: "repeated pair", query: func(tok string) string { return "payload_grant=" + tok + "&payload_grant=" + tok }, reason: repeated},
		{name: "blank then grant", query: func(tok string) string { return "payload_grant=&payload_grant=" + tok }, reason: repeated},
		{name: "grant then blank", query: func(tok string) string { return "payload_grant=" + tok + "&payload_grant=" }, reason: repeated},
		{name: "encoded blank sibling", query: func(tok string) string { return "payload_grant=" + tok + "&payload%5Fgrant=" }, reason: repeated},
		{name: "leading space in the header", header: []string{" " + token}, reason: misspelled},
		{name: "trailing space in the header", header: []string{token + " "}, reason: misspelled},
		{name: "embedded NUL in the header", header: []string{token[:8] + "\x00" + token[8:]}, reason: misspelled},
		{name: "uppercase hex in the header", header: []string{strings.ToUpper(token)}, reason: misspelled},
		{name: "not hex in the header", header: []string{"not-a-grant"}, reason: misspelled},
		{name: "the same grant in both carriers", header: []string{token}, query: pair(token), reason: repeated},
		{name: "another grant in the other carrier", header: []string{token}, query: pair(other), reason: repeated},
	}
}

// spellingTemplates lists the spellings by name, before any grant exists.
func spellingTemplates() []grantSpelling {
	return grantSpellings(strings.Repeat("0", 64), strings.Repeat("1", 64))
}

// grantTarget appends the spelling's pairs to a target.
func grantTarget(target string, spelling grantSpelling, token string) string {
	if spelling.query == nil {
		return target
	}
	separator := "?"
	if strings.Contains(target, "?") {
		separator = "&"
	}
	return target + separator + spelling.query(token)
}

// rootGrantRequest carries the root identity in its context: it reaches the
// bare handler, with no gate in front.
func rootGrantRequest(method, target string, spelling grantSpelling, token string) *http.Request {
	req := rootPayloadRequest(method, grantTarget(target, spelling, token), "")
	if spelling.header != nil {
		req.Header["X-Request-Payload-Grant"] = spelling.header
	}
	return req
}

// routedGrantRequest is a root session's request: it crosses every gate of
// the production router before the handler.
func routedGrantRequest(t *testing.T, method, target string, spelling grantSpelling, token string) *http.Request {
	t.Helper()
	req := gateProbe(t, method, grantTarget(target, spelling, token), "root", false)
	if spelling.header != nil {
		req.Header["X-Request-Payload-Grant"] = spelling.header
	}
	return req
}

func requireRefusedBeforeTheStore(t *testing.T, store *grantCarrierStore, rec *httptest.ResponseRecorder, spelling grantSpelling, token string) {
	t.Helper()
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, "{\"error\":\"invalid payload_grant: "+spelling.reason+"\"}\n", rec.Body.String())
	require.Empty(t, store.callsSoFar(), "a refused spelling must stop before the grant, row and stream seams")
	require.Empty(t, store.tokens, "no seam may be asked for a refused grant")
	require.Empty(t, store.journalledRedemptions(), "a refused spelling is no redemption and is not journalled as one")
	require.True(t, grantAlive(store.mockStore, token), "a refused spelling must not burn the grant")
	require.NotContains(t, rec.Body.String(), `"arguments"`, "a refused spelling must not answer with the row")
}

// spelledIssues returns the table built over two real grants, with the
// tokens the test issued.
func spelledIssues(t *testing.T, h *AdminHandlers) ([]grantSpelling, string, string) {
	t.Helper()
	token := issueExportGrant(t, h, disclosureIssueBody)
	other := issueExportGrant(t, h, disclosureIssueBody)
	return grantSpellings(token, other), token, other
}

const detailRoute = "/api/organizations/{id}/requests/{request_id}"
const exportRoute = "/api/organizations/{id}/requests/export"
const exportTarget = "/api/organizations/org-1/requests/export?request_id=req-1"

// The detail read refuses every other spelling of the grant before the
// store, the consume and the journal — bare, and behind the production
// gates — and passes the issued spelling through unchanged.
func TestDetailPayloadGrantIsRedeemedInOneSpellingOnly(t *testing.T) {
	for i, template := range spellingTemplates() {
		t.Run(template.name, func(t *testing.T) {
			store := newGrantCarrierStore()
			h := New(store, disclosureTestSessionKey, "", nil)
			t.Cleanup(h.Stop)
			rows, token, other := spelledIssues(t, h)
			spelling := rows[i]

			rec := httptest.NewRecorder()
			wrapWithParams(h.apiOrgRequestDetail(), detailRoute)(
				rec, rootGrantRequest(http.MethodGet, disclosureDetailTarget, spelling, token))
			requireRefusedBeforeTheStore(t, store, rec, spelling, token)
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

			routed := httptest.NewRecorder()
			h.SetupRouter().ServeHTTP(routed, routedGrantRequest(t, http.MethodGet, disclosureDetailTarget, spelling, token))
			require.Equal(t, rec.Code, routed.Code, routed.Body.String())
			require.Equal(t, rec.Body.String(), routed.Body.String())
			require.Equal(t, "no-store", routed.Header().Get("Cache-Control"), "a refused spelling stays out of caches")
			require.True(t, grantAlive(store.mockStore, other), "no other grant is touched")
		})
	}

	t.Run("the issued spelling passes through unchanged", func(t *testing.T) {
		store := newGrantCarrierStore()
		h := New(store, disclosureTestSessionKey, "", nil)
		t.Cleanup(h.Stop)
		token := issueExportGrant(t, h, disclosureIssueBody)
		issued := grantSpelling{name: "issued", query: func(tok string) string { return "payload_grant=" + tok }}

		rec := httptest.NewRecorder()
		wrapWithParams(h.apiOrgRequestDetail(), detailRoute)(rec, rootGrantRequest(http.MethodGet, disclosureDetailTarget, issued, token))

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, []string{"peek", "read", "consume"}, store.callsSoFar())
		require.Equal(t, []string{token, token}, store.tokens, "the store is asked for the grant exactly as issued")
		require.Equal(t, []string{"request_detail"}, store.journalledRedemptions())
		require.False(t, grantAlive(store.mockStore, token), "the issued spelling consumes the grant exactly once")
	})

	// A blank carrier is "no grant from this carrier": the usable grant in
	// the other one still redeems.
	t.Run("an empty header beside the query grant", func(t *testing.T) {
		store := newGrantCarrierStore()
		h := New(store, "", "", nil)
		t.Cleanup(h.Stop)
		token := issueExportGrant(t, h, disclosureIssueBody)

		rec := httptest.NewRecorder()
		wrapWithParams(h.apiOrgRequestDetail(), detailRoute)(rec, rootGrantRequest(http.MethodGet, disclosureDetailTarget,
			grantSpelling{header: []string{""}, query: func(tok string) string { return "payload_grant=" + tok }}, token))

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, []string{token, token}, store.tokens)
		require.False(t, grantAlive(store.mockStore, token), "the usable grant redeems once")
	})

	t.Run("an empty pair beside the header grant", func(t *testing.T) {
		store := newGrantCarrierStore()
		h := New(store, "", "", nil)
		t.Cleanup(h.Stop)
		token := issueExportGrant(t, h, disclosureIssueBody)

		rec := httptest.NewRecorder()
		wrapWithParams(h.apiOrgRequestDetail(), detailRoute)(rec, rootGrantRequest(http.MethodGet, disclosureDetailTarget,
			grantSpelling{header: []string{token}, query: func(string) string { return "payload_grant=" }}, token))

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, []string{token, token}, store.tokens)
		require.False(t, grantAlive(store.mockStore, token), "the usable grant redeems once")
	})
}

// The export reads the same two carriers under the same rule.
func TestExportPayloadGrantIsRedeemedInOneSpellingOnly(t *testing.T) {
	for i, template := range spellingTemplates() {
		t.Run(template.name, func(t *testing.T) {
			store := newGrantCarrierStore()
			h := New(store, "", "", nil)
			t.Cleanup(h.Stop)
			rows, token, _ := spelledIssues(t, h)
			spelling := rows[i]

			rec := httptest.NewRecorder()
			wrapWithParams(h.apiOrgRequestExport(), exportRoute)(rec, rootGrantRequest(http.MethodGet, exportTarget, spelling, token))
			requireRefusedBeforeTheStore(t, store, rec, spelling, token)
		})
	}

	t.Run("the issued spelling passes through unchanged", func(t *testing.T) {
		store := newGrantCarrierStore()
		h := New(store, "", "", nil)
		t.Cleanup(h.Stop)
		token := issueExportGrant(t, h, disclosureIssueBody)
		issued := grantSpelling{name: "issued", query: func(tok string) string { return "payload_grant=" + tok }}

		rec := httptest.NewRecorder()
		wrapWithParams(h.apiOrgRequestExport(), exportRoute)(rec, rootGrantRequest(http.MethodGet, exportTarget, issued, token))

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, []string{"peek", "list", "consume", "stream"}, store.callsSoFar())
		require.Equal(t, []string{token, token}, store.tokens, "the store is asked for the grant exactly as issued")
		require.False(t, grantAlive(store.mockStore, token), "the issued spelling consumes the grant exactly once")
	})
}
