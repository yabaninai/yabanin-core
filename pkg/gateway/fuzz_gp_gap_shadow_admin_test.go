package cli

import (
	"encoding/json"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/reireirei/yabanin/pkg/shadow"
	"github.com/stretchr/testify/require"
)

const gpGapAdminAuthFixture = "gp-fixture"

func fuzzGpGapShadowAdmin(f *fuzzSeedRegistrar) {
	f.Helper()
	gpGapDispatch(f, gpGapShadowAdminUnconfigured, gpGapShadowAdminRequiresConfiguredKey,
		gpGapShadowAdminRequiresBearer, gpGapShadowAdminRejectsWrongKey,
		gpGapShadowAdminRejectsBadBody, gpGapShadowAdminToggles, gpGapShadowJSONWriterFails)
}

func gpGapShadowAdminRequest(t *testing.T, router http.Handler, method, endpoint, bearer, body string) *httptest.ResponseRecorder {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "/admin/shadow/"+endpoint, strings.NewReader(body))
	require.NoError(t, err)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	require.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
	return recorder
}

func gpGapShadowAdminUnconfigured(t *testing.T, _ string) {
	t.Helper()
	router := mountShadowAdmin(t, newShadowTestGateway(t, gpGapAdminAuthFixture, false))
	want := `{"error":"shadow-mode is not configured (YABANIN_SHADOW_ENABLED=false)"}`
	status := gpGapShadowAdminRequest(t, router, http.MethodGet, "status", gpGapAdminAuthFixture, "")
	require.Equal(t, http.StatusConflict, status.Code)
	require.JSONEq(t, want, status.Body.String())
	toggle := gpGapShadowAdminRequest(t, router, http.MethodPost, "toggle", gpGapAdminAuthFixture, `{"enabled":false}`)
	require.Equal(t, http.StatusConflict, toggle.Code)
	require.JSONEq(t, want, toggle.Body.String())
}

func gpGapShadowAdminRequiresConfiguredKey(t *testing.T, _ string) {
	t.Helper()
	gpGapShadowMetrics(t)
	gw := newShadowTestGateway(t, "", true)
	router := mountShadowAdmin(t, gw)
	status := gpGapShadowAdminRequest(t, router, http.MethodGet, "status", gpGapAdminAuthFixture, "")
	require.Equal(t, http.StatusForbidden, status.Code)
	require.JSONEq(t, `{"error":"unauthorized"}`, status.Body.String())
}

func gpGapShadowAdminRequiresBearer(t *testing.T, _ string) {
	t.Helper()
	gpGapShadowMetrics(t)
	gw := newShadowTestGateway(t, gpGapAdminAuthFixture, true)
	router := mountShadowAdmin(t, gw)
	toggle := gpGapShadowAdminRequest(t, router, http.MethodPost, "toggle", "", `{"enabled":false}`)
	require.Equal(t, http.StatusForbidden, toggle.Code)
	require.JSONEq(t, `{"error":"unauthorized"}`, toggle.Body.String())
	require.True(t, gw.shadow.Enabled())
}

func gpGapShadowAdminRejectsWrongKey(t *testing.T, _ string) {
	t.Helper()
	gpGapShadowMetrics(t)
	router := mountShadowAdmin(t, newShadowTestGateway(t, gpGapAdminAuthFixture, true))
	status := gpGapShadowAdminRequest(t, router, http.MethodGet, "status", "wrong-fixture", "")
	require.Equal(t, http.StatusForbidden, status.Code)
	require.JSONEq(t, `{"error":"unauthorized"}`, status.Body.String())
}

func gpGapShadowAdminRejectsBadBody(t *testing.T, text string) {
	t.Helper()
	gpGapShadowMetrics(t)
	gw := newShadowTestGateway(t, gpGapAdminAuthFixture, true)
	router := mountShadowAdmin(t, gw)
	rec := gpGapShadowAdminRequest(t, router, http.MethodPost, "toggle", gpGapAdminAuthFixture, `{"note":"`+text+`"}`)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.JSONEq(t, `{"error":"body must be {\"enabled\": true|false}"}`, rec.Body.String())
	require.True(t, gw.shadow.Enabled())
}

func gpGapShadowAdminToggles(t *testing.T, _ string) {
	t.Helper()
	gpGapShadowMetrics(t)
	gw := newShadowTestGateway(t, gpGapAdminAuthFixture, true)
	router := mountShadowAdmin(t, gw)
	gpGapShadowAdminCheckStatus(t, gpGapShadowAdminRequest(t, router, http.MethodGet, "status", gpGapAdminAuthFixture, ""), true)
	gpGapShadowAdminCheckStatus(t, gpGapShadowAdminRequest(t, router, http.MethodPost, "toggle", gpGapAdminAuthFixture, `{"enabled":false}`), false)
	require.False(t, gw.shadow.Enabled())
	require.Zero(t, testutil.ToFloat64(shadow.Enabled))
	gpGapShadowAdminCheckStatus(t, gpGapShadowAdminRequest(t, router, http.MethodGet, "status", gpGapAdminAuthFixture, ""), false)
}

func gpGapShadowAdminCheckStatus(t *testing.T, rec *httptest.ResponseRecorder, enabled bool) {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), gpGapAdminAuthFixture)
	var got shadow.Status
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	_, err := time.Parse(time.DateOnly, got.Day)
	require.NoError(t, err)
	require.Equal(t, shadow.Status{Enabled: enabled, Model: "gpt-4o", SampleRate: 1, Timeout: 30 * time.Second, MaxConcurrent: 4, Day: got.Day}, got)
}

func gpGapShadowJSONWriterFails(t *testing.T, text string) {
	t.Helper()
	previous := slog.Default()
	output, flags := log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(output)
		log.SetFlags(flags)
	})
	logs := &g2LogHandler{}
	slog.SetDefault(slog.New(logs))
	w := newG2FailWriter()
	writeShadowJSON(w, http.StatusOK, map[string]string{"note": text})
	require.Equal(t, "application/json", w.Header().Get("Content-Type"))
	require.True(t, logs.find(slog.LevelError, "shadow admin: encode failed"))
}
