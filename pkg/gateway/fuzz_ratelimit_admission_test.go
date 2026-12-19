package cli

// Admission wire coverage for the key/team/org rate-limit middleware: each
// posture drives the real handler against scripted dependencies (per-scope
// limit rows, the key's fair-share priority, the org caps/spend rows and the
// Redis EVAL reply) and pins the contract of that path — who is reached, the
// status, the Retry-After hint, the rate-limit headers and the metric each
// path counts. Real-Redis window semantics live in ratelimit_int_test.go.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/config"
)

const fuzzAdmissionPostures = 11

const (
	fuzzAdmissionKeyRPM  = 1 // the key row sets an RPM window
	fuzzAdmissionTeamTPM = 2 // the team row sets a TPM window
	fuzzAdmissionDeny    = 4 // the window check denies the request
	fuzzAdmissionNoCaps  = 16
	fuzzAdmissionRPMDim  = 8 // the binding dimension is rpm, not tpm
)

// fuzzAdmissionArgs is the request one posture replays.
type fuzzAdmissionArgs struct {
	keyID, teamID, orgID string
	body                 []byte
	flags                byte
	retryMs              int32
	priority             int8
}

// fuzzAdmissionSource scripts every dependency the middleware consults; each
// one fails independently.
type fuzzAdmissionSource struct {
	limits      []adminstore.KeyRateScopeLimits
	limitsErr   error
	priority    int
	priorityErr error
	caps        *adminstore.EffectiveOrgCaps
	capsErr     error
	spend       int64
	spendErr    error
}

func (s *fuzzAdmissionSource) EffectiveKeyRateLimits(context.Context, string, string, string) ([]adminstore.KeyRateScopeLimits, error) {
	return s.limits, s.limitsErr
}

func (s *fuzzAdmissionSource) APIKeyPriority(context.Context, string) (int, error) {
	return s.priority, s.priorityErr
}

func (s *fuzzAdmissionSource) EffectiveOrgCaps(context.Context, string) (*adminstore.EffectiveOrgCaps, error) {
	return s.caps, s.capsErr
}

func (s *fuzzAdmissionSource) OrgMonthSpendCents(context.Context, string) (int64, error) {
	return s.spend, s.spendErr
}

func (s *fuzzAdmissionSource) OrgAlertTarget(context.Context, string) (adminstore.OrgAlertTarget, error) {
	return adminstore.OrgAlertTarget{}, nil
}

// fuzzAdmissionProbe is the downstream handler: it records whether the
// request arrived, the body it saw and the reconcile handle it carries.
type fuzzAdmissionProbe struct {
	reached bool
	body    []byte
	res     *tokenReservation
}

func (p *fuzzAdmissionProbe) handler(w http.ResponseWriter, r *http.Request) {
	p.reached = true
	p.body, _ = io.ReadAll(r.Body)
	p.res, _ = r.Context().Value(tokenReconcileCtxKey{}).(*tokenReservation)
	w.WriteHeader(http.StatusOK)
}

// fuzzFailingReader models an interrupted request body.
type fuzzFailingReader struct{}

