package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/reireirei/yabanin/pkg/config"
	"github.com/reireirei/yabanin/pkg/resolver"
	"github.com/reireirei/yabanin/pkg/ssrf"
	"github.com/reireirei/yabanin/pkg/verticals"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

const packServiceTestOrg = "12345678-1234-4123-8123-123456789abc"

// A var, not a const: the body is asserted byte for byte, not as a JSON document.
var packServiceTestBody = `{"text":"é X7"}`

type packServiceArrival struct {
	method, path, host, body string
	headers                  http.Header
	err                      error
}

type packServiceFixture struct {
	server   *httptest.Server
	requests chan packServiceArrival
	count    atomic.Int32
	conns    atomic.Int32
}

func newPackServiceFixture(t *testing.T, reply http.HandlerFunc) *packServiceFixture {
	t.Helper()
	f := &packServiceFixture{requests: make(chan packServiceArrival, 8)}
	f.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		f.count.Add(1)
		f.requests <- packServiceArrival{r.Method, r.RequestURI, r.Host, string(body), r.Header.Clone(), err}
		reply(w, r)
	}))
	f.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			f.conns.Add(1)
		}
	}
	f.server.StartTLS()
	t.Cleanup(f.server.Close)
	return f
}

func packServiceTestReply(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}
}

// transportWith builds the production transport with allowed as its allow-list snapshot
// and trusts the fixture's certificate.
func (f *packServiceFixture) transportWith(allowed config.PackServiceAllowedOrigins) *packServiceTransport {
	runtime := newPackServiceTransport(allowed)
	runtime.http.TLSClientConfig = f.server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	return runtime
}

// transport lists the fixture's exact origin when pin is set, which is the only
// way the loopback fixture is dialed.
func (f *packServiceFixture) transport(t *testing.T, pin bool) *packServiceTransport {
	t.Helper()
	if !pin {
		return f.transportWith(config.PackServiceAllowedOrigins{})
	}
	allowed, err := config.ParsePackServiceAllowedOrigins(f.server.URL)
	require.NoError(t, err)
	return f.transportWith(allowed)
}

func (f *packServiceFixture) binding() resolver.ServiceBinding {
	return resolver.ServiceBinding{
		OrgID: packServiceTestOrg, ID: "sample-service", Target: "sample-node", Revision: "v1", Enabled: true,
		Method: http.MethodPost, Origin: f.server.URL, Path: "/sample/v1/check",
		Operation: "chat_input_text", Purpose: "check", DataClass: "sample", RecipientRole: "processor",
		PermittedFields: []string{"prompt"}, CredentialRef: "sample-ref",
		Input:          profile.SchemaPin{ID: "service.text-input.v1", SHA256: "190dc6cb959c4f4d22d83a1ed04b34490f32b9d3cfbb27bf5f92a776e1632ef7"},
		Output:         profile.SchemaPin{ID: "service.findings.v1", SHA256: "2f50aebc6ef16b10a443956dc6f7e47a1c42e31e7ae4d6d374094edb2b0fbfa5"},
		RequestByteCap: 16, ReplyByteCap: 8, MaxInFlight: 1, Deadline: 5 * time.Second, MaxCost: 10_000,
	}
}

func packServiceTestPrepare(t *testing.T, b resolver.ServiceBinding) *preparedPackServiceRequest {
	t.Helper()
	d := profile.ServiceDecl{Input: b.Input, Output: b.Output, RequestByteCap: b.RequestByteCap,
		Projection: profile.ServiceProjection{Field: "prompt", Wire: "text", Type: "string"}}
	schemas, err := profile.CompileServiceSchemas(d)
	require.NoError(t, err)
	body, err := schemas.ProjectInput(d, verticals.Request{Prompt: "é X7"}, b.RequestByteCap)
	require.NoError(t, err)
	req, err := preparePackServiceRequest(b, body)
	require.NoError(t, err)
	clear(body)
	return req
}

func packServiceTestCredential() (string, error) { return "sample-token", nil }

// packServiceTestValidate proves the fixture replies, which carry no findings.
func packServiceTestValidate(context.Context, []byte) (packServiceMatch, error) {
	return packServiceMatchNone, nil
}

func sendPackServiceTransportFixture(ctx context.Context, tr *packServiceTransport, req *preparedPackServiceRequest, credential func() (string, error), validate func(context.Context, []byte) (packServiceMatch, error)) packServiceOutcome {
	permit := &packServiceDispatch{binding: req.binding, bodyDigest: sha256.Sum256(req.body), deadline: time.Now().Add(req.binding.Deadline)}
	permit.state.Store(packServiceReady)
	return sendPackServiceRequest(ctx, tr, req, permit, credential, validate)
}

func receivePackServiceTest[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fixture")
		var zero T
		return zero
	}
}

