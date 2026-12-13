package cli

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/stretchr/testify/require"
)

func fuzzAdGapRateLimit(f *fuzzSeedRegistrar) {
	f.Helper()
	adGapDispatch(f, adGapRateLimitsExpire, adGapRatePriorityExpires,
		adGapCapsSourceEnforce, adGapCapsSourceShadow, adGapCapsSpendEnforce, adGapCapsRedisEnforce,
		adGapCapsBudgetNotification, adGapCapsShadowWindowDown, adGapCapsOutputOnlyReconcile,
		adGapCapsNoOutputWindow, adGapReconcileNoChange, adGapReconcileNegativeUsage,
		adGapReconcileFault, adGapRateTPMDenial, adGapRateITPMDenial, adGapRateOTPMDenial,
		adGapRateRetryFloor, adGapRatePriorityClamp)
}

func adGapRateLimitsExpire(t *testing.T, text string) {
	t.Helper()
	src := &stubRateSource{limits: []adminstore.KeyRateScopeLimits{
		keyLimit(adminstore.RateLimitScopeKey, text, int64ptr(7), nil),
	}}
	rl := newKeyRateLimiter(&fakeRateScript{}, src, nil)
	rl.cache["expired\x00\x00org-1"] = rateLimitsCacheEntry{expires: time.Unix(1, 0)}
	limits := rl.limitsFor(t.Context(), text, "", "org-1")
	require.Len(t, limits, 1)
	require.Equal(t, text, limits[0].SubjectID)
	require.NotNil(t, limits[0].RPM)
	require.Equal(t, int64(7), *limits[0].RPM)
	require.NotContains(t, rl.cache, "expired\x00\x00org-1")
}

func adGapRatePriorityExpires(t *testing.T, text string) {
	t.Helper()
	src := &stubPrioritySource{priorities: map[string]int{text: 8}}
	rl := newKeyRateLimiter(&fakeRateScript{}, src, nil)
	rl.priorities = map[string]priorityCacheEntry{"expired": {priority: 9, expires: time.Unix(1, 0)}}
	require.Equal(t, 8, rl.priorityFor(t.Context(), text))
	require.NotContains(t, rl.priorities, "expired", "refresh must sweep dead keys")
	src.err = errors.New("priority store down")
	require.Equal(t, 8, rl.priorityFor(t.Context(), text), "unexpired cached priority survives a source outage")
	require.Equal(t, 5, rl.priorityFor(t.Context(), "new-key"), "unknown priority fails open to normal")
}

func adGapCapsSourceEnforce(t *testing.T, _ string) {
	t.Helper()
	script := &fakeRateScript{}
	rl := capsTestLimiter(script, &stubCapsSource{err: errors.New("caps source down")}, config.OrgCapsEnforce)
	adGapCapsUnavailable(t, rl)
	require.Zero(t, script.evalCount())
}