func (fuzzFailingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

// fuzzAdmissionPostureFns lists one posture per selector value.
var fuzzAdmissionPostureFns = [fuzzAdmissionPostures]func(t *testing.T, src *fuzzAdmissionSource, script *fakeRateScript, in fuzzAdmissionArgs){
	fuzzAdmissionKeyLimits,
	fuzzAdmissionBudget,
	fuzzAdmissionSourceDown,
	fuzzAdmissionRedisDown,
	fuzzAdmissionKeyCaps,
	fuzzAdmissionLimitsDown,
	fuzzAdmissionBrokenBody,
	fuzzAdmissionBadReply,
	fuzzAdmissionShadow,
	fuzzAdmissionPriority,
	fuzzAdmissionDirect,
}

// fuzzSeedRateLimitAdmissionWire replays the admission postures with fuzzed
// identities, body, limit rows, window reply and priority.
func fuzzSeedRateLimitAdmissionWire(f *fuzzSeedRegistrar) {
	for sel := byte(0); sel < fuzzAdmissionPostures; sel++ {
		f.Add(sel, "key-1", "team-1", "org-1", []byte(`{"model":"m"}`), byte(15), int32(30_000), int8(5))
	}
	f.Add(byte(0), "", "", "", []byte(`{}`), byte(3), int32(30_000), int8(5))
	f.Add(byte(0), "key-1", "", "org-1", []byte(`{}`), byte(1), int32(-5), int8(12))
	f.Add(byte(9), "", "team-1", "org-1", []byte(`{}`), byte(0), int32(2_500), int8(9))
	for _, outage := range []struct {
		key, team, org string
		flags          byte
	}{
		{"key", "", "", 0},
		{"key", "", "", fuzzAdmissionTeamTPM},
		{"", "team", "", fuzzAdmissionKeyRPM},
		{"key", "", "", fuzzAdmissionKeyRPM | fuzzAdmissionNoCaps},
		{"", "team", "", fuzzAdmissionTeamTPM | fuzzAdmissionNoCaps},
		{"key", "", "", fuzzAdmissionKeyRPM},
		{"", "team", "", fuzzAdmissionTeamTPM | fuzzAdmissionDeny},
		{"", "", "org", 0},
		{"", "", "org", fuzzAdmissionDeny},
	} {
		f.Add(byte(3), outage.key, outage.team, outage.org, []byte(`{}`), outage.flags, int32(0), int8(0))
	}
	f.Fuzz(func(t *testing.T, sel byte, keyID, teamID, orgID string, body []byte, flags byte, retryMs int32, priority int8) {
		t.Helper()
		src := &fuzzAdmissionSource{priority: int(priority), caps: betaCaps(orgID)}
		script := &fakeRateScript{}
		in := fuzzAdmissionArgs{keyID: keyID, teamID: teamID, orgID: orgID, body: body, flags: flags, retryMs: retryMs, priority: priority}
		fuzzAdmissionPostureFns[sel%fuzzAdmissionPostures](t, src, script, in)
	})
}

func fuzzAdmissionRows(in fuzzAdmissionArgs) []adminstore.KeyRateScopeLimits {
	var rows []adminstore.KeyRateScopeLimits
	if in.flags&fuzzAdmissionKeyRPM != 0 {
		rows = append(rows, keyLimit(adminstore.RateLimitScopeKey, in.keyID, int64ptr(7), nil))
	}
	if in.flags&fuzzAdmissionTeamTPM != 0 {
		rows = append(rows, keyLimit(adminstore.RateLimitScopeTeam, in.teamID, nil, int64ptr(900)))
	}
	return rows
}

// fuzzAdmissionLimiter wires the limiter (and, for a non-empty mode, the org
// caps layer) over the scripted dependencies.
func fuzzAdmissionLimiter(script *fakeRateScript, src *fuzzAdmissionSource, mode string) *keyRateLimiter {
	rl := newKeyRateLimiter(script, src, rateLimitTestLogger(&strings.Builder{}))
	if mode != "" {
		rl.caps = newOrgCapsEnforcer(script, src, mode, rateLimitTestLogger(&strings.Builder{}))
	}
	return rl
}

func fuzzAdmissionServe(t *testing.T, rl *keyRateLimiter, body io.Reader, in fuzzAdmissionArgs) (*httptest.ResponseRecorder, *fuzzAdmissionProbe) {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/chat/completions", body)
	req.Header.Set("X-API-Key-Id", in.keyID)
	req.Header.Set("X-Team-Id", in.teamID)
	req.Header.Set("X-Org-Id", in.orgID)
	probe := &fuzzAdmissionProbe{}
	rec := httptest.NewRecorder()
	rl.middleware(http.HandlerFunc(probe.handler)).ServeHTTP(rec, req)
	return rec, probe
}

// fuzzAdmissionPass pins a request the limiter lets through untouched: the
// handler sees the original body, no window was consulted and no reconcile
// handle was attached.
func fuzzAdmissionPass(t *testing.T, rec *httptest.ResponseRecorder, probe *fuzzAdmissionProbe, in fuzzAdmissionArgs, script *fakeRateScript) {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, probe.reached)
	assert.Equal(t, in.body, probe.body)
	assert.Empty(t, script.calls)
	assert.Nil(t, probe.res)
}

func fuzzAdmissionCount(t *testing.T, counter *prometheus.CounterVec, kind string) float64 {
	t.Helper()
	return testutil.ToFloat64(counter.WithLabelValues(kind))
}

