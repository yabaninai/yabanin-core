package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/ssrf"
)

type packServiceState uint8

const (
	packServiceRefused packServiceState = iota
	// An attempt may have disclosed data even when delivery could not be confirmed.
	packServiceAttemptFailed
	packServiceSucceeded
)

var (
	errPackServiceBinding    = errors.New("pack service binding invalid")
	errPackServiceBody       = errors.New("pack service sealed body missing")
	errPackServiceRequestCap = errors.New("pack service request exceeds byte cap")
	errPackServiceSaturated  = errors.New("pack service in-flight limit reached")
	errPackServiceCredential = errors.New("pack service credential unavailable or invalid")
	errPackServiceValidation = errors.New("pack service reply validation failed or unavailable")
	errPackServiceNetwork    = errors.New("pack service transport failed")
	errPackServiceStatus     = errors.New("pack service returned non-success status")
	errPackServiceReplyCap   = errors.New("pack service reply exceeds byte cap")
	packServiceBearerToken   = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
)

type packServiceOutcome struct {
	state packServiceState
	reply []byte
	err   error
	// match is what validate proved about the reply (packServiceMatch).
	match packServiceMatch
}

type packServiceAttempt struct{ mayHaveSent atomic.Bool }

func (a *packServiceAttempt) failure(err error) packServiceOutcome {
	if a.mayHaveSent.Load() {
		return packServiceOutcome{state: packServiceAttemptFailed, err: err}
	}
	return packServiceOutcome{err: err}
}

type preparedPackServiceRequest struct {
	binding resolver.ServiceBinding
	body    []byte
}

func preparePackServiceRequest(b resolver.ServiceBinding, sealedBody []byte) (*preparedPackServiceRequest, error) {
	if !b.Enabled || b.Validate() != nil {
		return nil, errPackServiceBinding
	}
	if len(sealedBody) == 0 {
		return nil, errPackServiceBody
	}
	if len(sealedBody) > b.RequestByteCap {
		return nil, errPackServiceRequestCap
	}
	b.PermittedFields = slices.Clone(b.PermittedFields)
	return &preparedPackServiceRequest{binding: b, body: bytes.Clone(sealedBody)}, nil
}

type packServiceTransport struct {
	http *http.Transport
	mu   sync.Mutex
	busy map[packServiceBindingKey]int
}

type packServiceBindingKey struct{ org, id string }

// Share one transport across the startup binding snapshot so admissions contend by binding, not request.
// The allow-list snapshot is checked again at every dial: only an exact listed IP literal waives
// the reserved-range verdict, so a request never reaches a private address on the loader's word alone.
// A listed DNS name keeps the guarded dialer, whose rebinding protection decides like any other name.
func newPackServiceTransport(allowed config.PackServiceAllowedOrigins) *packServiceTransport {
	tr := ssrf.NewTransport(ssrf.TransportOptions{GuardDialedIP: true})
	guarded := tr.DialContext
	// The pinned dialer waives the reserved-range verdict for an IP literal only; the wrapper below
	// hands it a listed one and nothing else.
	pinned := ssrf.NewGuardedDialer(ssrf.DialerOptions{TrustedExactHosts: func(host string) bool { return net.ParseIP(host) != nil }})
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if allowed.AdmitsLiteralDial(addr) {
			return pinned(ctx, network, addr)
		}
		return guarded(ctx, network, addr)
	}
	// A fresh HTTP/1 connection and non-rewindable body exclude implicit transport replays.
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	tr.DisableKeepAlives = true
	tr.DisableCompression = true
	tr.MaxResponseHeaderBytes = 64 << 10
	return &packServiceTransport{http: tr, busy: make(map[packServiceBindingKey]int)}
}

func (tr *packServiceTransport) admit(key packServiceBindingKey, limit int) bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.busy[key] >= limit {
		return false
	}
	tr.busy[key]++
	return true
}

func (tr *packServiceTransport) release(key packServiceBindingKey) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.busy[key]--
	if tr.busy[key] == 0 {
		delete(tr.busy, key)
	}
}

