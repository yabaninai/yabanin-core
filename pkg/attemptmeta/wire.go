package attemptmeta

import "encoding/json"

// Field names the optional terminal-facts member that carries a capture.
const Field = "attempt_capture_v1"

// Decode parses the canonical scalar form; invalid telemetry is an error here.
// The scalar inside terminal facts is canonical JSON. A round-trip comparison
// rejects unknown, missing and duplicate members without trusting map semantics.
func Decode(raw string) (*AttemptCapture, error) {
	if len(raw) > MaxWireBytes {
		return nil, errAttemptMetadata
	}
	var c AttemptCapture
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return nil, errAttemptMetadata
	}
	if _, _, err := c.Shape(); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(c)
	if err != nil || string(encoded) != raw {
		return nil, errAttemptMetadata
	}
	return &c, nil
}

// Encode serializes the capture as canonical JSON for terminal facts.
// Invalid telemetry degrades to an explicit partial set, not a terminal accounting error.
func (c AttemptCapture) Encode() string {
	rows, coverage, err := c.Shape()
	if err != nil {
		c = AttemptCapture{Dispatched: max(0, c.Dispatched)}
	} else {
		c.Records = rows
		c.LifecycleComplete = coverage == "complete"
	}
	b, _ := json.Marshal(c) // Only integers, booleans and bounded identifier strings.
	return string(b)
}