func fuzzAdmissionDenied(t *testing.T, rec *httptest.ResponseRecorder, kind string) {
	t.Helper()
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	hint, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, hint, 1, "a retry hint is never below one second")
	assert.Contains(t, rec.Body.String(), "rate_limit_exceeded")
	if kind == "rpm" {
		assert.Contains(t, rec.Body.String(), "requests per minute (RPM)")
	}
}

// fuzzAdmissionDimension names the window the scripted reply reports.
func fuzzAdmissionDimension(flags byte) string {
	if flags&fuzzAdmissionRPMDim != 0 {
		return "rpm"
	}
	return "tpm"
}

// fuzzAdmissionKeyLimits: the key and team rows ride one EVAL in key→team
// order behind their scope ids; a denial answers 429 with the hint scaled by
// the key's priority and names its own dimension; only a token window
// attaches the reconcile handle, charged with the body's token estimate.
func fuzzAdmissionKeyLimits(t *testing.T, src *fuzzAdmissionSource, script *fakeRateScript, in fuzzAdmissionArgs) {
	t.Helper()
	src.limits = fuzzAdmissionRows(in)
	rl := fuzzAdmissionLimiter(script, src, "")
	keyOn := in.flags&fuzzAdmissionKeyRPM != 0 && in.keyID != ""
	teamOn := in.flags&fuzzAdmissionTeamTPM != 0 && in.teamID != ""
	dimension := fuzzAdmissionDimension(in.flags)
	if keyOn || teamOn {
		script.results = []interface{}{admitResult(in.flags&fuzzAdmissionDeny == 0, 6, 7, 0, -1, 0, 0, int64(in.retryMs), dimension)}
	}
	denied := testutil.ToFloat64(keyRateLimitDeniedTotal.WithLabelValues(dimension))
	rec, probe := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), in)
	if !keyOn && !teamOn {
		fuzzAdmissionPass(t, rec, probe, in, script)
		return
	}
	fuzzAdmissionWindowOrder(t, script, in, keyOn, teamOn)
	if in.flags&fuzzAdmissionDeny != 0 {
		fuzzAdmissionWindowDenied(t, rec, probe, dimension, denied)
		return
	}
	fuzzAdmissionWindowAdmitted(t, rec, probe, in, teamOn)
}

// fuzzAdmissionWindowOrder pins the one EVAL: every armed scope rides it in
// key→team order behind its scope id, seven window keys per scope.
func fuzzAdmissionWindowOrder(t *testing.T, script *fakeRateScript, in fuzzAdmissionArgs, keyOn, teamOn bool) {
	t.Helper()
	require.Len(t, script.calls, 1, "every scope rides one atomic window check")
	scopes := 1
	if keyOn && teamOn {
		scopes = 2
	}
	assert.Len(t, script.calls[0].keys, 7*scopes, "seven window keys per scope, key before team")
	first := "gwrl:rpm:" + adminstore.RateLimitScopeTeam + ":" + in.teamID
	if keyOn {
		first = "gwrl:rpm:" + adminstore.RateLimitScopeKey + ":" + in.keyID
	}
	assert.Equal(t, first, script.calls[0].keys[0])
}

// fuzzAdmissionWindowDenied pins a denial: the handler is never reached and
// the dimension's counter is charged exactly once.
func fuzzAdmissionWindowDenied(t *testing.T, rec *httptest.ResponseRecorder, probe *fuzzAdmissionProbe, dimension string, denied float64) {
	t.Helper()
	fuzzAdmissionDenied(t, rec, dimension)
	assert.False(t, probe.reached, "a denied request never reaches the handler")
	assert.InDelta(t, denied+1, testutil.ToFloat64(keyRateLimitDeniedTotal.WithLabelValues(dimension)), 0.0001)
}

