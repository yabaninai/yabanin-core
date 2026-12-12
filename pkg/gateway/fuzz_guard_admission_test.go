package cli

import (
	"strings"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/reireirei/yabanin/pkg/budget"
	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/guardhooks"
)

// fuzzSeedGuardAdmission pins hermetic guard and history-admission helpers: the
// failure posture, detector-failure classification, reason-list bounds and
// the startup validation of the history probe.
func fuzzSeedGuardAdmission(f *fuzzSeedRegistrar) {
	for sel := byte(0); sel <= 2; sel++ {
		f.Add(sel)
	}
	f.Fuzz(func(t *testing.T, sel byte) {
		t.Helper()
		switch sel % 3 {
		case 0:
			fuzzGuardAdmissionFailurePosture(t)
		case 1:
			fuzzGuardAdmissionReasonBounds(t)
		case 2:
			fuzzGuardAdmissionHistoryWiring(t)
		}
	})
}

// fuzzGuardAdmissionFailurePosture pins how a failed detector is answered:
// only a shadow policy runtime downgrades enforcement, a detector failure is
// recognized by its category alone, and audits never need a wired logger.
func fuzzGuardAdmissionFailurePosture(t *testing.T) {
	t.Helper()
	if got := (&gateway{}).guardFailureMode(); got != guardhooks.FailureModeEnforce {
		t.Fatalf("guardFailureMode without a policy runtime = %q, want enforce", got)
	}
	shadow := &gateway{policyRuntime: &PolicyRuntime{mode: PolicyModeShadow}}
	if got := shadow.guardFailureMode(); got != guardhooks.FailureModeShadow {
		t.Fatalf("guardFailureMode under shadow = %q, want shadow", got)
	}

	hits := []guardhooks.Hit{{}, {Category: guardhooks.CatDetectorFailure}}
	if hasDetectorFailure(nil) || hasDetectorFailure(hits[:1]) || !hasDetectorFailure(hits) {
		t.Fatal("only a detector-failure category makes a guard evaluation a detector failure")
	}
	var unwired *gateway
	unwired.guardFailureAudit("egress", guardhooks.VerdictAuditOnly)
	unwired.guardDetectionAudit("mcp_tool_params", hits)
	wired := &gateway{log: fuzzDiscardLogger()}
	wired.guardFailureAudit("egress", guardhooks.VerdictAuditOnly)
	wired.guardDetectionAudit("mcp_tool_params", hits)

	for _, tc := range []struct {
		parts []string
		sep   string
		want  string
	}{
		{nil, ",", ""},
		{[]string{"a"}, ",", "a"},
		{[]string{"secret", "pii"}, ", ", "secret, pii"},
	} {
		if got := joinStrings(tc.parts, tc.sep); got != tc.want {
			t.Fatalf("joinStrings(%q) = %q, want %q", tc.parts, got, tc.want)
		}
	}
}

// fuzzGuardAdmissionReasonBounds pins the trace-stamp reason list: it never
// grows past its bound and the truncated marker is appended exactly once.
func fuzzGuardAdmissionReasonBounds(t *testing.T) {
	t.Helper()
	if traceStampMaxReasons < 2 {
		t.Fatalf("traceStampMaxReasons = %d, want a list that can hold distinct reasons", traceStampMaxReasons)
	}
	full := make([]string, traceStampMaxReasons)
	for i := range full {
		full[i] = "reason-" + string(rune('a'+i))
	}
	clipped := traceStampAppendUnique(full, "late")
	if len(clipped) != traceStampMaxReasons+1 || clipped[traceStampMaxReasons] != traceStampReasonsTruncatedCode {
		t.Fatalf("a reason past the bound = %q, want the bound plus one %q marker", clipped, traceStampReasonsTruncatedCode)
	}
	if got := traceStampAppendUnique(clipped, "later"); len(got) != len(clipped) {
		t.Fatalf("a second reason past the bound = %q, want the list unchanged", got)
	}
}

// fuzzGuardAdmissionHistoryWiring pins the history-admission startup
// contract: enabling the probe without Redis, a stream or a valid bound is a
// configuration error, and a valid wiring arms the gate.
func fuzzGuardAdmissionHistoryWiring(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		cfg     config.Gateway
		rdb     *redis.Client
		wantErr string
	}{
		{config.Gateway{HistoryAdmissionEnabled: true}, nil, "history_admission_enabled requires Redis"},
		{config.Gateway{HistoryAdmissionEnabled: true}, &redis.Client{}, "history_admission_enabled requires event_stream"},
		{config.Gateway{HistoryAdmissionEnabled: true, EventStream: "x", HistoryProbeMaxEntries: -1}, &redis.Client{},
			"history_probe_max_entries must be >= 0"},
	} {
		gate, err := buildHistoryAdmission(tc.cfg, tc.rdb, fuzzDiscardLogger())
		if err == nil || gate != nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("buildHistoryAdmission(max_entries=%d) = (gate=%v, %v), want no gate and an error naming %q",
				tc.cfg.HistoryProbeMaxEntries, gate != nil, err, tc.wantErr)
		}
	}
	wiring := &gatewayWiring{l: fuzzDiscardLogger(), cfg: config.Gateway{
		HistoryAdmissionEnabled: true, EventStream: "yabanin:events", HistoryProbeMaxEntries: 25}}
	gate, err := buildHistoryAdmission(wiring.cfg, &redis.Client{}, wiring.l)
	if err != nil || gate == nil {
		t.Fatalf("buildHistoryAdmission(valid) = (%v, %v), want an armed gate", gate, err)
	}
	logHistoryAdmissionArmed(wiring, gate, budget.Mode(""))
}
