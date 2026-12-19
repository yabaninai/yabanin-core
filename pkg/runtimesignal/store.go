package runtimesignal

import (
	"crypto/rand"
	"strings"
	"sync"
	"time"
)

const MaxCapacity = 4096

type Config struct {
	Capacity        int
	PerKindCapacity int
	TTL             time.Duration
	Clock           func() time.Time // nil uses time.Now; injected clocks must not reenter the store.
}

type Outcome string

const (
	Recorded           Outcome = "recorded"
	Duplicate          Outcome = "duplicate"
	DroppedReplicaFull Outcome = "replica_full"
	DroppedKindFull    Outcome = "kind_full"
)

type Observation struct {
	Signal
	// Retention uses the store clock, not the producer's observation time.
	StoredAt  time.Time
	ExpiresAt time.Time
}

// Coverage counts observations, not requests. Loss counters are replica-lifetime totals.
type Coverage struct {
	Stored     int
	Dropped    uint64
	Expired    uint64
	Insertions uint64
	LastDropAt time.Time
}

type CoverageState string

const (
	NoSignalsObserved CoverageState = "no signals observed"
	Observed          CoverageState = "observed"
	Partial           CoverageState = "partial"
)

func (c Coverage) State() CoverageState {
	if c.Dropped != 0 || c.Expired != 0 {
		return Partial
	}
	if c.Stored != 0 {
		return Observed
	}
	return NoSignalsObserved
}

type Snapshot struct {
	ReplicaID    string
	TTL          time.Duration
	AsOf         time.Time
	Coverage     Coverage
	Observations []Observation
}

// Strongest reports the strictest retained action, breaking rank ties by first retention.
func (s Snapshot) Strongest(kind Kind, requestKey string) (Observation, bool) {
	if requestKey == "" {
		return Observation{}, false
	}
	var best Observation
	found := false
	for _, entry := range s.Observations {
		if entry.Kind != kind || entry.RequestKey != requestKey {
			continue
		}
		if !found || entry.Action.Rank() > best.Action.Rank() {
			best, found = entry, true
		}
	}
	return best, found
}

// Store is replica-local and shadow-only. Use NewStore; do not copy a Store.
type Store struct {
	replicaID string
	config    Config

	mu         sync.Mutex
	entries    []Observation
	nextExpiry time.Time
	byKind     [kindLimit]int
	replays    map[ReplayIdentity]struct{}
	coverage   Coverage
}

func NewStore(cfg Config) (*Store, error) {
	if cfg.Capacity < 1 || cfg.Capacity > MaxCapacity {
		return nil, &ValidationError{Reason: DropMalformed, Field: "capacity"}
	}
	if cfg.PerKindCapacity < 1 || cfg.PerKindCapacity > cfg.Capacity {
		return nil, &ValidationError{Reason: DropMalformed, Field: "per_kind_capacity"}
	}
	if cfg.TTL <= 0 {
		return nil, &ValidationError{Reason: DropMalformed, Field: "ttl"}
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	return &Store{
		replicaID: rand.Text(),
		config:    cfg,
		entries:   make([]Observation, 0, cfg.Capacity),
		replays:   make(map[ReplayIdentity]struct{}, cfg.Capacity),
	}, nil
}

func (s *Store) ReplicaID() string { return s.replicaID }

func (s *Store) Append(entry Signal) (Outcome, error) {
	if err := Validate(entry); err != nil {
		return "", err
	}
	if err := s.validateReplica(entry.ReplicaID); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.config.Clock()
	s.expire(now)
	return s.record(entry, now), nil
}

// Observe validates the whole event before writing; valid findings compete for capacity in input order.
func (s *Store) Observe(event Event) ([]Outcome, error) {
	entries, err := Step(event)
	if err != nil {
		return nil, err
	}
	if err := s.validateReplica(event.ReplicaID); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.config.Clock()
	s.expire(now)
	outcomes := make([]Outcome, 0, len(entries))
	for _, entry := range entries {
		outcomes = append(outcomes, s.record(entry, now))
	}
	return outcomes, nil
}

func (s *Store) validateReplica(replicaID string) error {
	if replicaID != s.replicaID {
		return &ValidationError{Reason: DropMalformed, Field: "replica_id"}
	}
	return nil
}

// Snapshot owns its observation slice and lists live observations in retention order.
func (s *Store) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.config.Clock()
	s.expire(now)
	coverage := s.coverage
	coverage.Stored = len(s.entries)
	return Snapshot{
		ReplicaID: s.replicaID, TTL: s.config.TTL, AsOf: now, Coverage: coverage,
		Observations: append([]Observation(nil), s.entries...),
	}
}

func (s *Store) record(entry Signal, now time.Time) Outcome {
	key, _ := entry.ReplayIdentity()
	if _, exists := s.replays[key]; exists {
		return Duplicate
	}
	var outcome Outcome
	switch {
	case len(s.entries) >= s.config.Capacity:
		outcome = DroppedReplicaFull
	case s.byKind[entry.Kind] >= s.config.PerKindCapacity:
		outcome = DroppedKindFull
	default:
		s.insert(entry, now)
		return Recorded
	}
	s.coverage.Dropped++
	s.coverage.LastDropAt = now
	return outcome
}

func (s *Store) insert(entry Signal, now time.Time) {
	entry = ownSignal(entry)
	entry.ReplicaID = s.replicaID
	expiresAt := now.Add(s.config.TTL)
	if len(s.entries) == 0 || expiresAt.Before(s.nextExpiry) {
		s.nextExpiry = expiresAt
	}
	s.coverage.Insertions++
	s.entries = append(s.entries, Observation{Signal: entry, StoredAt: now, ExpiresAt: expiresAt})
	s.byKind[entry.Kind]++
	if key, ok := entry.ReplayIdentity(); ok {
		s.replays[key] = struct{}{}
	}
}

// Copy retained strings so even a short substring cannot pin an unbounded producer buffer.
func ownSignal(entry Signal) Signal {
	entry.RequestKey = strings.Clone(entry.RequestKey)
	entry.Action = Action(strings.Clone(string(entry.Action)))
	entry.Scope.OrgID = strings.Clone(entry.Scope.OrgID)
	entry.Scope.SessionID = strings.Clone(entry.Scope.SessionID)
	entry.Scope.AgentID = strings.Clone(entry.Scope.AgentID)
	entry.Scope.TaskID = strings.Clone(entry.Scope.TaskID)
	entry.ObservedAt = entry.ObservedAt.UTC()
	return entry
}

func (s *Store) expire(now time.Time) {
	if len(s.entries) == 0 || !now.After(s.nextExpiry) {
		return
	}
	live := s.entries[:0]
	for _, entry := range s.entries {
		if !now.After(entry.ExpiresAt) {
			if len(live) == 0 || entry.ExpiresAt.Before(s.nextExpiry) {
				s.nextExpiry = entry.ExpiresAt
			}
			live = append(live, entry)
			continue
		}
		if key, ok := entry.ReplayIdentity(); ok {
			delete(s.replays, key)
		}
		s.byKind[entry.Kind]--
		s.coverage.Expired++
	}
	clear(s.entries[len(live):])
	s.entries = live
}