// fuzzAdmissionWindowAdmitted pins an admission: the buffered body is re-armed
// unchanged behind the window's headers; only a token window attaches the
// reconcile handle, charged with the body's token estimate.
func fuzzAdmissionWindowAdmitted(t *testing.T, rec *httptest.ResponseRecorder, probe *fuzzAdmissionProbe, in fuzzAdmissionArgs, teamOn bool) {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, probe.reached)
	assert.Equal(t, in.body, probe.body, "the buffered body is re-armed unchanged")
	assert.Equal(t, "7", rec.Header().Get("x-ratelimit-limit-requests"))
	assert.Equal(t, "6", rec.Header().Get("x-ratelimit-remaining-requests"))
	if !teamOn {
		assert.Nil(t, probe.res, "a request-only window reserves nothing to reconcile")
		return
	}
	require.NotNil(t, probe.res, "a token window attaches the reconcile handle")
	assert.Equal(t, estimateRequestTokens(len(in.body)), probe.res.estimate)
	assert.Equal(t, estimateRequestTokens(len(in.body)) > 0, probe.res.active)
}

// fuzzAdmissionBudget: the hard monthly budget is answered before any window
// work — enforce denies 402 without consulting Redis, shadow passes and
// counts the would-deny.
func fuzzAdmissionBudget(t *testing.T, src *fuzzAdmissionSource, script *fakeRateScript, in fuzzAdmissionArgs) {
	t.Helper()
	mode := config.OrgCapsEnforce
	if in.flags&fuzzAdmissionDeny != 0 {
		mode = config.OrgCapsShadow
	}
	src.spend = src.caps.MonthlyBudgetCents + int64(len(in.body))
	rl := fuzzAdmissionLimiter(script, src, mode)
	denied := fuzzAdmissionCount(t, orgCapsDeniedTotal, orgCapsKindBudget)
	would := fuzzAdmissionCount(t, orgCapsWouldDenyTotal, orgCapsKindBudget)
	rec, probe := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), in)
	if in.orgID == "" {
		fuzzAdmissionPass(t, rec, probe, in, script)
		return
	}
	assert.Empty(t, script.calls, "the budget answer precedes every Redis window")
	if mode == config.OrgCapsEnforce {
		require.Equal(t, http.StatusPaymentRequired, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "budget_exceeded")
		assert.False(t, probe.reached)
		assert.InDelta(t, denied+1, fuzzAdmissionCount(t, orgCapsDeniedTotal, orgCapsKindBudget), 0.0001)
		return
	}
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, probe.reached, "shadow never denies")
	assert.InDelta(t, would+1, fuzzAdmissionCount(t, orgCapsWouldDenyTotal, orgCapsKindBudget), 0.0001)
}

// fuzzAdmissionSourceDown: an unreachable caps or spend source fails CLOSED
// in enforce mode (503, never reached, no window work) and passes in shadow;
// the second request inside the warn window is throttled.
func fuzzAdmissionSourceDown(t *testing.T, src *fuzzAdmissionSource, script *fakeRateScript, in fuzzAdmissionArgs) {
	t.Helper()
	down := errors.New("store unreachable")
	if in.flags&fuzzAdmissionDeny != 0 {
		src.spendErr = down
	} else {
		src.capsErr = down
	}
	mode := config.OrgCapsEnforce
	if in.flags&fuzzAdmissionKeyRPM != 0 {
		mode = config.OrgCapsShadow
	}
	rl := fuzzAdmissionLimiter(script, src, mode)
	denied := fuzzAdmissionCount(t, orgCapsDeniedTotal, orgCapsKindDependency)
	would := fuzzAdmissionCount(t, orgCapsWouldDenyTotal, orgCapsKindDependency)
	rec, probe := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), in)
	rec2, _ := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), in)
	if in.orgID == "" {
		fuzzAdmissionPass(t, rec, probe, in, script)
		require.Equal(t, http.StatusOK, rec2.Code)
		return
	}
	assert.Empty(t, script.calls, "a dependency outage never reaches a window")
	if mode == config.OrgCapsEnforce {
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		assert.False(t, probe.reached)
		assert.Equal(t, http.StatusServiceUnavailable, rec2.Code)
		assert.NotEmpty(t, rec.Header().Get("Retry-After"))
		assert.False(t, probe.reached)
		assert.InDelta(t, denied+2, fuzzAdmissionCount(t, orgCapsDeniedTotal, orgCapsKindDependency), 0.0001)
		return
	}
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, probe.reached, "shadow never denies")
	assert.Equal(t, in.body, probe.body)
	assert.InDelta(t, would+2, fuzzAdmissionCount(t, orgCapsWouldDenyTotal, orgCapsKindDependency), 0.0001)
}

