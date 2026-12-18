package handlers

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPolicyPackJapanRoutes(t *testing.T) {
	secret := rand.Text()
	h := New(newMockStore(), secret, "", []string{})
	packs := &mockPolicyPackStore{}
	residency := &mockOrgResidency{}
	h.SetPolicyPackStore(packs)
	h.SetOrgResidencyStore(residency)
	router := h.SetupRouter()

	orgID := uuid.New()
	orgPath := "/api/organizations/" + orgID.String()
	packPath := orgPath + "/policy-packs/"
	residencyPath := orgPath + "/residency"
	const packBody = `{"config":{}}`
	const residencyBody = `{"residency_region":"JP"}`

	put := func(t *testing.T, isRoot bool, path, body string, wantStatus int) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPut, path, strings.NewReader(body))
		req.AddCookie(makeSessionCookie(isRoot, secret))
		req.AddCookie(&http.Cookie{
			Name:     "yabanin_csrf_token",
			Value:    "test-csrf",
			Secure:   true,
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
		req.Header.Set("X-CSRF-Token", "test-csrf")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, wantStatus, w.Code, "response: %s", w.Body.String())
	}

	for _, tc := range []struct {
		name       string
		isRoot     bool
		path       string
		body       string
		wantStatus int
	}{
		{"nonroot_policy_pack", false, packPath + "JP", packBody, http.StatusForbidden},
		{"nonroot_residency", false, residencyPath, residencyBody, http.StatusForbidden},
		{"lowercase_policy_pack", true, packPath + "jp", packBody, http.StatusBadRequest},
		{"lowercase_residency", true, residencyPath, `{"residency_region":"jp"}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			put(t, tc.isRoot, tc.path, tc.body, tc.wantStatus)
			require.Empty(t, packs.upserts)
			require.Zero(t, residency.calls)
			require.Empty(t, residency.set)
		})
	}

	t.Run("root_policy_pack_defaults", func(t *testing.T) {
		put(t, true, packPath+"JP", packBody, http.StatusOK)
		require.Len(t, packs.upserts, 1)
		saved := packs.upserts[0]
		require.Equal(t, &orgID, saved.OrgID)
		require.Equal(t, "JP", saved.Region)
		require.Equal(t, "jp_appi", saved.PackID)
		require.True(t, saved.Enabled)
		require.Zero(t, residency.calls, "pack writes do not select an organization region")
	})

	t.Run("root_residency_sets_japan", func(t *testing.T) {
		put(t, true, residencyPath, residencyBody, http.StatusOK)
		require.Equal(t, 1, residency.calls)
		require.Equal(t, "JP", residency.set)
	})
}
