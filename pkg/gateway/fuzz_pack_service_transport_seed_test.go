package cli

// The transport seeds pin what one paid service send may do on the wire: the
// exact request, every refusal before or after the dial, and the origin
// allow-list the dial is checked against.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/ssrf"
	"github.com/stretchr/testify/require"
)

func fuzzSeedPackServiceTransport(f *fuzzSeedRegistrar) {
	sbGapDispatch(f,
		packServiceSeedExactRequest,
		packServiceSeedPreparationRefused,
		packServiceSeedRefusedBeforeDial,
		packServiceSeedSaturatedSlot,
		packServiceSeedForbiddenListener,
		packServiceSeedListedOriginReachedOnlyWhenListed,
		packServiceSeedListedNameKeepsGuard,
		packServiceSeedAllowListSnapshot,
		packServiceSeedDialFailure,
		packServiceSeedRedirectNotFollowed,
		packServiceSeedReplyCaps,
		packServiceSeedTruncatedReply,
		packServiceSeedCredentialRefused,
		packServiceSeedUnusableBinding,
		packServiceSeedCancelAfterConnect,
		packServiceSeedCancellationAtConnect,
		packServiceSeedReplyAfterCancellation,
		packServiceSeedDeadlineAfterDial,
		packServiceSeedValidationRefused,
	)
}

func packServiceSeedExactRequest(t *testing.T, _ string) {
	t.Helper()
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	b := f.binding()
	b.SendTenantHeader = true
	runtime := f.transport(t, true)
	got := sendPackServiceTransportFixture(t.Context(), runtime, packServiceTestPrepare(t, b), packServiceTestCredential, packServiceTestValidate)
	require.Equal(t, packServiceSucceeded, got.state)
	require.NoError(t, got.err)
	require.Equal(t, packServiceMatchNone, got.match)
	require.Equal(t, `{"ok":1}`, string(got.reply))
	r := receivePackServiceTest(t, f.requests)
	require.Equal(t, "POST", r.method)
	require.Equal(t, "/sample/v1/check", r.path)
	require.Equal(t, strings.TrimPrefix(f.server.URL, "https://"), r.host)
	require.Equal(t, packServiceTestBody, r.body)
	require.Equal(t, []string{packServiceTestOrg}, r.headers.Values("X-Yabanin-Org-Id"))
	require.Equal(t, []string{"Bearer sample-token"}, r.headers.Values("Authorization"))
	require.Equal(t, []string{"application/json"}, r.headers.Values("Content-Type"))
	require.Empty(t, r.headers.Values("Accept-Encoding"))
	// The tenant header is opt-in per binding, and every send dials its own connection.
	got = sendPackServiceTransportFixture(t.Context(), runtime, packServiceTestPrepare(t, f.binding()), packServiceTestCredential, packServiceTestValidate)
	require.Equal(t, packServiceSucceeded, got.state)
	require.Empty(t, receivePackServiceTest(t, f.requests).headers.Values("X-Yabanin-Org-Id"))
	require.EqualValues(t, 2, f.count.Load())
	require.EqualValues(t, 2, f.conns.Load())
	require.Empty(t, runtime.busy, "the in-flight slot is released with the send")
}