func (in fuzzAdmissionArgs) hasWindow() bool {
	return in.orgID != "" ||
		(in.keyID != "" && in.flags&fuzzAdmissionKeyRPM != 0) ||
		(in.teamID != "" && in.flags&fuzzAdmissionTeamTPM != 0)
}

// An enforcing limiter still fails closed for key and team windows without an org ID.
func fuzzAdmissionRedisDown(t *testing.T, src *fuzzAdmissionSource, script *fakeRateScript, in fuzzAdmissionArgs) {
	t.Helper()
	src.limits = fuzzAdmissionRows(in)
	mode := config.OrgCapsEnforce
	if in.orgID == "" && in.flags&fuzzAdmissionNoCaps != 0 {
		mode = ""
	} else if in.flags&fuzzAdmissionDeny != 0 {
		mode = config.OrgCapsShadow
	}
	rl := fuzzAdmissionLimiter(script, src, mode)
	script.errs = []error{errors.New("redis down")}
	fallback := testutil.ToFloat64(keyRateLimitFallbackTotal)
	denied := fuzzAdmissionCount(t, orgCapsDeniedTotal, orgCapsKindDependency)
	would := fuzzAdmissionCount(t, orgCapsWouldDenyTotal, orgCapsKindDependency)
	rec, probe := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), in)
	if !in.hasWindow() {
		fuzzAdmissionPass(t, rec, probe, in, script)
		assert.InDelta(t, fallback, testutil.ToFloat64(keyRateLimitFallbackTotal), 0)
		return
	}
	require.Len(t, script.calls, 1, "one atomic window check per request")
	if mode == config.OrgCapsEnforce {
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
		assert.False(t, probe.reached)
		assert.InDelta(t, denied+1, fuzzAdmissionCount(t, orgCapsDeniedTotal, orgCapsKindDependency), 0.0001)
		return
	}
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, probe.reached)
	assert.Equal(t, in.body, probe.body)
	if mode == config.OrgCapsShadow {
		assert.InDelta(t, would+1, fuzzAdmissionCount(t, orgCapsWouldDenyTotal, orgCapsKindDependency), 0.0001)
		return
	}
	assert.InDelta(t, fallback+1, testutil.ToFloat64(keyRateLimitFallbackTotal), 0.0001)
}

// fuzzAdmissionKeyCaps: the org caps ride the same atomic check as a scope of
// their own, the per-key TPM cap as a second one after them, and the OTPM
// window keeps the reconcile handle active even for an empty body.
func fuzzAdmissionKeyCaps(t *testing.T, src *fuzzAdmissionSource, script *fakeRateScript, in fuzzAdmissionArgs) {
	t.Helper()
	src.caps = splitCaps(in.orgID, 0, 500, 50)
	rl := fuzzAdmissionLimiter(script, src, config.OrgCapsEnforce)
	script.results = []interface{}{admitResult(true, 59, 60, 0, -1, 0, 0, 0, "")}
	rec, probe := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), in)
	if in.orgID == "" {
		fuzzAdmissionPass(t, rec, probe, in, script)
		return
	}
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, probe.reached)
	require.Len(t, script.calls, 1)
	keys := script.calls[0].keys
	if in.keyID != "" {
		assert.Len(t, keys, 14, "the org caps scope, then the per-key cap scope")
		assert.Contains(t, keys, "gwrl:tpm:orgcapskey:"+in.keyID)
	} else {
		assert.Len(t, keys, 7, "the org caps scope alone")
		assert.NotContains(t, keys, "orgcapskey")
	}
	assert.Contains(t, keys, "gwrl:otpm:orgcaps:"+in.orgID)
	require.NotNil(t, probe.res, "the OTPM window keeps the reservation awaiting its output credit")
	assert.True(t, probe.res.active, "an empty estimate still reconciles the OTPM member")
}

