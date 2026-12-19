//go:build integration

package accounting

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	legalProfile     = "legal_privilege@3e9236429727eabff244685b260f326188d0937ae3a3569c62a312e3d9e9d424"
	educationProfile = "education_ferpa@67fad89602578ea42165400d304376ca6f8c7d2bde322f19ab3547b485e19612"
	verticalCounter  = "gateway_vertical_chat_outcomes_total"
)

func TestVerticalProfileDelivery(t *testing.T) {
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", "")
	t.Setenv("YABANIN_VERTICAL_PACK_DIR", "")
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", "")
	metrics := configureVerticalMetrics(t)
	s := startStand(t)
	s.seedSecondOrg(t)
	orgA, orgB := s.oracleDB.orgID, s.orgB.orgID
	require.NotEqual(t, orgA, orgB)

	const privileged = "Summarize these attorney-client notes"
	const school = "Summarize this student record"
	before := s.fixture.Snapshot()
	s.controlRequestOpts(t, "inactive", orgA, chatOptions{content: privileged, apiKey: s.apiKey})

	// Keep the fixture, database, Redis and logger running across the assignment changes.
	s.killGatewaySIGKILL()
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", orgA+"="+legalProfile+","+orgA+"="+educationProfile)
	s.restartGateway()
	denied := []string{
		s.requireVerticalDenial(t, privileged, false),
		s.requireVerticalDenial(t, privileged, true),
	}
	s.controlRequestOpts(t, "neighbor-legal", orgB, chatOptions{content: privileged, apiKey: s.orgB.apiKey, stream: true})
	s.controlRequestOpts(t, "neutral", orgA, chatOptions{content: "Summarize these meeting notes", apiKey: s.apiKey})
	s.controlRequestOpts(t, "neighbor-school", orgB, chatOptions{content: school, apiKey: s.orgB.apiKey})
	metrics.check(t, verticalCounter+`{outcome="denied"} 2`)
	s.controlRequestOpts(t, "annotated", orgA, chatOptions{content: school, apiKey: s.apiKey})
	metrics.check(t, verticalCounter+`{outcome="denied"} 2`, verticalCounter+`{outcome="annotated"} 1`)

	s.killGatewaySIGKILL()
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", "")
	s.restartGateway()
	s.controlRequestOpts(t, "restored", orgA, chatOptions{content: privileged, apiKey: s.apiKey})
	s.controlRequestOpts(t, "restored-school", orgA, chatOptions{content: school, apiKey: s.apiKey})
	metrics.check(t)
	s.requireGroupDrainedWithin(t, s.redisClient(t), 2*time.Minute)
	s.requireNoLateContactOrRetroBilling(t, denied)
	s.fixture.VerifyEvidence()
	require.Equal(t, fixtureTotals{arrivals: 7, dispatches: 7, receipts: 7}, s.fixture.Since(before))
}

func (s *stand) requireVerticalDenial(t *testing.T, content string, stream bool) string {
	t.Helper()
	rid := fmt.Sprintf("%svertical-denied-%t", s.reqPrefix, stream)
	before := s.fixture.Snapshot()
	status, body, err := s.chatFull(t, rid, 30*time.Second, chatOptions{content: content, stream: stream, apiKey: s.apiKey})
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, status)
	require.JSONEq(t, `{"error":{"type":"permission_denied_error","message":"compliance check failed"}}`, body)
	s.requireZeroContact(t, "vertical", rid, before)
	return rid
}

type verticalMetrics struct {
	addr, bearer string
}

func configureVerticalMetrics(t *testing.T) verticalMetrics {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gateway.yaml")
	require.NoError(t, os.WriteFile(path, []byte("gateway:\n  metrics_enabled: true\n"), 0o600))
	m := verticalMetrics{addr: fmt.Sprintf("127.0.0.1:%d", freePort(t)), bearer: newRunID(t)}
	t.Setenv("YABANIN_CONFIG", path)
	t.Setenv("YABANIN_GATEWAY_ADMIN", m.addr)
	t.Setenv("YABANIN_METRICS_BEARER_KEY", m.bearer)
	return m
}

func (m verticalMetrics) check(t *testing.T, expected ...string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+m.addr+"/metrics", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+m.bearer)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	const limit = 4 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	require.NoError(t, err)
	require.LessOrEqual(t, len(body), limit)
	require.Contains(t, string(body), "# TYPE go_goroutines gauge")
	var got []string
	for line := range strings.SplitSeq(string(body), "\n") {
		if strings.HasPrefix(line, verticalCounter) {
			got = append(got, line)
		}
	}
	require.ElementsMatch(t, expected, got)
}

func TestVerticalInstalledStartupInventory(t *testing.T) {
	t.Setenv("YABANIN_VERTICAL_ASSIGNMENTS", "")
	t.Setenv("YABANIN_VERTICAL_PACK_DIR", "")
	t.Setenv("YABANIN_VERTICAL_PACK_PINS", "")
	t.Setenv("YABANIN_VERTICAL_ASSETS", "")
	require.NoError(t, os.Unsetenv("YABANIN_VERTICAL_ASSETS"))
	s := startStand(t)
	s.killGatewaySIGKILL()
	s.gatewayEnv = slices.DeleteFunc(s.gatewayEnv, func(entry string) bool {
		return strings.HasPrefix(entry, "YABANIN_VERTICAL_ASSETS=")
	})
	dir := installVerticalStartupFixtures(t, s)
	for _, id := range []string{"carbon_brsr", "defense_itar", "finance_rbi", "halal_bpjph", "healthcare_phi"} {
		t.Run(id, func(t *testing.T) { requireVerticalStartupRefusals(t, s, dir, id) })
	}
	s.restartGateway()
}

func installVerticalStartupFixtures(t *testing.T, s *stand) string {
	t.Helper()
	dest := filepath.Join(filepath.Dir(s.binary), "packs", "verticals")
	require.NoError(t, os.MkdirAll(dest, 0o755))
	source := filepath.Join(repoRoot(t), "packs", "verticals")
	for _, id := range []string{"carbon_brsr", "defense_itar", "education_ferpa", "finance_rbi", "halal_bpjph", "healthcare_phi", "legal_privilege"} {
		name := id + ".json"
		data, err := os.ReadFile(filepath.Join(source, name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dest, name), data, 0o644))
	}
	return dest
}

func requireVerticalStartupRefusals(t *testing.T, s *stand, dir, id string) {
	t.Helper()
	path := filepath.Join(dir, id+".json")
	data, err := os.ReadFile(filepath.Clean(path))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.WriteFile(path, data, 0o644)) })
	t.Run("missing", func(t *testing.T) {
		require.NoError(t, os.Remove(path))
		assertVerticalStartupRefusal(t, s, id, "file unavailable")
	})
	t.Run("tampered", func(t *testing.T) {
		require.NoError(t, os.WriteFile(path, append(slices.Clone(data), '\n'), 0o644))
		assertVerticalStartupRefusal(t, s, id, "digest mismatch")
	})
}

func assertVerticalStartupRefusal(t *testing.T, s *stand, id, reason string) {
	t.Helper()
	out, err := s.runCmd(30*time.Second, s.gatewayEnv, nil, "gateway")
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "gateway did not refuse startup")
	require.Equal(t, 1, exit.ExitCode(), "expected orderly startup refusal")
	require.Contains(t, string(out), "vertical pack "+id+": vertical profile: "+reason)
}
