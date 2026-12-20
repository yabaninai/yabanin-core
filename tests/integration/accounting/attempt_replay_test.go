//go:build integration

package accounting

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func (s *stand) requireSingleRecoveredAttempt(t *testing.T, inv string) string {
	t.Helper()
	org := s.oracleDB.orgID
	require.Equal(t, 1, s.oracleCount(t, `SELECT count(*) FROM request_attempts WHERE org_id=$1 AND invocation_id=$2`, org, inv))
	row, ok := s.oracleQueryRowString(t, `SELECT to_jsonb(a)::text FROM request_attempts a JOIN request_attempt_sets s USING(org_id,invocation_id) JOIN request_logs l ON l.id=s.row_key AND l.org_id=s.org_id AND l.invocation_id=s.invocation_id WHERE a.org_id=$1 AND a.invocation_id=$2 AND ordinal=1 AND hop=1 AND pass=1 AND http_status=200 AND outcome='executed' AND termination='completed' AND candidate_id=$3`, org, inv, s.model)
	require.True(t, ok, "the committed fact must recover the witnessed call on the exact parent")
	return row
}

// Hold XACK only on this stand's disposable Redis. The original delivery
// commits and remains pending across loggerd process replacement.
func TestAccountingPostgresAttemptRestartReplay(t *testing.T) {
	s := startStand(t)
	s.controlRequest(t, "attempt-pre")
	rdb := s.redisClient(t)
	s.requireGroupDrainedWithin(t, rdb, 30*time.Second)
	group := s.observedConsumerGroup(t, rdb)
	rid := s.reqPrefix + "attempt-retry"
	before := s.fixture.Snapshot()
	setAttemptAck(t, rdb, false)
	defer setAttemptAck(t, rdb, true)
	s.serveRetryStream(t, rid)
	s.waitForRecoveredBilling(t, rid, 30*time.Second)
	entries := s.findStreamEntries(t, rdb, rid)
	require.Len(t, entries, 1)
	id := entries[0].ID
	s.requireInboxClaimsCommitted(t, rdb, []string{id})
	state := s.requireRetryAttempts(t, rid)
	pending := s.attemptPending(t, rdb, group, id)
	require.Len(t, pending, 1)
	require.Equal(t, id, pending[0].ID)
	s.stopLoggerd()
	claims := attemptCommandCalls(t, rdb, "xclaim")
	acks := attemptCommandCalls(t, rdb, "xack")
	setAttemptAck(t, rdb, true)
	s.restartLoggerd()
	s.requireGroupDrainedWithin(t, rdb, 11*time.Minute)
	require.Equal(t, claims+1, attemptCommandCalls(t, rdb, "xclaim"), "the isolated group reclaimed its only pending entry")
	require.Equal(t, acks+1, attemptCommandCalls(t, rdb, "xack"))
	require.Empty(t, s.attemptPending(t, rdb, group, id))
	require.Equal(t, state, s.requireRetryAttempts(t, rid))
	require.Len(t, s.findStreamEntries(t, rdb, rid), 1)
	s.assertNoRetryCarrier(t, rdb, rid)
	require.Equal(t, fixtureTotals{arrivals: 2, dispatches: 2, receipts: 2}, s.fixture.Since(before))
	s.requireWalletChargedExactlyOnce(t, rid, s.oracleDB.orgID, "after attempt replay")
}

func attemptCommandCalls(t *testing.T, rdb *redis.Client, command string) int {
	t.Helper()
	stats, err := rdb.Info(t.Context(), "commandstats").Result()
	require.NoError(t, err)
	for line := range strings.SplitSeq(stats, "\n") {
		if rest, ok := strings.CutPrefix(line, "cmdstat_"+command+":calls="); ok {
			var calls int
			_, err := fmt.Sscanf(rest, "%d", &calls)
			require.NoError(t, err)
			return calls
		}
	}
	return 0
}

func setAttemptAck(t *testing.T, rdb *redis.Client, allow bool) {
	t.Helper()
	permission := "-xack"
	if allow {
		permission = "+xack"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, rdb.Do(ctx, "ACL", "SETUSER", "default", permission).Err())
}

func (s *stand) attemptPending(t *testing.T, rdb *redis.Client, group, id string) []redis.XPendingExt {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rows, err := rdb.XPendingExt(ctx, &redis.XPendingExtArgs{Stream: s.eventStream, Group: group, Start: id, End: id, Count: 1}).Result()
	require.NoError(t, err)
	return rows
}

func (s *stand) serveRetryStream(t *testing.T, rid string) {
	t.Helper()
	f := s.fixture
	f.mu.Lock()
	f.failFirstChat = rid
	f.mu.Unlock()
	f.Hold(rid)
	defer f.ReleaseAll()
	released := make(chan bool, 1)
	go func() {
		witnessed := f.WaitForDispatch(rid, 10*time.Second)
		time.Sleep(2 * time.Millisecond)
		f.ReleaseAll()
		released <- witnessed
	}() // move the first end beyond v1's sub-ms unknown range
	status, body, err := s.chatFull(t, rid, 30*time.Second, chatOptions{stream: true, content: rid})
	require.True(t, <-released)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	require.Contains(t, body, fixtureAssistantContent)
	require.Contains(t, body, "data: [DONE]")
	f.mu.Lock()
	defer f.mu.Unlock()
	var answers []int
	for _, r := range f.receipts {
		if r.RequestID == rid {
			answers = append(answers, r.Status)
		}
	}
	require.Equal(t, []int{503, 200}, answers)
}

func (s *stand) requireRetryAttempts(t *testing.T, rid string) string {
	t.Helper()
	org := s.oracleDB.orgID
	admissions := s.oracleAdmissions(t, rid, org)
	require.Len(t, admissions, 1)
	inv := admissions[0].InvocationID
	require.Equal(t, 1, s.oracleRequestLogCount(t, rid, org))
	require.Equal(t, 1, s.oracleTerminalFactsCount(t, rid, org))
	require.Equal(t, 1, s.oracleCount(t, `SELECT count(*) FROM request_attempt_sets s JOIN request_logs l ON (l.id,l.org_id,l.invocation_id)=(s.row_key,s.org_id,s.invocation_id) WHERE s.org_id=$1 AND s.invocation_id=$2 AND s.coverage='complete' AND l.request_id=$3`, org, inv, rid))
	const scoped = ` FROM request_attempts WHERE org_id=$1 AND invocation_id=$2`
	require.Equal(t, 2, s.oracleCount(t, `SELECT count(*)`+scoped, org, inv))
	require.Equal(t, 2, s.oracleCount(t, `SELECT count(*)`+scoped+` AND candidate_id=$3 AND model_requested=$3 AND hop=1 AND outcome='executed' AND NOT no_send AND end_ms IS NOT NULL AND (ordinal,pass,http_status,termination) IN ((1,1,503,'upstream_error'),(2,2,200,'completed'))`, org, inv, s.model))
	state, ok := s.oracleQueryRowString(t, `SELECT jsonb_agg(to_jsonb(request_attempts) ORDER BY ordinal)::text`+scoped, org, inv)
	require.True(t, ok)
	return state
}
