package cli

import (
	"context"
	"errors"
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
	mu         sync.Mutex
	origin     time.Time
	hops       int
	dispatched int
	capture    attemptmeta.CaptureBuilder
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
	record          *attemptmeta.AttemptRecord
}

func (h *attemptHop) pass(mi resolver.ModelInfo) *observedPass {
	h.passes++
	provider := mi.Provider
	if provider == "" {
		provider = "openai"
	}
	return &observedPass{hop: h, model: mi.ModelName, provider: provider, pass: h.passes, start: time.Now()}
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
	if p.record == nil || status < 100 || status > 599 {
		return
	}
	j := p.hop.journal
	j.mu.Lock()
	defer j.mu.Unlock()
	p.record.Status = &status
	p.record.Outcome = "executed"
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
	j.dispatched++
	p.record = j.capture.Observe(attemptmeta.AttemptRecord{
		Ordinal: j.dispatched, Hop: p.hop.hop, Pass: p.pass,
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
	if p.record == nil {
		return
	}
	j := p.hop.journal
	j.mu.Lock()
	defer j.mu.Unlock()
	r := p.record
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
	c := j.capture.Snapshot()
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
