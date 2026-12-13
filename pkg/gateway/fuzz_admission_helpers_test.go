package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/reireirei/yabanin/pkg/guardhooks"
	"github.com/reireirei/yabanin/pkg/labels"
)

// fuzzSeedAdmissionHelpers pins hermetic admission helpers: the session-budget
// wire contract, label reconciliation, the readiness knob and the guard-pack
// watcher identity.
func fuzzSeedAdmissionHelpers(f *fuzzSeedRegistrar) {
	for sel := byte(0); sel <= 3; sel++ {
		f.Add(sel)
	}
	f.Fuzz(func(t *testing.T, sel byte) {
		t.Helper()
		switch sel % 4 {
		case 0:
			fuzzAdmissionHelpersSessionBudget(t)
		case 1:
			fuzzAdmissionHelpersLabels(t)
		case 2:
			fuzzAdmissionHelpersReadinessKnob(t)
		case 3:
			fuzzAdmissionHelpersGuardPackWatcher(t)
		}
	})
}

// fuzzAdmissionHelpersSessionBudget pins the session-key budget contract:
// the refusal is a non-retryable 429, the Redis keys are stable, an
// unauthenticated context carries no session identity, and budget warnings
// accumulate without duplicates.
func fuzzAdmissionHelpersSessionBudget(t *testing.T) {
	t.Helper()
	fuzzAdmissionSessionIdentity(t)
	fuzzAdmissionBudgetRefusal(t)
}

// fuzzAdmissionSessionIdentity pins the session identity surface: session
// storage is reported only when wired, a context without a principal carries
// no key or session identity, and the Redis key namespaces are stable.
func fuzzAdmissionSessionIdentity(t *testing.T) {
	t.Helper()
	unwired := &gateway{}
	if unwired.sessionRedisClient() != nil {
		t.Fatal("a gateway without session storage must report no session client")
	}
	client := &redis.Client{}
	if got := (&gateway{rdb: client}).sessionRedisClient(); got != client {
		t.Fatalf("sessionRedisClient() = %p, want the wired Redis client", got)
	}
	if eventKeyID(context.Background()) != "" || eventSessionID(context.Background()) != "" {
		t.Fatal("a context without a principal must carry no key or session identity")
	}
	if got := sessionTokenKey("s1"); got != "yb:skey:s1:tok" {
		t.Fatalf("sessionTokenKey = %q, want yb:skey:s1:tok", got)
	}
	if got := sessionCostKey("s1"); got != "yb:skey:s1:ucost" {
		t.Fatalf("sessionCostKey = %q, want yb:skey:s1:ucost", got)
	}
}

