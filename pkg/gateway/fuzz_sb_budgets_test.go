package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func fuzzSbGapBudgets(f *fuzzSeedRegistrar) {
	sbGapDispatch(f, sbGapTokenOff, sbGapTokenExpiry, sbGapTokenEviction, sbGapTokenWarning,
		sbGapSessionTokenCap, sbGapSessionUnpriced, sbGapSessionCostCap, sbGapSessionNoClient,
		sbGapSessionTokenReadError, sbGapSessionCostReadError, sbGapSessionSpendError)
}

func sbGapTokenOff(t *testing.T, task string) {
	t.Helper()
	b := NewTokenBudget(0, 0, time.Hour)
	b.now = fixedBudgetNow
	b.Record(TaskBudgetScope, "org-a", task, 1_000)
	require.Empty(t, b.task)
	require.Equal(t, budgetCheck{}, b.Check(TaskBudgetScope, "org-a", task))
}

func sbGapTokenExpiry(t *testing.T, task string) {
	t.Helper()
	b := NewTokenBudget(100, 0, time.Minute)
	now := fixedBudgetNow()
	b.now = func() time.Time { return now }
	b.Record(TaskBudgetScope, "org-a", task, 100)
	require.Equal(t, budgetCheck{Exceeded: true}, b.Check(TaskBudgetScope, "org-a", task))
	now = now.Add(2 * time.Minute)
	require.Equal(t, budgetCheck{}, b.Check(TaskBudgetScope, "org-a", task))
	require.Empty(t, b.task)
}

func sbGapTokenEviction(t *testing.T, task string) {
	t.Helper()
	b := NewTokenBudget(1, 0, time.Hour)
	b.maxPer = 4
	now := fixedBudgetNow()
	b.now = func() time.Time { return now }
	for _, suffix := range []string{"-oldest", "-old", "-recent", "-latest", "-new"} {
		b.Record(TaskBudgetScope, "org-a", task+suffix, 1)
		now = now.Add(time.Minute)
	}
	require.Len(t, b.task, 3)
	require.False(t, b.Check(TaskBudgetScope, "org-a", task+"-oldest").Exceeded)
	require.False(t, b.Check(TaskBudgetScope, "org-a", task+"-old").Exceeded)
	require.True(t, b.Check(TaskBudgetScope, "org-a", task+"-recent").Exceeded)
	require.True(t, b.Check(TaskBudgetScope, "org-a", task+"-latest").Exceeded)
	require.True(t, b.Check(TaskBudgetScope, "org-a", task+"-new").Exceeded)
}

func sbGapTokenWarning(t *testing.T, id string) {
	t.Helper()
	b := NewTokenBudget(100, 200, time.Hour)
	b.now = fixedBudgetNow
	gw := &gateway{tokenBudget: b}
	gw.recordTokenBudgetSpend("org-a", id, id, 80)
	require.Equal(t, int64(80), b.task[budgetKey{org: "org-a", id: id}].tokens)
	require.Equal(t, int64(80), b.session[budgetKey{org: "org-a", id: id}].tokens)
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", nil)
	require.True(t, gw.checkTokenBudget(rec, req, "org-a", id, id))
	require.Equal(t, "token budget at or above 80%", rec.Header().Get("X-Yabanin-Budget-Warning"))
	rec = httptest.NewRecorder()
	require.True(t, gw.checkTokenBudget(rec, req, "org-b", id, ""))
	require.Empty(t, rec.Header().Get("X-Yabanin-Budget-Warning"))
}

func sbGapSessionRequest(t *testing.T, p principal) *http.Request {
	t.Helper()
	return httptest.NewRequestWithContext(withPrincipal(t.Context(), p), http.MethodPost, "/v1/messages", nil)
}

func sbGapSessionReject(t *testing.T, gw *gateway, req *http.Request) {
	t.Helper()
	rec := httptest.NewRecorder()
	require.False(t, gw.checkSessionBudget(rec, req))
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, "false", rec.Header().Get("x-should-retry"))
	require.Equal(t, "session key budget exceeded", paidUnaryEnvelope(t, rec).Message)
}

func sbGapSessionTokenCap(t *testing.T, id string) {
	t.Helper()
	maxTokens := int64(10)
	gw := &gateway{sessionKV: &memSessionKV{n: map[string]int64{"yb:skey:" + id + ":tok": 10}}}
	sbGapSessionReject(t, gw, sbGapSessionRequest(t, principal{SessionKeyID: id, SessionMaxTokens: &maxTokens}))
}