// fuzzAdmissionLimitsDown: an unreachable limit source never becomes a data
// plane outage — two identities inside the warn window each fail open, the
// second without another WARN.
func fuzzAdmissionLimitsDown(t *testing.T, src *fuzzAdmissionSource, script *fakeRateScript, in fuzzAdmissionArgs) {
	t.Helper()
	src.limitsErr = errors.New("limits store down")
	rl := fuzzAdmissionLimiter(script, src, "")
	if in.keyID == "" && in.teamID == "" && in.orgID == "" {
		in.keyID = "key-fallback"
	}
	fallback := testutil.ToFloat64(keyRateLimitFallbackTotal)
	logs := &strings.Builder{}
	rl.log = rateLimitTestLogger(logs)
	rec, probe := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), in)
	other := in
	other.keyID += "-other"
	rec2, _ := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), other)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	assert.True(t, probe.reached)
	assert.Empty(t, script.calls, "no resolved limit means no window")
	assert.InDelta(t, fallback+2, testutil.ToFloat64(keyRateLimitFallbackTotal), 0.0001)
	assert.Equal(t, 1, strings.Count(logs.String(), "dependency unavailable"),
		"the throttled WARN is logged once per window")
}

// fuzzAdmissionBrokenBody: a token window buffers the body first; an
// interrupted body is the client's 400 and never reaches the window.
func fuzzAdmissionBrokenBody(t *testing.T, src *fuzzAdmissionSource, script *fakeRateScript, in fuzzAdmissionArgs) {
	t.Helper()
	src.limits = []adminstore.KeyRateScopeLimits{keyLimit(adminstore.RateLimitScopeOrg, in.orgID, nil, int64ptr(900))}
	rl := fuzzAdmissionLimiter(script, src, "")
	rec, probe := fuzzAdmissionServe(t, rl, fuzzFailingReader{}, in)
	if in.orgID == "" {
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Empty(t, script.calls, "without a token window the body is never buffered")
		return
	}
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.False(t, probe.reached)
	assert.Empty(t, script.calls, "the body is read before any window is consulted")
}

// fuzzAdmissionBadReply: a window reply of an unexpected shape is a
// dependency failure, not an admission — without the caps layer it fails
// open and counts the fallback.
func fuzzAdmissionBadReply(t *testing.T, src *fuzzAdmissionSource, script *fakeRateScript, in fuzzAdmissionArgs) {
	t.Helper()
	src.limits = []adminstore.KeyRateScopeLimits{keyLimit(adminstore.RateLimitScopeKey, in.keyID, int64ptr(7), nil)}
	rl := fuzzAdmissionLimiter(script, src, "")
	script.results = []interface{}{"not a window reply"}
	fallback := testutil.ToFloat64(keyRateLimitFallbackTotal)
	rec, probe := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), in)
	if in.keyID == "" {
		fuzzAdmissionPass(t, rec, probe, in, script)
		return
	}
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, probe.reached)
	assert.InDelta(t, fallback+1, testutil.ToFloat64(keyRateLimitFallbackTotal), 0.0001)
	assert.Empty(t, rec.Header().Get("Retry-After"))
}

// fuzzAdmissionShadow: the shadow caps script only measures — every dimension
// it names is a would-deny, an empty reply names none, and the request passes
// either way with the caps scope on its reconcile handle.
func fuzzAdmissionShadow(t *testing.T, src *fuzzAdmissionSource, script *fakeRateScript, in fuzzAdmissionArgs) {
	t.Helper()
	kind := ""
	if in.flags&fuzzAdmissionDeny != 0 {
		kind = orgCapsKindITPM
	}
	rl := fuzzAdmissionLimiter(script, src, config.OrgCapsShadow)
	script.results = []interface{}{kind}
	would := fuzzAdmissionCount(t, orgCapsWouldDenyTotal, orgCapsKindITPM)
	rec, probe := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), in)
	if in.orgID == "" {
		fuzzAdmissionPass(t, rec, probe, in, script)
		return
	}
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, probe.reached, "shadow never denies")
	require.Len(t, script.calls, 1, "the caps windows are measured by their own script")
	assert.Equal(t, shadowCapsScript, script.calls[0].script)
	assert.NotContains(t, rec.Body.String(), "rate_limit_exceeded")
	require.NotNil(t, probe.res, "the measured caps scope stays on the reconcile handle")
	require.Len(t, probe.res.scopes, 1)
	assert.Equal(t, "orgcaps", probe.res.scopes[0].scope)
	if kind != "" {
		assert.InDelta(t, would+1, fuzzAdmissionCount(t, orgCapsWouldDenyTotal, orgCapsKindITPM), 0.0001)
	}
}

