package cli

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/reireirei/yabanin/pkg/attemptmeta"
	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/retry"
	"github.com/reireirei/yabanin/pkg/router"
	"github.com/reireirei/yabanin/pkg/upstream"
)

type attemptJournal struct {
	mu      sync.Mutex
	origin  time.Time
	hops    int
	capture attemptmeta.AttemptCapture
}

type attemptHop struct {
	journal     *attemptJournal
	candidate   string
	hop, passes int
	start       time.Time
}

// Each callback owns its pass counter, even if a future executor overlaps hops.
func observedCandidates(ctx context.Context, origin time.Time, fn router.AttemptFunc) router.AttemptFunc {
	h := invocationIdentityFrom(ctx)
	if h == nil {
		return fn
	}
	j := &h.attempts
	j.mu.Lock()
	j.origin = origin
	j.capture.LifecycleComplete = true
	j.mu.Unlock()
	return func(ctx context.Context, mi resolver.ModelInfo) (int, error) {
		j.mu.Lock()
		j.hops++
		hop := &attemptHop{journal: j, candidate: mi.ModelName, hop: j.hops, start: time.Now()}
		j.mu.Unlock()
		code, err := fn(context.WithValue(ctx, attemptHopKey{}, hop), mi)
		if hop.passes == 0 {
			p := hop.pass(mi)
			p.start = hop.start
			p.finish(ctx, err)
		}
		return code, err
	}
}

type attemptHopKey struct{}
type observedPass struct {
	hop             *attemptHop
	model, provider string
	pass            int
	start           time.Time
	sent, notSent   bool
	status          int
	first           *int64
	index           int
}

func (h *attemptHop) pass(mi resolver.ModelInfo) *observedPass {
	h.passes++
	provider := mi.Provider
	if provider == "" {
		provider = "openai"
	}
	return &observedPass{hop: h, model: mi.ModelName, provider: provider, pass: h.passes, start: time.Now(), index: -1}
}

func observePass(ctx context.Context, mi resolver.ModelInfo) (context.Context, *observedPass) {
	h, _ := ctx.Value(attemptHopKey{}).(*attemptHop)
	if h == nil {
		return ctx, nil
	}
	p := h.pass(mi)
	return upstream.WithExchangeObserver(ctx, p), p
}

func (p *observedPass) Dispatch() {
	p.sent = true
	p.start = time.Now()
	p.reserve()
}
func (p *observedPass) Answer(status int) {
	p.status = status
	if p.index < 0 || status < 100 || status > 599 {
		return
	}
	j := p.hop.journal
	j.mu.Lock()
	defer j.mu.Unlock()
	r := &j.capture.Records[p.index]
	r.Status = &status
	r.Outcome = "executed"
}
func (p *observedPass) TransportFailure(err error) { p.notSent = retry.DefinitelyNotSent(err) }
func (p *observedPass) FirstBodyByte()             { p.first = p.offset(time.Now()) }
func (p *observedPass) offset(at time.Time) *int64 {
	ms := at.Sub(p.hop.journal.origin).Milliseconds()
	if ms <= 0 {
		return nil
	}
	return &ms
}

func (p *observedPass) reserve() {
	j := p.hop.journal
	j.mu.Lock()
	defer j.mu.Unlock()
	c := &j.capture
	c.Dispatched++
	if c.Dispatched > attemptmeta.MaxRequestAttempts || !attemptmeta.ValidTarget(p.hop.candidate) || !attemptmeta.ValidTarget(p.model) || !attemptmeta.ValidTarget(p.provider) {
		c.LifecycleComplete = false
		return
	}
	p.index = len(c.Records)
	c.Records = append(c.Records, attemptmeta.AttemptRecord{
		Ordinal: c.Dispatched, Hop: p.hop.hop, Pass: p.pass,
		CandidateID: p.hop.candidate, Provider: p.provider, ModelRequested: p.model,
		StartMS: p.offset(p.start), Outcome: "unknown", Termination: "unknown",
	})
}

func (p *observedPass) finish(ctx context.Context, err error) {
	if p == nil {
		return
	}
	term, class := "completed", ""
	switch {
	case errors.Is(context.Cause(ctx), errHedgeLost):
		term, class = "hedge_lost", "canceled"
	case errors.Is(ctx.Err(), context.Canceled):
		term, class = "client_cancel", "canceled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		term, class = "upstream_error", "timeout"
	case !p.sent && preflightPolicyRefused(err):
		term, class = "policy_denied", "policy"
	case err != nil && p.status != 0:
		term, class = "upstream_error", "upstream"
	case err != nil:
		term, class = "upstream_error", "transport"
	}
	p.end(time.Now(), term, class)
}

func preflightPolicyRefused(err error) bool {
	var policy *router.PolicyError
	_, refused := provider.Refusal(err)
	return refused || errors.As(err, &policy) || retry.IsRequestNotSent(err)
}

func (p *observedPass) end(at time.Time, term, class string) {
	if p == nil {
		return
	}
	if !p.sent {
		p.reserve()
	}
	if p.index < 0 {
		return
	}
	j := p.hop.journal
	j.mu.Lock()
	defer j.mu.Unlock()
	r := &j.capture.Records[p.index]
	if !p.sent || p.notSent {
		r.NoSend = true
		r.Outcome = "not_executed"
	}
	r.EndMS = p.offset(at)
	r.FirstByteMS = p.first
	r.Termination = term
	r.ErrorClass = class
}

func (j *attemptJournal) snapshot() *attemptmeta.AttemptCapture {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.origin.IsZero() {
		return nil
	}
	c := j.capture
	c.Records = slices.Clone(c.Records)
	for _, row := range c.Records {
		if row.EndMS == nil || row.Termination == "unknown" {
			c.LifecycleComplete = false
			break
		}
	}
	return &c
}

// A canceled competing exchange is not a disconnect of the requesting client.
var errHedgeLost = errors.New("competing attempt won")

func (r *streamRun) endObservedStream(end time.Time, err error) {
	p := r.winningPass
	if p == nil {
		return
	}
	switch {
	case err == nil:
		p.end(end, "completed", "")
	case r.streamIdle != nil && r.streamIdle.Fired():
		p.end(end, "idle_timeout", "timeout")
	case r.ctx.Err() != nil:
		p.end(end, "client_cancel", "canceled")
	default:
		p.end(end, "upstream_error", "upstream")
	}
}
