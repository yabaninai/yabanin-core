//go:build integration

package accounting

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