func adGapCapsSourceShadow(t *testing.T, _ string) {
	t.Helper()
	script := &fakeRateScript{}
	rl := capsTestLimiter(script, &stubCapsSource{err: errors.New("caps source down")}, config.OrgCapsShadow)
	before := metricValue(t, orgCapsWouldDenyTotal, orgCapsKindDependency)
	rec := capsRequest(t, rl, "org-1", `{}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Empty(t, rec.Body.String())
	require.Zero(t, script.evalCount())
	require.InDelta(t, before+1, metricValue(t, orgCapsWouldDenyTotal, orgCapsKindDependency), 0)
}

func adGapCapsSpendEnforce(t *testing.T, _ string) {
	t.Helper()
	script := &fakeRateScript{}
	rl := newKeyRateLimiter(script, &stubRateSource{}, nil)
	src := &fuzzAdmissionSource{caps: betaCaps("org-1"), spendErr: errors.New("spend query failed")}
	rl.caps = newOrgCapsEnforcer(script, src, config.OrgCapsEnforce, nil)
	// A sub-millisecond dependency budget still advertises a one-second retry.
	rl.caps.callTimeout = 500 * time.Microsecond
	adGapCapsUnavailable(t, rl)
	require.Zero(t, script.evalCount())
}

func adGapCapsRedisEnforce(t *testing.T, _ string) {
	t.Helper()
	script := &fakeRateScript{errs: []error{errors.New("window backend down")}}
	rl := capsTestLimiter(script, adGapCapsSource(betaCaps("org-1")), config.OrgCapsEnforce)
	adGapCapsUnavailable(t, rl)
	require.Equal(t, 1, script.evalCount())
}

func adGapCapsUnavailable(t *testing.T, rl *keyRateLimiter) {
	t.Helper()
	before := metricValue(t, orgCapsDeniedTotal, orgCapsKindDependency)
	rec := capsRequest(t, rl, "org-1", `{}`)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Equal(t, "1", rec.Header().Get("Retry-After"))
	require.JSONEq(t, `{"error":{"type":"service_unavailable_error","message":"org caps enforcement temporarily unavailable"}}`, rec.Body.String())
	require.InDelta(t, before+1, metricValue(t, orgCapsDeniedTotal, orgCapsKindDependency), 0)
}

func adGapCapsSource(caps *adminstore.EffectiveOrgCaps) *stubCapsSource {
	return &stubCapsSource{caps: map[string]*adminstore.EffectiveOrgCaps{"org-1": caps}}
}

func adGapCapsBudgetNotification(t *testing.T, _ string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Helper()
		script := &fakeRateScript{}
		src := adGapCapsSource(betaCaps("org-1"))
		src.spend = map[string]int64{"": 5_000_000}
		src.target = map[string]adminstore.OrgAlertTarget{"org-1": {WebhookURL: "https://127.0.0.1"}}
		rl := capsTestLimiter(script, src, config.OrgCapsEnforce)
		var logs strings.Builder
		rl.caps.log = rateLimitTestLogger(&logs)
		adGapCapsBudgetDenied(t, rl)
		synctest.Wait()
		require.Contains(t, logs.String(), "budget_exceeded webhook failed")
		require.Contains(t, logs.String(), "reserved range")
		// Spend remains cached and the same org must not notify twice.
		src.spend[""] = 0
		adGapCapsBudgetDenied(t, rl)
		synctest.Wait()
		require.Equal(t, 1, strings.Count(logs.String(), "budget_exceeded webhook failed"))
		require.Zero(t, script.evalCount(), "budget precedes all window work")
	})
}

func adGapCapsBudgetDenied(t *testing.T, rl *keyRateLimiter) {
	t.Helper()
	rec := capsRequest(t, rl, "org-1", `{}`)
	require.Equal(t, http.StatusPaymentRequired, rec.Code)
	require.JSONEq(t, `{"error":{"type":"budget_exceeded","message":"organization monthly budget limit reached — top up or raise the caps to continue"}}`, rec.Body.String())
}

func adGapCapsShadowWindowDown(t *testing.T, _ string) {
	t.Helper()
	script := &fakeRateScript{errs: []error{errors.New("shadow backend down")}}
	rl := capsTestLimiter(script, adGapCapsSource(betaCaps("org-1")), config.OrgCapsShadow)
	before := metricValue(t, orgCapsWouldDenyTotal, orgCapsKindDependency)
	rec := capsRequest(t, rl, "org-1", `{}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, script.calls, 1)
	require.Equal(t, shadowCapsScript, script.calls[0].script)
	require.InDelta(t, before+1, metricValue(t, orgCapsWouldDenyTotal, orgCapsKindDependency), 0)
}

func adGapCapsOutputOnlyReconcile(t *testing.T, _ string) {
	t.Helper()
	script := &fakeRateScript{results: []any{"", int64(1)}}
	rl := capsTestLimiter(script, adGapCapsSource(splitCaps("org-1", 0, 100, 0)), config.OrgCapsShadow)
	before := metricValue(t, orgCapsWouldDenyTotal, orgCapsKindDependency)
	rec, downstream := runRateLimitedRequest(t, rl, "", map[string]string{"X-Org-Id": "org-1", "X-API-Key-Id": "key-1"})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, downstream.ctx)
	reconcileRateLimitUsage(downstream.ctx, 0, 8)
	require.Len(t, script.calls, 2, "zero input must still credit the output window")
	adGapReconcileCall(t, script.calls, "orgcaps:org-1", 0, 8)
	require.InDelta(t, before, metricValue(t, orgCapsWouldDenyTotal, orgCapsKindDependency), 0)
}

func adGapCapsNoOutputWindow(t *testing.T, _ string) {
	t.Helper()
	script := &fakeRateScript{results: []any{""}}
	rl := capsTestLimiter(script, adGapCapsSource(splitCaps("org-1", 100, 0, 0)), config.OrgCapsShadow)
	rec, downstream := runRateLimitedRequest(t, rl, "", map[string]string{"X-Org-Id": "org-1"})
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, downstream.ctx)
	reconcileRateLimitUsage(downstream.ctx, 0, 8)
	require.Len(t, script.calls, 1, "no input reservation and no OTPM window means no reconciliation")
	require.Equal(t, shadowCapsScript, script.calls[0].script)
}

func adGapReconcileNoChange(t *testing.T, _ string) {
	t.Helper()
	script, _, ctx := adGapReconcileFixture(t)
	reconcileRateLimitUsage(ctx, 3, 0)
	require.Len(t, script.calls, 1)
}

func adGapReconcileNegativeUsage(t *testing.T, _ string) {
	t.Helper()
	script, _, ctx := adGapReconcileFixture(t)
	reconcileRateLimitUsage(ctx, -1, 1)
	require.Len(t, script.calls, 1, "invalid usage may not overwrite the reservation")
}