// fuzzAdmissionPriority: the Retry-After hint follows the key's priority, a
// cached priority survives a later source outage, and a request without a
// key identity always retries at the default cadence.
func fuzzAdmissionPriority(t *testing.T, src *fuzzAdmissionSource, script *fakeRateScript, in fuzzAdmissionArgs) {
	t.Helper()
	src.limits = []adminstore.KeyRateScopeLimits{
		keyLimit(adminstore.RateLimitScopeKey, in.keyID, int64ptr(5), nil),
		keyLimit(adminstore.RateLimitScopeOrg, in.orgID, int64ptr(5), nil),
	}
	rl := fuzzAdmissionLimiter(script, src, "")
	deny := admitResult(false, -1, 5, 0, -1, 0, 0, int64(in.retryMs), "rpm")
	script.results = []interface{}{deny, deny, deny}
	rec, probe := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), in)
	if in.keyID == "" && in.orgID == "" {
		fuzzAdmissionPass(t, rec, probe, in, script)
		return
	}
	hint := rec.Header().Get("Retry-After")
	resolved := int(in.priority)
	if in.keyID == "" {
		resolved = adminstore.DefaultAPIKeyPriority
	}
	scaled := fairShareRetryAfterSeconds(int64(in.retryMs), resolved)
	if in.retryMs == 30_000 && resolved == adminstore.DefaultAPIKeyPriority {
		// Default priority: the unscaled 30s window, byte-for-byte.
		scaled = 30
	}
	assert.Equal(t, strconv.FormatInt(scaled, 10), hint)
	src.priorityErr = errors.New("priority store down")
	cached, _ := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), in)
	assert.Equal(t, hint, cached.Header().Get("Retry-After"), "a cached priority survives a source outage")
	if in.keyID == "" {
		return
	}
	anonymous := in
	anonymous.keyID = ""
	rec2, _ := fuzzAdmissionServe(t, rl, bytes.NewReader(in.body), anonymous)
	if in.orgID != "" {
		assert.Equal(t, strconv.FormatInt(fairShareRetryAfterSeconds(int64(in.retryMs), adminstore.DefaultAPIKeyPriority), 10),
			rec2.Header().Get("Retry-After"), "an unidentified key retries at the default cadence")
	}
}

// fuzzAdmissionDirect: the two seams the middleware hides — the fail-open
// admit entry (no scope consults nothing, a reply is returned verbatim, a
// dependency error admits unaccounted) and the reconcile script's KEYS order
// for one scope.
func fuzzAdmissionDirect(t *testing.T, src *fuzzAdmissionSource, script *fakeRateScript, in fuzzAdmissionArgs) {
	t.Helper()
	ref := rateLimitScopeRef{scope: adminstore.RateLimitScopeKey, id: in.keyID}
	assert.Equal(t, []string{
		"gwrl:tpm:key:" + in.keyID, "gwrl:tpmw:key:" + in.keyID,
		"gwrl:itpm:key:" + in.keyID, "gwrl:itpmw:key:" + in.keyID,
		"gwrl:otpm:key:" + in.keyID, "gwrl:otpmw:key:" + in.keyID,
	}, ref.tokenWindows())

	rl := fuzzAdmissionLimiter(script, src, "")
	dec := rl.admit(context.Background(), nil, 3)
	assert.True(t, dec.allowed)
	assert.Empty(t, script.calls, "no scope consults no window")

	script.results = []interface{}{admitResult(true, 4, 5, 1000, -1, 0, 0, 0, "")}
	dec = rl.admit(context.Background(), []rateLimitScopeRef{ref}, 3)
	assert.True(t, dec.allowed)
	assert.Equal(t, int64(4), dec.rpmRem)
	assert.Equal(t, time.Second, dec.rpmReset)
	assert.NotEmpty(t, dec.member)

	script.errs = []error{errors.New("redis down")}
	dec = rl.admit(context.Background(), []rateLimitScopeRef{ref}, 3)
	assert.True(t, dec.allowed, "admit fails open")
	assert.Equal(t, int64(-1), dec.rpmRem)
	assert.Empty(t, dec.member)
}