func sbGapSessionUnpriced(t *testing.T, id string) {
	t.Helper()
	maxTokens, maxCost := int64(10), 1.0
	ctx := withPrincipal(t.Context(), principal{SessionKeyID: id, SessionMaxTokens: &maxTokens, SessionMaxCostUSD: &maxCost})
	kv := &memSessionKV{}
	gw := &gateway{sessionKV: kv}
	rec := httptest.NewRecorder()
	gw.recordSessionSpend(ctx, rec, 3, 9.25, false)
	require.Equal(t, "unpriced_requests", rec.Header().Get("X-Yabanin-Budget-Warning"))
	require.Equal(t, map[string]int64{"yb:skey:" + id + ":tok": 3, "yb:skey:" + id + ":ucost": 0}, kv.n)
}

func sbGapSessionCostCap(t *testing.T, id string) {
	t.Helper()
	maxCost := 0.25
	kv := &memSessionKV{}
	gw := &gateway{sessionKV: kv}
	req := sbGapSessionRequest(t, principal{SessionKeyID: id, SessionMaxCostUSD: &maxCost, SessionExpiresAt: time.Now().Add(-time.Hour)})
	rec := httptest.NewRecorder()
	require.True(t, gw.checkSessionBudget(rec, req))
	require.Empty(t, rec.Body.String())
	gw.recordSessionSpend(req.Context(), rec, 0, 0.25, true)
	require.Equal(t, map[string]int64{"yb:skey:" + id + ":ucost": 250_000}, kv.n)
	require.Empty(t, rec.Header().Get("X-Yabanin-Budget-Warning"))
	sbGapSessionReject(t, gw, req)
}

func sbGapSessionNoClient(t *testing.T, id string) {
	t.Helper()
	var logs bytes.Buffer
	gw := &gateway{log: slog.New(slog.NewTextHandler(&logs, nil))}
	maxTokens := int64(10)
	req := sbGapSessionRequest(t, principal{SessionKeyID: id, SessionMaxTokens: &maxTokens})
	rec := httptest.NewRecorder()
	require.True(t, gw.checkSessionBudget(rec, req))
	require.Empty(t, rec.Body.String())
	gw.recordSessionSpend(req.Context(), rec, 10, 0, true)
	require.Contains(t, logs.String(), "session budget skipped; redis unavailable")
	require.Contains(t, logs.String(), "session budget record skipped; redis unavailable")
	require.Contains(t, logs.String(), "session_key_id="+id)
}

func sbGapSessionOffline(t *testing.T) (*gateway, *bytes.Buffer) {
	t.Helper()
	logs := new(bytes.Buffer)
	rdb := redis.NewClient(&redis.Options{
		MaxRetries:    -1,
		DialerRetries: 1,
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("session store offline")
		},
	})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	return &gateway{sessionKV: rdb, log: slog.New(slog.NewTextHandler(logs, nil))}, logs
}

func sbGapSessionTokenReadError(t *testing.T, id string) {
	t.Helper()
	maxTokens := int64(10)
	sbGapSessionReadError(t, principal{SessionKeyID: id, SessionMaxTokens: &maxTokens})
}

func sbGapSessionCostReadError(t *testing.T, id string) {
	t.Helper()
	maxCost := 1.0
	sbGapSessionReadError(t, principal{SessionKeyID: id, SessionMaxCostUSD: &maxCost})
}

func sbGapSessionReadError(t *testing.T, p principal) {
	t.Helper()
	gw, logs := sbGapSessionOffline(t)
	rec := httptest.NewRecorder()
	require.True(t, gw.checkSessionBudget(rec, sbGapSessionRequest(t, p)))
	require.Empty(t, rec.Body.String())
	require.Contains(t, logs.String(), "session budget read failed; redis unavailable")
	require.Contains(t, logs.String(), "session store offline")
	require.Contains(t, logs.String(), "session_key_id="+p.SessionKeyID)
}

func sbGapSessionSpendError(t *testing.T, id string) {
	t.Helper()
	gw, logs := sbGapSessionOffline(t)
	maxTokens, maxCost := int64(10), 1.0
	ctx := withPrincipal(t.Context(), principal{SessionKeyID: id, SessionMaxTokens: &maxTokens, SessionMaxCostUSD: &maxCost})
	rec := httptest.NewRecorder()
	gw.recordSessionSpend(ctx, rec, 5, 0.5, true)
	require.Empty(t, rec.Header().Get("X-Yabanin-Budget-Warning"))
	require.Contains(t, logs.String(), "session token record failed")
	require.Contains(t, logs.String(), "session cost record failed")
	require.Contains(t, logs.String(), "session store offline")
}
