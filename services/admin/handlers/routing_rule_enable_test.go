package handlers

// The rule toggle against a store without the CAS capability: an asserted
// toggle is refused with 501 and never degraded to the unconditional write,
// while the same store still applies the plain toggle — the refusal is
// about the precondition, not a broken store.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noCASStore satisfies StoreInterface and the audit journal but lacks the
// CASStore capability: the embedded interfaces keep the mock's preconditioned
// methods out of the method set. plainCalls counts the unconditional update,
// the write a degraded toggle would fall back to.
type noCASStore struct {
	StoreInterface
	AuditJournalStore
	plainCalls int
}

func (s *noCASStore) UpdateRoutingRuleEnabled(ctx context.Context, id string, enabled bool) error {
	s.plainCalls++
	return s.StoreInterface.UpdateRoutingRuleEnabled(ctx, id, enabled)
}

// putRuleToggle PUTs body to the toggle of an ENABLED rule on a store without
// the CAS capability, and returns the response and both store layers.
func putRuleToggle(t *testing.T, body string) (*httptest.ResponseRecorder, *noCASStore, *mockStore) {
	t.Helper()
	base := newMockStore()
	base.rules["rule-1"] = &adminstore.RoutingRule{ID: "rule-1", OrgID: "org-1", Enabled: true}
	store := &noCASStore{StoreInterface: base, AuditJournalStore: base}
	h := newTestAdminHStore(store)
	w := serveHandlerWithParams(t, h.UpdateRoutingRuleEnabled(), "/api/rules/{id}/enable", "PUT", "/api/rules/rule-1/enable", strings.NewReader(body))
	return w, store, base
}

func TestUpdateRoutingRuleEnabled_StoreWithoutCAS(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantStatus int
		// What the request left behind: an applied-toggle response, the
		// stored enabled bit, plain update calls and journal entries.
		wantApplied bool
		wantStored  bool
		wantPlain   int
		wantJournal int
	}{
		{name: "matching expectation is refused", body: `{"enabled":false,"expected_enabled":true}`, wantStatus: http.StatusNotImplemented, wantStored: true},
		{name: "stale expectation is refused alike", body: `{"enabled":false,"expected_enabled":false}`, wantStatus: http.StatusNotImplemented, wantStored: true},
		{name: "no expectation still applies the plain toggle", body: `{"enabled":false}`, wantStatus: http.StatusOK, wantApplied: true, wantPlain: 1, wantJournal: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, store, base := putRuleToggle(t, tc.body)
			var resp map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), "response %s", w.Body.String())
			_, applied := resp["status"]

			assert.Equal(t, tc.wantStatus, w.Code, "response %s", w.Body.String())
			assert.Equal(t, tc.wantApplied, applied, "only an applied toggle answers with a status")
			assert.Equal(t, tc.wantStored, base.rules["rule-1"].Enabled, "the stored enabled bit afterwards")
			assert.Equal(t, tc.wantPlain, store.plainCalls, "plain (unconditional) update calls")
			entries := auditEntries(base)
			assert.Len(t, entries, tc.wantJournal, "journaled audit entries")
			for _, e := range entries {
				assert.Equal(t, "update", e.Action)
				assert.Equal(t, "routing_rule", e.Resource)
			}
		})
	}
}
