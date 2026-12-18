package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/policy"
	"github.com/reireirei/yabanin/pkg/retry"
	"github.com/reireirei/yabanin/pkg/router"
	"github.com/reireirei/yabanin/pkg/upstream"
)

const (
	residencyAdmissionOrgSG = "00000000-0000-4000-8000-000000000001"
	residencyAdmissionOrgIN = "00000000-0000-4000-8000-000000000002"
	residencyAdmissionOrgID = "00000000-0000-4000-8000-000000000003"
	residencyAdmissionOrgJP = "00000000-0000-4000-8000-000000000004"
)

func TestChatCompletions_ResidencyPackAdmission(t *testing.T) {
	var calls atomic.Int32
	endpoint := residencyAdmissionUpstream(t, &calls)
	packDir, err := filepath.Abs(t.TempDir())
	require.NoError(t, err)
	t.Setenv("YABANIN_RESIDENCY_PACK_DIR", packDir)
	packPath := filepath.Join(packDir, "sg_pdpa_mas.json")
	original, err := os.ReadFile("../../packs/residency/sg_pdpa_mas.json")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(packPath, original, 0o600))
	t.Setenv("YABANIN_RESIDENCY_PACK_PINS", fmt.Sprintf("sg_pdpa_mas=%x", sha256.Sum256(original)))

	reg, err := loadResidencyPacks(config.Gateway{}, true)
	require.NoError(t, err)
	require.NotNil(t, reg)
	running := residencyAdmissionGateway(reg, endpoint)
	allowSG := residencyAdmissionCase{org: residencyAdmissionOrgSG, model: "residency-sg", status: http.StatusOK, region: "SG", pack: residencyTestSG}
	denyUS := residencyAdmissionCase{org: residencyAdmissionOrgSG, model: "residency-us", status: http.StatusForbidden}
	allowIN := residencyAdmissionCase{org: residencyAdmissionOrgIN, model: "residency-sg", status: http.StatusOK, region: "IN", pack: residencyTestIN}
	t.Run("original-pin", func(t *testing.T) {
		allowSG.check(t, running, &calls)
		denyUS.check(t, running, &calls)
		allowIN.check(t, running, &calls)
	})

	oldList := []byte(`"allowed_jurisdictions": ["SG", "EU"]`)
	require.Equal(t, 1, bytes.Count(original, oldList))
	updated := bytes.Replace(original, oldList, []byte(`"allowed_jurisdictions": ["US"]`), 1)
	require.NotEqual(t, original, updated)
	require.NoError(t, os.WriteFile(packPath, updated, 0o600))
	t.Run("running-snapshot", func(t *testing.T) {
		denyUS.check(t, running, &calls)
		allowSG.check(t, running, &calls)
	})

	_, err = loadResidencyPacks(config.Gateway{}, true)
	require.Error(t, err, "reopening the changed pack with the original pin must fail")

	t.Setenv("YABANIN_RESIDENCY_PACK_PINS", fmt.Sprintf("sg_pdpa_mas=%x", sha256.Sum256(updated)))
	reg, err = loadResidencyPacks(config.Gateway{}, true)
	require.NoError(t, err)
	require.NotNil(t, reg)
	restarted := residencyAdmissionGateway(reg, endpoint)
	t.Run("updated-pin", func(t *testing.T) {
		residencyAdmissionCase{org: residencyAdmissionOrgSG, model: "residency-us", status: http.StatusOK, region: "SG", pack: residencyTestSG}.check(t, restarted, &calls)
		residencyAdmissionCase{org: residencyAdmissionOrgSG, model: "residency-sg", status: http.StatusForbidden}.check(t, restarted, &calls)
		allowIN.check(t, restarted, &calls)
	})
}