func packServiceSeedPreparationRefused(t *testing.T, _ string) {
	t.Helper()
	b := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`)).binding()
	disabled := b
	disabled.Enabled = false
	for _, tc := range []struct {
		name string
		b    resolver.ServiceBinding
		body []byte
		want error
	}{
		{name: "binding disabled", b: disabled, body: []byte(packServiceTestBody), want: errPackServiceBinding},
		{name: "body missing", b: b, want: errPackServiceBody},
		{name: "body over cap", b: b, body: []byte(`{"text":"é X78"}`), want: errPackServiceRequestCap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := preparePackServiceRequest(tc.b, tc.body)
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, req)
		})
	}
}

func packServiceSeedRefusedBeforeDial(t *testing.T, _ string) {
	t.Helper()
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	runtime := f.transport(t, true)
	req := packServiceTestPrepare(t, f.binding())
	ahead := time.Now().Add(req.binding.Deadline)
	spent := packServiceSeedPermit(req, ahead)
	spent.state.Store(packServiceSpent)
	other := *req
	other.body = []byte(`{"text": "é X7"}`)
	elsewhere := *req
	elsewhere.binding.Path = "/different"
	out := sendPackServiceRequest(t.Context(), nil, req, packServiceSeedPermit(req, ahead), packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceRefused, errPackServiceBinding)
	for _, tc := range []struct {
		name   string
		permit *packServiceDispatch
	}{
		{name: "nil permit", permit: nil},
		{name: "never issued", permit: &packServiceDispatch{binding: req.binding, bodyDigest: sha256.Sum256(req.body), deadline: ahead}},
		{name: "spent", permit: spent},
		{name: "other body", permit: packServiceSeedPermit(&other, ahead)},
		{name: "other endpoint", permit: packServiceSeedPermit(&elsewhere, ahead)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := sendPackServiceRequest(t.Context(), runtime, req, tc.permit, packServiceTestCredential, packServiceTestValidate)
			requirePackServiceFailure(t, out, packServiceRefused, errPackServiceReservation)
		})
	}
	out = sendPackServiceRequest(t.Context(), runtime, req, packServiceSeedPermit(req, time.Now().Add(-time.Second)), packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceRefused, context.DeadlineExceeded)
	out = sendPackServiceRequest(t.Context(), runtime, req, packServiceSeedPermit(req, ahead), nil, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceRefused, errPackServiceCredential)
	out = sendPackServiceRequest(t.Context(), runtime, req, packServiceSeedPermit(req, ahead), packServiceTestCredential, nil)
	requirePackServiceFailure(t, out, packServiceRefused, errPackServiceValidation)
	require.Zero(t, f.conns.Load())
	require.Zero(t, f.count.Load())
	require.Empty(t, runtime.busy)
}

func packServiceSeedSaturatedSlot(t *testing.T, _ string) {
	t.Helper()
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	runtime := f.transport(t, true)
	req := packServiceTestPrepare(t, f.binding())
	key := packServiceBindingKey{req.binding.OrgID, req.binding.ID}
	// A request already in flight holds the binding's only slot.
	require.True(t, runtime.admit(key, req.binding.MaxInFlight))
	out := sendPackServiceTransportFixture(t.Context(), runtime, req, packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceRefused, errPackServiceSaturated)
	require.Zero(t, f.conns.Load())
	runtime.release(key)
	// A release that leaves another request in flight keeps the slot counted.
	require.True(t, runtime.admit(key, 2))
	require.True(t, runtime.admit(key, 2))
	require.False(t, runtime.admit(key, 2))
	runtime.release(key)
	require.Equal(t, 1, runtime.busy[key])
	runtime.release(key)
	require.Empty(t, runtime.busy)
	out = sendPackServiceTransportFixture(t.Context(), runtime, req, packServiceTestCredential, packServiceTestValidate)
	require.Equal(t, packServiceSucceeded, out.state)
	require.EqualValues(t, 1, f.count.Load())
	require.Empty(t, runtime.busy)
}

func packServiceSeedForbiddenListener(t *testing.T, _ string) {
	t.Helper()
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	out := sendPackServiceTransportFixture(t.Context(), f.transport(t, false), packServiceTestPrepare(t, f.binding()), packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceRefused, ssrf.ErrReservedTarget)
	require.Zero(t, f.conns.Load())
	require.Zero(t, f.count.Load())
}

func packServiceSeedListedOriginReachedOnlyWhenListed(t *testing.T, _ string) {
	t.Helper()
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	req := packServiceTestPrepare(t, f.binding())
	out := sendPackServiceTransportFixture(t.Context(), f.transport(t, true), req, packServiceTestCredential, packServiceTestValidate)
	require.Equal(t, packServiceSucceeded, out.state)
	require.Equal(t, `{"ok":1}`, string(out.reply))
	// A listed origin is one host and port: the same host on another port stays refused.
	other, err := config.ParsePackServiceAllowedOrigins("https://127.0.0.1:1")
	require.NoError(t, err)
	out = sendPackServiceTransportFixture(t.Context(), f.transportWith(other), req, packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceRefused, ssrf.ErrReservedTarget)
	require.EqualValues(t, 1, f.conns.Load())
	require.EqualValues(t, 1, f.count.Load())
}

// A listed DNS name keeps the guarded dialer: a name answering in a reserved range is
// refused, where the same service spelled as its IP literal is the listed pin and is dialed.
func packServiceSeedListedNameKeepsGuard(t *testing.T, _ string) {
	t.Helper()
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	literal, err := config.ParsePackServiceAllowedOrigins(f.server.URL)
	require.NoError(t, err)
	out := sendPackServiceTransportFixture(t.Context(), f.transportWith(literal), packServiceTestPrepare(t, f.binding()), packServiceTestCredential, packServiceTestValidate)
	require.Equal(t, packServiceSucceeded, out.state, "a listed IP literal is admitted")
	// Like pkg/ssrf's own default-lookup test, the name must answer from the hosts file, not the network.
	ips, err := net.DefaultResolver.LookupIPAddr(t.Context(), "localhost")
	if err != nil {
		t.Skipf("localhost not resolvable on this host: %v", err)
	}
	require.NotEmpty(t, ips)
	for _, ip := range ips {
		require.True(t, ssrf.IsReserved(ip.IP), "%s must answer in a reserved range for this posture to prove the guard", ip.IP)
	}
	_, port, err := net.SplitHostPort(strings.TrimPrefix(f.server.URL, "https://"))
	require.NoError(t, err)
	b := f.binding()
	b.Origin = "https://localhost:" + port
	listed, err := config.ParsePackServiceAllowedOrigins(b.Origin)
	require.NoError(t, err)
	require.True(t, listed.AdmitsDial("localhost:"+port), "the name is listed")
	out = sendPackServiceTransportFixture(t.Context(), f.transportWith(listed), packServiceTestPrepare(t, b), packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceRefused, ssrf.ErrReservedTarget)
	require.EqualValues(t, 1, f.conns.Load(), "only the literal's connection reached the service")
	require.EqualValues(t, 1, f.count.Load())
}

// The list is read when a transport is built and never at a dial.
func packServiceSeedAllowListSnapshot(t *testing.T, _ string) {
	t.Helper()
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	req := packServiceTestPrepare(t, f.binding())
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", f.server.URL)
	listed, err := (config.Gateway{}).PackServiceAllowedOrigins()
	require.NoError(t, err)
	runtime := f.transportWith(listed)
	// The binding was loaded while its origin was listed; the entry is gone before the next snapshot.
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", "")
	removed, err := (config.Gateway{}).PackServiceAllowedOrigins()
	require.NoError(t, err)
	out := sendPackServiceTransportFixture(t.Context(), f.transportWith(removed), req, packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceRefused, ssrf.ErrReservedTarget)
	require.Zero(t, f.conns.Load())
	out = sendPackServiceTransportFixture(t.Context(), runtime, req, packServiceTestCredential, packServiceTestValidate)
	require.Equal(t, packServiceSucceeded, out.state, "a built transport keeps the origins it was built with")
	require.EqualValues(t, 1, f.count.Load())
}

func packServiceSeedDialFailure(t *testing.T, _ string) {
	t.Helper()
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	runtime := f.transport(t, true)
	req := packServiceTestPrepare(t, f.binding())
	f.server.Close()
	out := sendPackServiceTransportFixture(t.Context(), runtime, req, packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceRefused, errPackServiceNetwork)
	require.Zero(t, f.count.Load())
}

func packServiceSeedRedirectNotFollowed(t *testing.T, _ string) {
	t.Helper()
	other := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	f := newPackServiceFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", other.server.URL+"/other")
		w.WriteHeader(http.StatusSeeOther)
	})
	out := sendPackServiceTransportFixture(t.Context(), f.transport(t, true), packServiceTestPrepare(t, f.binding()), packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceAttemptFailed, errPackServiceStatus)
	require.EqualValues(t, 1, f.count.Load())
	require.Zero(t, other.conns.Load())
	require.Zero(t, other.count.Load())
}

func packServiceSeedReplyCaps(t *testing.T, _ string) {
	t.Helper()
	for _, tc := range []struct {
		name  string
		body  string
		state packServiceState
		err   error
	}{
		{name: "exact", body: `{"ok":1}`, state: packServiceSucceeded},
		{name: "one over", body: `{"ok":10}`, state: packServiceAttemptFailed, err: errPackServiceReplyCap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPackServiceFixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.(http.Flusher).Flush()
				packServiceTestReply(tc.body)(w, r)
			})
			out := sendPackServiceTransportFixture(t.Context(), f.transport(t, true), packServiceTestPrepare(t, f.binding()), packServiceTestCredential, packServiceTestValidate)
			require.Equal(t, tc.state, out.state)
			require.ErrorIs(t, out.err, tc.err)
			if tc.err == nil {
				require.Equal(t, tc.body, string(out.reply))
			} else {
				require.Nil(t, out.reply)
			}
			require.EqualValues(t, 1, f.count.Load())
		})
	}
}

func packServiceSeedTruncatedReply(t *testing.T, _ string) {
	t.Helper()
	// The declared length exceeds the bytes written, so the body ends early.
	f := newPackServiceFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, `{"ok":`)
	})
	b := f.binding()
	b.ReplyByteCap = 128
	out := sendPackServiceTransportFixture(t.Context(), f.transport(t, true), packServiceTestPrepare(t, b), packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceAttemptFailed, errPackServiceNetwork)
	require.EqualValues(t, 1, f.count.Load())
}

func packServiceSeedCredentialRefused(t *testing.T, _ string) {
	t.Helper()
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	runtime := f.transport(t, true)
	req := packServiceTestPrepare(t, f.binding())
	private := errors.New("synthetic private detail")
	for _, tc := range []struct {
		name       string
		credential func() (string, error)
		leak       string
	}{
		{name: "lookup failed", credential: func() (string, error) { return "", private }, leak: "synthetic private detail"},
		{name: "malformed token", credential: func() (string, error) { return "not a bearer token", nil }, leak: "not a bearer token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := sendPackServiceTransportFixture(t.Context(), runtime, req, tc.credential, packServiceTestValidate)
			requirePackServiceFailure(t, out, packServiceRefused, errPackServiceCredential)
			require.NotContains(t, out.err.Error(), tc.leak)
		})
	}
	// A lookup that outlives the request ends the request with the caller's cancellation.
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	var lookups atomic.Int32
	out := sendPackServiceRequest(ctx, runtime, req, packServiceSeedPermit(req, time.Now().Add(req.binding.Deadline)),
		func() (string, error) { lookups.Add(1); cancel(); return "sample-token", nil }, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceRefused, context.Canceled)
	require.EqualValues(t, 1, lookups.Load())
	require.Zero(t, f.conns.Load())
}

func packServiceSeedUnusableBinding(t *testing.T, _ string) {
	t.Helper()
	req := packServiceTestPrepare(t, newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`)).binding())
	lookups := 0
	credential := func() (string, error) { lookups++; return "sample-token", nil }
	expired, cancel := context.WithTimeout(t.Context(), -time.Second)
	t.Cleanup(cancel)
	formed, err := req.request(expired, credential)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, formed)
	require.Zero(t, lookups, "an expired request context refuses before any lookup")
	canceled, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	formed, err = req.request(canceled, func() (string, error) { stop(); return "sample-token", nil })
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, formed)
	// An origin that cannot be parsed is a binding error, never a request to a guessed target.
	req.binding.Origin = "https://bad host"
	formed, err = req.request(t.Context(), credential)
	require.ErrorIs(t, err, errPackServiceBinding)
	require.Nil(t, formed)
	require.Equal(t, 1, lookups)
}

