package attemptmeta

// CaptureBuilder retains the first dispatch ordinals, not the first arrivals.
// Its zero value represents an observed lifecycle with no attempts yet.
type CaptureBuilder struct {
	dispatched int
	incomplete bool
	records    *[MaxRequestAttempts]*AttemptRecord
}

// Observe takes a dispatch-assigned ordinal. The returned slot, if retained,
// can be updated as the attempt progresses; callers serialize updates and snapshots.
func (b *CaptureBuilder) Observe(r AttemptRecord) *AttemptRecord {
	b.dispatched = max(b.dispatched, r.Ordinal)
	if r.Ordinal < 1 || r.Ordinal > MaxRequestAttempts || !ValidTarget(r.CandidateID) || !ValidTarget(r.Provider) || !ValidTarget(r.ModelRequested) {
		b.incomplete = true
		return nil
	}
	if b.records == nil {
		b.records = new([MaxRequestAttempts]*AttemptRecord)
	}
	slot := &b.records[r.Ordinal-1]
	if *slot != nil {
		b.incomplete = true
		return nil
	}
	*slot = &r
	return *slot
}

// Snapshot copies the retained rows so later lifecycle updates cannot alter the capture.
func (b *CaptureBuilder) Snapshot() AttemptCapture {
	c := AttemptCapture{Dispatched: b.dispatched, LifecycleComplete: !b.incomplete}
	if b.records == nil {
		return c
	}
	for _, r := range b.records[:min(b.dispatched, MaxRequestAttempts)] {
		if r == nil {
			c.LifecycleComplete = false
			continue
		}
		if r.EndMS == nil || r.Termination == "unknown" {
			c.LifecycleComplete = false
		}
		c.Records = append(c.Records, *r)
	}
	return c
}