func TestChatCompletions_ResidencyDefaultAdmission(t *testing.T) {
	stageResidencyPackAssets(t)
	reg := requireResidencyPackLoad(t, "", "")
	var calls atomic.Int32
	gw := residencyAdmissionGateway(reg, residencyAdmissionUpstream(t, &calls))
	allowSG := residencyAdmissionCase{org: residencyAdmissionOrgSG, model: "residency-sg", status: http.StatusOK, region: "SG", pack: residencyTestSG}
	allowSG.check(t, gw, &calls)
	residencyAdmissionCase{org: residencyAdmissionOrgIN, model: "residency-sg", status: http.StatusOK, region: "IN", pack: residencyTestIN}.check(t, gw, &calls)
	residencyAdmissionCase{org: residencyAdmissionOrgSG, model: "residency-us", status: http.StatusForbidden}.check(t, gw, &calls)

	closedPool, err := pgxpool.New(t.Context(), "postgres://fixture@127.0.0.1/fixture?sslmode=disable&pool_min_conns=0")
	require.NoError(t, err)
	closedPool.Close()
	log := testLogger()
	w := &gatewayWiring{l: log, adminStore: adminstore.New(closedPool, log, nil), residency: reg}
	gw.residencyEnforcer = w.residencyEnforcer()
	residencyAdmissionCase{org: allowSG.org, model: allowSG.model, status: http.StatusForbidden}.check(t, gw, &calls)
}

func residencyAdmissionUpstream(t *testing.T, calls *atomic.Int32) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func residencyAdmissionGateway(reg *policy.Registry, endpoint string) *gateway {
	res := stubModelResolver{
		"residency-sg": {ModelName: "residency-sg", Provider: "openai", Region: "SG", UpstreamURL: endpoint, Enabled: true},
		"residency-id": {ModelName: "residency-id", Provider: "openai", Region: "ID", UpstreamURL: endpoint, Enabled: true},
		"residency-jp": {ModelName: "residency-jp", Provider: "openai", Region: "JP", UpstreamURL: endpoint, Enabled: true},
		"residency-us": {ModelName: "residency-us", Provider: "openai", Region: "US", UpstreamURL: endpoint, Enabled: true},
	}
	regions := map[string]policy.Region{
		residencyAdmissionOrgSG: "SG", residencyAdmissionOrgIN: "IN",
		residencyAdmissionOrgID: "ID", residencyAdmissionOrgJP: "JP",
	}
	enforcer := policy.NewEnforcer(reg, func(_ context.Context, org string) policy.Region {
		return regions[org]
	}, nil, nil)
	gw := &gateway{}
	gw.cfg = config.Gateway{Provider: endpoint}
	gw.pool = upstream.NewPool(upstream.Options{BaseURL: endpoint})
	gw.retryPolicy = retry.Policy{MaxAttempts: 1}
	gw.log = slog.Default()
	gw.invocations = &fakeInvocationStore{}
	gw.res = res
	gw.fallback = router.NewFallbackExecutor(res, 1, nil)
	gw.residencyEnforcer = enforcer
	return gw
}

type residencyAdmissionCase struct {
	org, model   string
	status       int
	region, pack string
}

func (tc residencyAdmissionCase) check(t *testing.T, gw *gateway, calls *atomic.Int32) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions",
		strings.NewReader(string(nonStreamBody(tc.model, "Hello"))))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Org-Id", tc.org)
	rec := httptest.NewRecorder()
	before := calls.Load()
	gw.chatCompletions(rec, req)
	gotCalls := calls.Load() - before
	assert.Equal(t, tc.status, rec.Code, "%s requesting %s: %s", tc.org, tc.model, rec.Body.String())
	if tc.status == http.StatusForbidden {
		assert.Zero(t, gotCalls, "residency denial must not reach upstream")
		assert.Contains(t, rec.Body.String(), "residency_policy_violation")
		return
	}
	assert.Equal(t, int32(1), gotCalls, "allowed request must reach upstream exactly once")
	assert.Equal(t, tc.region, rec.Header().Get("X-Residency-Region"))
	assert.Equal(t, tc.pack, rec.Header().Get("X-Residency-Pack"))
}