func packServiceSeedCancelAfterConnect(t *testing.T, _ string) {
	t.Helper()
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	req := packServiceTestPrepare(t, f.binding())
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	// The trace composes with the guard's own, so the cancellation lands once the connection is obtained.
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { cancel() }})
	var validated atomic.Bool
	out := sendPackServiceRequest(ctx, f.transport(t, true), req, packServiceSeedPermit(req, time.Now().Add(req.binding.Deadline)), packServiceTestCredential,
		func(context.Context, []byte) (packServiceMatch, error) {
			validated.Store(true)
			return packServiceMatchNone, nil
		})
	requirePackServiceFailure(t, out, packServiceAttemptFailed, context.Canceled)
	require.False(t, validated.Load(), "a reply that arrives after the cancellation is never validated")
}

func packServiceSeedDeadlineAfterDial(t *testing.T, _ string) {
	t.Helper()
	canceled := make(chan struct{})
	f := newPackServiceFixture(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-t.Context().Done():
		}
	})
	b := f.binding()
	b.Deadline = 500 * time.Millisecond
	out := sendPackServiceTransportFixture(t.Context(), f.transport(t, true), packServiceTestPrepare(t, b), packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, out, packServiceAttemptFailed, context.DeadlineExceeded)
	require.EqualValues(t, 1, f.count.Load())
	// The one-shot connection closes with the deadline instead of lingering for a replay.
	receivePackServiceTest(t, canceled)
}

