package runtimesignal

// MaxDetectorEvents bounds the input and working set of each detector call.
const MaxDetectorEvents = 4096

// DetectorAbstention explains why a detector could not evaluate its input.
// An empty reason with no evidence means evaluation completed without a match.
type DetectorAbstention string

// Abstention reasons distinguish missing evidence from input or configuration faults.
const (
	AbstainInvalidConfig DetectorAbstention = "invalid_config"
	AbstainInsufficient  DetectorAbstention = "insufficient"
	AbstainTruncated     DetectorAbstention = "truncated"
	AbstainOutOfOrder    DetectorAbstention = "out_of_order"
	AbstainInvalidEvent  DetectorAbstention = "invalid_event"
)

func sequenceAbstention(previous, current uint64) DetectorAbstention {
	if current == 0 {
		return AbstainInvalidEvent
	}
	if current <= previous {
		return AbstainOutOfOrder
	}
	return ""
}

// A strictly increasing sequence with a wider span than its sample count has missing events.
func sequenceHasGap(first, last uint64, count int) bool {
	span := uint64(0)
	if count > 1 {
		span = uint64(count - 1)
	}
	return last-first != span
}

func validDetectorID(id string) bool {
	return len(id) <= MaxIDBytes && identifierPattern.MatchString(id)
}