func requirePackServiceFailure(t *testing.T, got packServiceOutcome, state packServiceState, err error) {
	t.Helper()
	require.Equal(t, state, got.state)
	require.ErrorIs(t, got.err, err)
	require.Nil(t, got.reply)
}

func TestPackServiceExactRequest(t *testing.T) {
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	b := f.binding()
	b.SendTenantHeader = true
	runtime := f.transport(t, true)
	req := packServiceTestPrepare(t, b)
	got := sendPackServiceTransportFixture(t.Context(), runtime, req, packServiceTestCredential, packServiceTestValidate)
	require.Equal(t, packServiceSucceeded, got.state)
	require.NoError(t, got.err)
	require.Equal(t, packServiceMatchNone, got.match, "the outcome carries what validate proved")
	require.Equal(t, `{"ok":1}`, string(got.reply))
	r := receivePackServiceTest(t, f.requests)
	require.NoError(t, r.err)
	require.Equal(t, "POST", r.method)
	require.Equal(t, "/sample/v1/check", r.path)
	require.Equal(t, strings.TrimPrefix(f.server.URL, "https://"), r.host)
	require.Equal(t, packServiceTestBody, r.body)
	require.Equal(t, []string{packServiceTestOrg}, r.headers.Values("X-Yabanin-Org-Id"))
	require.Equal(t, []string{"Bearer sample-token"}, r.headers.Values("Authorization"))
	require.Equal(t, []string{"application/json"}, r.headers.Values("Content-Type"))
	require.Empty(t, r.headers.Values("Accept-Encoding"))
	require.EqualValues(t, 1, f.count.Load())
}

func TestPackServiceNoTenantHeaderOrCachedReply(t *testing.T) {
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	runtime := f.transport(t, true)
	req := packServiceTestPrepare(t, f.binding())
	for range 2 {
		got := sendPackServiceTransportFixture(t.Context(), runtime, req, packServiceTestCredential, packServiceTestValidate)
		require.Equal(t, packServiceSucceeded, got.state)
		r := receivePackServiceTest(t, f.requests)
		require.Empty(t, r.headers.Values("X-Yabanin-Org-Id"))
	}
	require.EqualValues(t, 2, f.count.Load())
	require.EqualValues(t, 2, f.conns.Load())
}

func TestPackServiceRequestOverCap(t *testing.T) {
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	req, err := preparePackServiceRequest(f.binding(), []byte(`{"text":"é X78"}`))
	require.ErrorIs(t, err, errPackServiceRequestCap)
	require.Nil(t, req)
	require.Zero(t, f.conns.Load())
}

func TestPackServiceForbiddenListener(t *testing.T) {
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	got := sendPackServiceTransportFixture(t.Context(), f.transport(t, false), packServiceTestPrepare(t, f.binding()), packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, got, packServiceRefused, ssrf.ErrReservedTarget)
	require.Zero(t, f.conns.Load())
	require.Zero(t, f.count.Load())
}

// The list is a startup snapshot: a transport keeps the origins it was built with,
// and a transport built once an entry was removed refuses that origin at the dial.
func TestPackServiceListedOriginSnapshot(t *testing.T) {
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	req := packServiceTestPrepare(t, f.binding())
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", f.server.URL)
	listed, err := (config.Gateway{}).PackServiceAllowedOrigins()
	require.NoError(t, err)
	runtime := f.transportWith(listed)
	got := sendPackServiceTransportFixture(t.Context(), runtime, req, packServiceTestCredential, packServiceTestValidate)
	require.Equal(t, packServiceSucceeded, got.state)
	require.EqualValues(t, 1, f.count.Load())

	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", "")
	got = sendPackServiceTransportFixture(t.Context(), runtime, req, packServiceTestCredential, packServiceTestValidate)
	require.Equal(t, packServiceSucceeded, got.state, "a built transport never re-reads the list")
	removed, err := (config.Gateway{}).PackServiceAllowedOrigins()
	require.NoError(t, err)
	got = sendPackServiceTransportFixture(t.Context(), f.transportWith(removed), req, packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, got, packServiceRefused, ssrf.ErrReservedTarget)
	// Another port of the same host is not the listed origin.
	t.Setenv("YABANIN_PACK_SERVICE_ALLOWED_ORIGINS", "https://127.0.0.1:1")
	other, err := (config.Gateway{}).PackServiceAllowedOrigins()
	require.NoError(t, err)
	got = sendPackServiceTransportFixture(t.Context(), f.transportWith(other), req, packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, got, packServiceRefused, ssrf.ErrReservedTarget)
	require.EqualValues(t, 2, f.conns.Load())
	require.EqualValues(t, 2, f.count.Load())
}

func TestPackServiceListedNameKeepsGuard(t *testing.T) {
	packServiceSeedListedNameKeepsGuard(t, "")
}

