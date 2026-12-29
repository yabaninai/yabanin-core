package runtimesignal

import "time"

// Retry-After bounds for an enforced throttle, in seconds. The ceiling matches
// the product's other client-facing 429 hint writers, so one bounded response
// shape holds across surfaces. The floor is reached by rounding up: every
// positive pause yields at least one second.
const (
	MinRetryAfterSeconds = 1
	MaxRetryAfterSeconds = 60
)

// RetryAfterSeconds maps a configured throttle pause to the Retry-After value
// of an enforced 429. Whole-second ceilings round up so a client never retries
// before the configured pause ends, except where the pause exceeds the ceiling
// (the client is re-throttled until the pause expires). A non-positive pause is malformed
// configuration, not a shorter throttle: it fails closed at the maximum bound,
// like an unknown action ranks as deny.
func RetryAfterSeconds(pause time.Duration) int {
	if pause <= 0 {
		return MaxRetryAfterSeconds
	}
	if pause > MaxRetryAfterSeconds*time.Second {
		return MaxRetryAfterSeconds
	}
	return int((pause + time.Second - 1) / time.Second)
}