func packServiceSeedValidationRefused(t *testing.T, _ string) {
	t.Helper()
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	seen := make(chan string, 1)
	validate := func(_ context.Context, reply []byte) (packServiceMatch, error) {
		seen <- string(reply)
		return 0, errors.New("synthetic reply detail")
	}
	out := sendPackServiceTransportFixture(t.Context(), f.transport(t, true), packServiceTestPrepare(t, f.binding()), packServiceTestCredential, validate)
	requirePackServiceFailure(t, out, packServiceAttemptFailed, errPackServiceValidation)
	require.NotContains(t, out.err.Error(), "synthetic reply detail")
	require.Equal(t, `{"ok":1}`, receivePackServiceTest(t, seen))
	require.EqualValues(t, 1, f.count.Load())
}

// packServiceSeedLateCancellation reports a cancellation its Done channel never
// carries. net/http abandons a dial that completes after its request was
// cancelled, so the connection hook's own cancellation check can be witnessed
// no other way.
type packServiceSeedLateCancellation struct{ context.Context }

func (packServiceSeedLateCancellation) Err() error { return context.Canceled }

func packServiceSeedCancellationAtConnect(t *testing.T, _ string) {
	t.Helper()
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	runtime := f.transport(t, true)
	req := packServiceTestPrepare(t, f.binding())
	formed, err := req.request(t.Context(), packServiceTestCredential)
	require.NoError(t, err)
	var attempt packServiceAttempt
	reply, err := runtime.roundTrip(formed.WithContext(packServiceSeedLateCancellation{Context: t.Context()}), int64(req.binding.ReplyByteCap), &attempt)
	require.ErrorIs(t, err, errPackServiceNetwork)
	require.Nil(t, reply)
	require.Equal(t, packServiceAttemptFailed, attempt.failure(err).state, "a connection that was obtained counts as possibly disclosed")
	require.EqualValues(t, 1, f.conns.Load())
	require.Zero(t, f.count.Load(), "the connection closes before the request is written")
	// The same send under a live caller reaches the service.
	formed, err = req.request(t.Context(), packServiceTestCredential)
	require.NoError(t, err)
	reply, err = runtime.roundTrip(formed, int64(req.binding.ReplyByteCap), &packServiceAttempt{})
	require.NoError(t, err)
	require.Equal(t, `{"ok":1}`, string(reply))
	require.EqualValues(t, 1, f.count.Load())
}