func TestPackServiceNoEnvironmentProxy(t *testing.T) {
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	t.Setenv("HTTPS_PROXY", f.server.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	u, err := url.Parse(f.server.URL)
	require.NoError(t, err)
	allow, err := ssrf.NewAllowListTrustingExactPins([]string{u.Hostname()})
	require.NoError(t, err)
	runtime := f.transport(t, false)
	runtime.http.DialContext = ssrf.NewGuardedDialer(ssrf.DialerOptions{
		TrustedExactHosts: allow.TrustsExactPin,
		Lookup: func(context.Context, string) ([]net.IP, error) {
			return []net.IP{net.ParseIP(u.Hostname())}, nil
		},
	})
	b := f.binding()
	b.Origin = "https://service.example.test"
	got := sendPackServiceTransportFixture(t.Context(), runtime, packServiceTestPrepare(t, b), packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, got, packServiceRefused, ssrf.ErrReservedTarget)
	require.Zero(t, f.conns.Load())
}

func TestPackServiceRedirect(t *testing.T) {
	other := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	f := newPackServiceFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", other.server.URL+"/other")
		w.WriteHeader(http.StatusSeeOther)
	})
	got := sendPackServiceTransportFixture(t.Context(), f.transport(t, true), packServiceTestPrepare(t, f.binding()), packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, got, packServiceAttemptFailed, errPackServiceStatus)
	require.EqualValues(t, 1, f.count.Load())
	require.Zero(t, other.conns.Load())
	require.Zero(t, other.count.Load())
}

func TestPackServiceReplyCaps(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		state      packServiceState
		err        error
	}{
		{"exact", `{"ok":1}`, packServiceSucceeded, nil},
		{"one over", `{"ok":10}`, packServiceAttemptFailed, errPackServiceReplyCap},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPackServiceFixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.(http.Flusher).Flush()
				packServiceTestReply(tc.body)(w, r)
			})
			got := sendPackServiceTransportFixture(t.Context(), f.transport(t, true), packServiceTestPrepare(t, f.binding()), packServiceTestCredential, packServiceTestValidate)
			require.Equal(t, tc.state, got.state)
			require.ErrorIs(t, got.err, tc.err)
			if tc.err == nil {
				require.Equal(t, tc.body, string(got.reply))
			} else {
				require.Nil(t, got.reply)
			}
			require.EqualValues(t, 1, f.count.Load())
		})
	}
}

func TestPackServiceCredentialFailure(t *testing.T) {
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	credential := func() (string, error) { return "", errors.New("synthetic private detail") }
	got := sendPackServiceTransportFixture(t.Context(), f.transport(t, true), packServiceTestPrepare(t, f.binding()), credential, packServiceTestValidate)
	requirePackServiceFailure(t, got, packServiceRefused, errPackServiceCredential)
	require.NotContains(t, got.err.Error(), "synthetic private detail")
	require.Zero(t, f.conns.Load())
	require.Zero(t, f.count.Load())
}

func TestPackServiceCredentialDeadline(t *testing.T) {
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	b := f.binding()
	b.Deadline = 500 * time.Millisecond
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	credential := func() (string, error) {
		close(started)
		<-release
		return "sample-token", nil
	}
	runtime := f.transport(t, true)
	req := packServiceTestPrepare(t, b)
	got := sendPackServiceTransportFixture(t.Context(), runtime, req, credential, packServiceTestValidate)
	requirePackServiceFailure(t, got, packServiceRefused, context.DeadlineExceeded)
	receivePackServiceTest(t, started)
	got = sendPackServiceTransportFixture(t.Context(), runtime, req, packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, got, packServiceRefused, errPackServiceSaturated)
	require.Zero(t, f.conns.Load())
}

func TestPackServiceTimeout(t *testing.T) {
	canceled, release, replied := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f := newPackServiceFixture(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-t.Context().Done():
			return
		}
		select {
		case <-release:
			packServiceTestReply(`{"ok":1}`)(w, r)
			close(replied)
		case <-t.Context().Done():
		}
	})
	b := f.binding()
	b.Deadline = 500 * time.Millisecond
	got := sendPackServiceTransportFixture(t.Context(), f.transport(t, true), packServiceTestPrepare(t, b), packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, got, packServiceAttemptFailed, context.DeadlineExceeded)
	receivePackServiceTest(t, f.requests)
	receivePackServiceTest(t, canceled)
	close(release)
	receivePackServiceTest(t, replied)
	require.EqualValues(t, 1, f.count.Load())
}

