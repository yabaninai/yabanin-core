package runtimesignal_test

import (
	"math"
	"testing"
	"time"

	signal "github.com/reireirei/yabanin/pkg/runtimesignal"
)

// Expected values are the frozen contract of docs/runtime-signals.md §1.2:
// bounds 1..60 seconds, whole-second ceilings round up, malformed fails closed
// at the maximum.
func TestRetryAfterBounds(t *testing.T) {
	if signal.MinRetryAfterSeconds != 1 || signal.MaxRetryAfterSeconds != 60 {
		t.Fatalf("bounds = %d..%d; want 1..60", signal.MinRetryAfterSeconds, signal.MaxRetryAfterSeconds)
	}
}

func TestRetryAfterSeconds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pause time.Duration
		want  int
	}{
		{"negative pause is malformed", -time.Second, 60},
		{"zero pause is malformed", 0, 60},
		{"sub-second pause rounds up", 250 * time.Millisecond, 1},
		{"just below a second rounds up", time.Second - time.Nanosecond, 1},
		{"exact minimum", time.Second, 1},
		{"whole seconds pass through", 30 * time.Second, 30},
		{"sub-second remainder rounds up", 30*time.Second + 500*time.Millisecond, 31},
		{"exact maximum", 60 * time.Second, 60},
		{"just above the maximum clamps", 60*time.Second + time.Nanosecond, 60},
		{"above the maximum with a remainder clamps", 60*time.Second + 500*time.Millisecond, 60},
		{"above the maximum clamps", 90 * time.Second, 60},
		{"largest duration clamps", time.Duration(math.MaxInt64), 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := signal.RetryAfterSeconds(tc.pause); got != tc.want {
				t.Fatalf("RetryAfterSeconds(%v) = %d; want %d", tc.pause, got, tc.want)
			}
		})
	}
}