// packServiceSeedReplyGate passes the response headers, then releases the
// service's held body and cancels the caller once that body has been read.
type packServiceSeedReplyGate struct {
	net.Conn
	release func()
	cancel  func()
	headers bool
}

func (g *packServiceSeedReplyGate) Read(p []byte) (int, error) {
	if g.headers {
		g.release()
		n, err := g.Conn.Read(p)
		// The cancellation lands after the body arrived and before it is validated.
		g.cancel()
		return n, err
	}
	n, err := g.Conn.Read(p)
	if bytes.Contains(p[:n], []byte("\r\n\r\n")) {
		g.headers = true
	}
	return n, err
}

func packServiceSeedReplyAfterCancellation(t *testing.T, _ string) {
	t.Helper()
	const answer = `{"ok":1}`
	held := make(chan struct{})
	served := new(atomic.Int32)
	// A plaintext sink is what lets the dialed connection observe the wire.
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(answer)))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-held
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(sink.Close)
	u, err := url.Parse(sink.URL)
	require.NoError(t, err)
	allow, err := ssrf.NewAllowListTrustingExactPins([]string{u.Hostname()})
	require.NoError(t, err)
	dial := ssrf.NewGuardedDialer(ssrf.DialerOptions{TrustedExactHosts: allow.TrustsExactPin})
	release := sync.OnceFunc(func() { close(held) })
	parent, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	runtime := newPackServiceTransport(config.PackServiceAllowedOrigins{})
	runtime.http.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &packServiceSeedReplyGate{Conn: conn, release: release, cancel: cancel}, nil
	}
	req := &preparedPackServiceRequest{binding: resolver.ServiceBinding{OrgID: packServiceTestOrg, Method: http.MethodPost,
		Origin: sink.URL, Path: "/sample/v1/check", ReplyByteCap: len(answer)}, body: []byte(packServiceTestBody)}
	var validated atomic.Bool
	validate := func(context.Context, []byte) (packServiceMatch, error) {
		validated.Store(true)
		return packServiceMatchNone, nil
	}
	out := runtime.execute(parent, req, packServiceTestCredential, validate, &packServiceAttempt{})
	require.Equal(t, packServiceAttemptFailed, out.state)
	require.ErrorIs(t, out.err, context.Canceled)
	require.Nil(t, out.reply)
	require.False(t, validated.Load(), "a reply that arrives after the cancellation is never validated")
	// The same reply under a live caller is validated.
	out = runtime.execute(t.Context(), req, packServiceTestCredential, validate, &packServiceAttempt{})
	require.Equal(t, packServiceSucceeded, out.state)
	require.Equal(t, answer, string(out.reply))
	require.True(t, validated.Load())
	require.EqualValues(t, 2, served.Load())
}