func TestPackServiceReplyReadDeadline(t *testing.T) {
	flushed, canceled := make(chan struct{}), make(chan struct{})
	f := newPackServiceFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"ok":`)
		w.(http.Flusher).Flush()
		close(flushed)
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-t.Context().Done():
		}
	})
	b := f.binding()
	b.Deadline = 500 * time.Millisecond
	var validated atomic.Bool
	validate := func(context.Context, []byte) (packServiceMatch, error) {
		validated.Store(true)
		return packServiceMatchNone, nil
	}
	got := sendPackServiceTransportFixture(t.Context(), f.transport(t, true), packServiceTestPrepare(t, b), packServiceTestCredential, validate)
	requirePackServiceFailure(t, got, packServiceAttemptFailed, context.DeadlineExceeded)
	receivePackServiceTest(t, flushed)
	receivePackServiceTest(t, canceled)
	require.False(t, validated.Load())
	require.EqualValues(t, 1, f.count.Load())
}

func TestPackServiceSaturatedSlot(t *testing.T) {
	release := make(chan struct{})
	f := newPackServiceFixture(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
			packServiceTestReply(`{"ok":1}`)(w, r)
		case <-r.Context().Done():
		}
	})
	runtime := f.transport(t, true)
	b := f.binding()
	first, second := packServiceTestPrepare(t, b), packServiceTestPrepare(t, b)
	done := make(chan packServiceOutcome, 1)
	go func() {
		done <- sendPackServiceTransportFixture(t.Context(), runtime, first, packServiceTestCredential, packServiceTestValidate)
	}()
	receivePackServiceTest(t, f.requests)
	got := sendPackServiceTransportFixture(t.Context(), runtime, second, packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, got, packServiceRefused, errPackServiceSaturated)
	require.EqualValues(t, 1, f.count.Load())
	close(release)
	require.Equal(t, packServiceSucceeded, receivePackServiceTest(t, done).state)
	got = sendPackServiceTransportFixture(t.Context(), runtime, second, packServiceTestCredential, packServiceTestValidate)
	require.Equal(t, packServiceSucceeded, got.state)
	require.EqualValues(t, 2, f.count.Load())
}

func TestPackServiceNoCrossRequestSingleflight(t *testing.T) {
	release := make(chan struct{})
	f := newPackServiceFixture(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
			packServiceTestReply(`{"ok":1}`)(w, r)
		case <-r.Context().Done():
		}
	})
	b := f.binding()
	b.MaxInFlight = 2
	runtime := f.transport(t, true)
	req := packServiceTestPrepare(t, b)
	done := make(chan packServiceOutcome, 2)
	for range 2 {
		go func() {
			done <- sendPackServiceTransportFixture(t.Context(), runtime, req, packServiceTestCredential, packServiceTestValidate)
		}()
	}
	for range 2 {
		require.Equal(t, packServiceTestBody, receivePackServiceTest(t, f.requests).body)
	}
	close(release)
	for range 2 {
		require.Equal(t, packServiceSucceeded, receivePackServiceTest(t, done).state)
	}
	require.EqualValues(t, 2, f.count.Load())
}

func TestPackServiceValidationDeadline(t *testing.T) {
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	b := f.binding()
	b.Deadline = 500 * time.Millisecond
	entered := make(chan context.Context, 1)
	release := make(chan struct{})
	defer close(release)
	validate := func(ctx context.Context, _ []byte) (packServiceMatch, error) {
		entered <- ctx
		<-release
		return packServiceMatchNone, nil
	}
	runtime := f.transport(t, true)
	req := packServiceTestPrepare(t, b)
	got := sendPackServiceTransportFixture(t.Context(), runtime, req, packServiceTestCredential, validate)
	requirePackServiceFailure(t, got, packServiceAttemptFailed, context.DeadlineExceeded)
	require.ErrorIs(t, receivePackServiceTest(t, entered).Err(), context.DeadlineExceeded)
	got = sendPackServiceTransportFixture(t.Context(), runtime, req, packServiceTestCredential, packServiceTestValidate)
	requirePackServiceFailure(t, got, packServiceRefused, errPackServiceSaturated)
	require.EqualValues(t, 1, f.count.Load())
}

func TestPackServiceValidationRejectsReply(t *testing.T) {
	f := newPackServiceFixture(t, packServiceTestReply(`{"ok":1}`))
	seen := make(chan string, 1)
	validate := func(_ context.Context, reply []byte) (packServiceMatch, error) {
		seen <- string(reply)
		return 0, errors.New("synthetic reply detail")
	}
	got := sendPackServiceTransportFixture(t.Context(), f.transport(t, true), packServiceTestPrepare(t, f.binding()), packServiceTestCredential, validate)
	requirePackServiceFailure(t, got, packServiceAttemptFailed, errPackServiceValidation)
	require.NotContains(t, got.err.Error(), "synthetic reply detail")
	require.Equal(t, `{"ok":1}`, receivePackServiceTest(t, seen))
	require.EqualValues(t, 1, f.count.Load())
}