func adGapReconcileFault(t *testing.T, _ string) {
	t.Helper()
	script, logs, ctx := adGapReconcileFixture(t)
	script.errs = []error{errors.New("reconcile backend down")}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	reconcileRateLimitUsage(cancelCtx, 4, 8)
	require.Len(t, script.calls, 2)
	adGapReconcileCall(t, script.calls, "key:key-1", 4, 8)
	require.Contains(t, logs.String(), "dependency unavailable, failing open")
	require.Contains(t, logs.String(), "reconcile backend down")
}

func adGapReconcileFixture(t *testing.T) (*fakeRateScript, *strings.Builder, context.Context) {
	t.Helper()
	script := &fakeRateScript{results: []any{admitResult(true, 9, 10, 0, 97, 100, 0, 0, "")}}
	logs := &strings.Builder{}
	rl := newKeyRateLimiter(script, &stubRateSource{limits: []adminstore.KeyRateScopeLimits{
		keyLimit(adminstore.RateLimitScopeKey, "key-1", int64ptr(10), int64ptr(100)),
	}}, rateLimitTestLogger(logs))
	rec, downstream := runRateLimitedRequest(t, rl, `{"input":1}`, map[string]string{"X-API-Key-Id": "key-1"})
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, `{"input":1}`, downstream.body)
	require.NotNil(t, downstream.ctx)
	require.Len(t, script.calls, 1)
	require.Len(t, script.calls[0].args, 8)
	require.Equal(t, int64(3), script.calls[0].args[3])
	return script, logs, downstream.ctx
}

func adGapReconcileCall(t *testing.T, calls []fakeRateEval, scope string, prompt, completion int64) {
	t.Helper()
	require.Len(t, calls, 2)
	require.GreaterOrEqual(t, len(calls[0].args), 3)
	require.Equal(t, reconcileScript, calls[1].script)
	require.Equal(t, []string{"gwrl:tpm:" + scope, "gwrl:tpmw:" + scope, "gwrl:itpm:" + scope,
		"gwrl:itpmw:" + scope, "gwrl:otpm:" + scope, "gwrl:otpmw:" + scope}, calls[1].keys)
	require.Equal(t, []any{calls[0].args[2], prompt + completion, prompt, completion, 1}, calls[1].args)
}

func adGapRateTPMDenial(t *testing.T, _ string) {
	t.Helper()
	adGapRateTokenDenial(t, "tpm", "tokens per minute (TPM) limit exceeded")
}

func adGapRateITPMDenial(t *testing.T, _ string) {
	t.Helper()
	adGapRateTokenDenial(t, "itpm", "input tokens per minute (ITPM) limit exceeded")
}

func adGapRateOTPMDenial(t *testing.T, _ string) {
	t.Helper()
	adGapRateTokenDenial(t, "otpm", "output tokens per minute (OTPM) limit exceeded")
}

func adGapRateTokenDenial(t *testing.T, dimension, want string) {
	t.Helper()
	script := &fakeRateScript{results: []any{admitResult(false, 59, 60, 0, -1, 200_000, -1, 2_500, dimension)}}
	rl := capsTestLimiter(script, adGapCapsSource(splitCaps("org-1", 100, 100, 0)), config.OrgCapsEnforce)
	rec, downstream := runRateLimitedRequest(t, rl, `{"input":1}`, map[string]string{"X-Org-Id": "org-1"})
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Nil(t, downstream.ctx)
	require.JSONEq(t, `{"error":{"type":"rate_limit_exceeded","code":"rate_limit_exceeded","message":"Rate limit reached: `+want+`, retry in 3s"}}`, rec.Body.String())
	require.Equal(t, "3", rec.Header().Get("Retry-After"))
	require.Equal(t, "200000", rec.Header().Get("x-ratelimit-limit-tokens"))
	require.Equal(t, "0", rec.Header().Get("x-ratelimit-remaining-tokens"))
	require.Equal(t, "0s", rec.Header().Get("x-ratelimit-reset-tokens"))
}

func adGapRateRetryFloor(t *testing.T, _ string) {
	t.Helper()
	require.Equal(t, int64(1), fairShareRetryAfterSeconds(-30_000, 5), "a stale window cannot produce a nonpositive retry hint")
}

func adGapRatePriorityClamp(t *testing.T, _ string) {
	t.Helper()
	script := &fakeRateScript{results: []any{admitResult(false, -1, 60, 0, -1, 0, 0, 30_000, "rpm")}}
	rl := capsTestLimiter(script, adGapCapsSource(betaCaps("org-1")), config.OrgCapsEnforce)
	// Corrupt dependency data cannot make the delay shorter than the highest-priority hint.
	rl.source = &stubPrioritySource{priorities: map[string]int{"key-1": 10}}
	rec := capsRequest(t, rl, "org-1", "")
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.Equal(t, "6", rec.Header().Get("Retry-After"))
}