// fuzzAdmissionBudgetRefusal pins the budget warning header (each warning
// once, in first-seen order) and the budget refusal itself: a non-retryable
// 429 carrying the session_budget_exceeded error.
func fuzzAdmissionBudgetRefusal(t *testing.T) {
	t.Helper()
	var absent http.ResponseWriter
	noteBudgetWarning(absent, "unpriced_requests")
	w := httptest.NewRecorder()
	noteBudgetWarning(w, "unpriced_requests")
	noteBudgetWarning(w, "unpriced_requests")
	noteBudgetWarning(w, "priced_late")
	if got := w.Header().Get("X-Yabanin-Budget-Warning"); got != "unpriced_requests; priced_late" {
		t.Fatalf("X-Yabanin-Budget-Warning = %q, want each warning once", got)
	}

	w = httptest.NewRecorder()
	writeSessionBudgetExceeded(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/v1/chat/completions", nil))
	if w.Code != http.StatusTooManyRequests || w.Header().Get("x-should-retry") != "false" {
		t.Fatalf("budget refusal = %d retry=%q, want 429 with x-should-retry false", w.Code, w.Header().Get("x-should-retry"))
	}
	if body := w.Body.String(); !strings.Contains(body, "session_budget_exceeded") || !strings.Contains(body, "session key budget exceeded") {
		t.Fatalf("budget refusal body = %q, want the session_budget_exceeded error", body)
	}
}

// fuzzAdmissionHelpersLabels pins label reconciliation: principal headers
// are stripped before upstream, an injected policy resolver wins, repository
// names are a restricted character class, and dropped-label reports are
// ordered, de-duplicated and bounded.
func fuzzAdmissionHelpersLabels(t *testing.T) {
	t.Helper()
	h := http.Header{"X-Yabanin-Labels": {"env=prod"}, "X-Yabanin-Label-Env": {"prod"}, "X-Other": {"kept"}}
	stripLabelHeaders(h)
	if h.Get("X-Yabanin-Labels") != "" || h.Get("X-Yabanin-Label-Env") != "" || h.Get("X-Other") != "kept" {
		t.Fatalf("label headers survived stripping: %v", h)
	}

	injected := &labels.Compiled{}
	gw := &gateway{labelPolicy: func(context.Context, string) *labels.Compiled { return injected }}
	if gw.labelPolicyFor(context.Background(), "org1") != injected {
		t.Fatal("an injected label policy resolver must own the compiled policy")
	}

	for value, want := range map[string]bool{
		"":                       false,
		"org/repo@x:y-z_1.a":     true,
		"org repo":               false,
		strings.Repeat("a", 201): false,
	} {
		if got := repoLabelOK(value); got != want {
			t.Fatalf("repoLabelOK(%q) = %v, want %v", value, got, want)
		}
	}
	if got := droppedKeys([]labels.Dropped{{Key: "a", Reason: "x"}, {Reason: "y"}, {Key: "a", Reason: "x"}, {Key: "b"}}); got != "a,b" {
		t.Fatalf("droppedKeys = %q, want a,b", got)
	}

	long := strings.Repeat("k", 508)
	for _, tc := range []struct {
		dropped []labels.Dropped
		want    string
	}{
		{nil, ""},
		{[]labels.Dropped{{Key: "a", Reason: "x"}, {Key: "b", Reason: "y"}, {Key: "c", Reason: "z"}}, "a:x,b:y,c:z"},
		{[]labels.Dropped{{Key: strings.Repeat("k", 513), Reason: "r"}}, "…"},
		{[]labels.Dropped{{Key: long, Reason: "x"}, {Key: "ab", Reason: "y"}}, long + ":x,…"},
	} {
		if got := formatDropped(tc.dropped); got != tc.want {
			t.Fatalf("formatDropped(%d items) = %q, want %q", len(tc.dropped), got, tc.want)
		}
	}
}

// fuzzAdmissionHelpersReadinessKnob pins YABANIN_READINESS_DRAIN_DELAY: an
// unset knob takes the default and an invalid or out-of-range value is a
// startup error naming the knob.
func fuzzAdmissionHelpersReadinessKnob(t *testing.T) {
	t.Helper()
	for _, tc := range []struct{ raw, wantErr string }{
		{"", ""},
		{" 5s ", ""},
		{"soon", `invalid YABANIN_READINESS_DRAIN_DELAY "soon"`},
		{"-1s", "YABANIN_READINESS_DRAIN_DELAY must be between 0s and"},
	} {
		fuzzAdmissionAssertReadinessKnob(t, tc.raw, tc.wantErr)
	}
	t.Setenv("YABANIN_READINESS_DRAIN_DELAY", "5s")
	if delay, err := ReadinessDrainDelay(); err != nil || delay != 5*time.Second {
		t.Fatalf("ReadinessDrainDelay(5s) = (%s, %v), want (5s, nil)", delay, err)
	}
}

// fuzzAdmissionAssertReadinessKnob checks one knob row under its own
// environment: an accepted value parses without error, and a refused one
// reports zero delay beside an error naming the knob.
func fuzzAdmissionAssertReadinessKnob(t *testing.T, raw, wantErr string) {
	t.Helper()
	t.Setenv("YABANIN_READINESS_DRAIN_DELAY", raw)
	delay, err := ReadinessDrainDelay()
	switch {
	case wantErr == "" && err != nil:
		t.Fatalf("ReadinessDrainDelay(%q): %v", raw, err)
	case wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)):
		t.Fatalf("ReadinessDrainDelay(%q) = (%s, %v), want an error naming the knob", raw, delay, err)
	}
	if wantErr != "" && delay != 0 {
		t.Fatalf("ReadinessDrainDelay(%q) delay = %s, want 0 beside the error", raw, delay)
	}
}

// fuzzAdmissionHelpersGuardPackWatcher pins the watcher identity: a nil
// watcher has no hook, a constructed watcher starts on its initial hook
// with no applied version, and the probe interval keeps its jitter bound.
func fuzzAdmissionHelpersGuardPackWatcher(t *testing.T) {
	t.Helper()
	var absent *guardPackWatcher
	if absent.currentHook() != nil {
		t.Fatal("a nil watcher must expose no hook")
	}
	if (&guardPackWatcher{}).appliedVersion() != "" {
		t.Fatal("a watcher before its first durable probe must report no applied version")
	}
	bare := newGuardPackWatcher(nil, nil, guardhooks.ModeLog, "", nil, nil)
	if bare.currentHook() == nil || bare.appliedVersion() != "" || bare.interval != guardPackWatchInterval {
		t.Fatal("a watcher built without an initial hook must start on a fresh hook of its mode")
	}
	initial := guardhooks.New(guardhooks.ModeLog)
	adopted := newGuardPackWatcher(nil, nil, guardhooks.ModeLog, "", initial, nil)
	if adopted.currentHook() != initial {
		t.Fatal("the startup hook must be enforced until the first durable probe")
	}
	jittered := &guardPackWatcher{interval: time.Minute}
	for range 8 {
		if d := jittered.nextDelay(); d < 48*time.Second || d > 72*time.Second {
			t.Fatalf("nextDelay = %s, want one minute within the ±20%% jitter bound", d)
		}
	}
}