// The caller binds credential to CredentialRef. Validation may read, but not
// retain or mutate, the reply; what it proves about the reply is the outcome's match.
// Hooks must finish even after cancellation; the slot remains held until they return.
func sendPackServiceRequest(parent context.Context, tr *packServiceTransport, p *preparedPackServiceRequest, permit *packServiceDispatch, credential func() (string, error), validate func(context.Context, []byte) (packServiceMatch, error)) packServiceOutcome {
	if tr == nil || p == nil {
		return packServiceOutcome{err: errPackServiceBinding}
	}
	if !permit.consume(p) {
		return packServiceOutcome{err: errPackServiceReservation}
	}
	ctx, cancel := context.WithDeadline(parent, permit.deadline)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return packServiceOutcome{err: err}
	}
	if credential == nil {
		return packServiceOutcome{err: errPackServiceCredential}
	}
	if validate == nil {
		return packServiceOutcome{err: errPackServiceValidation}
	}
	key := packServiceBindingKey{p.binding.OrgID, p.binding.ID}
	if !tr.admit(key, p.binding.MaxInFlight) {
		return packServiceOutcome{err: errPackServiceSaturated}
	}

	var attempt packServiceAttempt
	done := make(chan packServiceOutcome, 1)
	// Keep the slot until the hooks exit, even if the caller's deadline expires first.
	go func() {
		out := tr.execute(ctx, p, credential, validate, &attempt)
		tr.release(key)
		done <- out
	}()
	return attempt.await(ctx, done)
}

func (a *packServiceAttempt) await(ctx context.Context, done <-chan packServiceOutcome) packServiceOutcome {
	select {
	case out := <-done:
		if ctx.Err() == nil {
			return out
		}
	case <-ctx.Done():
	}
	return a.failure(ctx.Err())
}

func (p *preparedPackServiceRequest) request(ctx context.Context, credential func() (string, error)) (*http.Request, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	token, err := credential()
	if err != nil || !packServiceBearerToken.MatchString(token) {
		return nil, errPackServiceCredential
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := p.binding
	req, err := http.NewRequestWithContext(ctx, b.Method, b.Origin+b.Path, bytes.NewReader(p.body))
	if err != nil {
		return nil, errPackServiceBinding
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if b.SendTenantHeader {
		req.Header.Set("X-Yabanin-Org-Id", b.OrgID)
	}
	return req, nil
}

func (tr *packServiceTransport) execute(ctx context.Context, p *preparedPackServiceRequest, credential func() (string, error), validate func(context.Context, []byte) (packServiceMatch, error), attempt *packServiceAttempt) packServiceOutcome {
	req, err := p.request(ctx, credential)
	if err != nil {
		return attempt.failure(err)
	}
	reply, err := tr.roundTrip(req, int64(p.binding.ReplyByteCap), attempt)
	if err != nil {
		return attempt.failure(err)
	}
	if err := ctx.Err(); err != nil {
		return attempt.failure(err)
	}
	match, err := validate(ctx, reply)
	if err != nil {
		return attempt.failure(errPackServiceValidation)
	}
	return packServiceOutcome{state: packServiceSucceeded, reply: reply, match: match}
}

func (tr *packServiceTransport) roundTrip(req *http.Request, capBytes int64, attempt *packServiceAttempt) ([]byte, error) {
	ctx := req.Context()
	t := tr.http.Clone()
	dial := t.DialContext
	// net/http detaches dials from request cancellation for pooling; this connection is one-shot.
	t.DialContext = func(_ context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		context.AfterFunc(ctx, func() { _ = conn.Close() })
		return conn, nil
	}
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		// Mark possible disclosure before net/http can write, including a partial write.
		attempt.mayHaveSent.Store(true)
		if ctx.Err() != nil {
			_ = info.Conn.Close()
		}
	}}
	// RoundTrip never follows Location or forwards headers to another destination.
	resp, err := t.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if err != nil {
		if errors.Is(err, ssrf.ErrReservedTarget) {
			return nil, ssrf.ErrReservedTarget
		}
		return nil, errPackServiceNetwork
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errPackServiceStatus
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, capBytes+1))
	if int64(len(body)) > capBytes {
		return nil, errPackServiceReplyCap
	}
	if err != nil {
		return nil, errPackServiceNetwork
	}
	return body, nil
}
