package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/reireirei/yabanin/pkg/budget"
	apierrors "github.com/reireirei/yabanin/pkg/errors"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/reireirei/yabanin/pkg/resolver"
)

// fuzzSeedAudioSpeechPipeline drives the /v1/audio/speech pipeline (critical-go
// seed task): the fuzzed text rides the regular happy-path body (pick 0 and
// unknown picks), while every input-independent contract of
// audio_speech.go is pinned by a frozen seed case dispatched through
// fuzzAudioSpeechPins below (seed coverage counts only work executed on the
// fuzz path). All pins are deterministic: loopback upstreams, scripted
// fakes, no sleeps, no skipped cases.
//
//	pick  1 — unit-priced settlement (T02) with a multi-rune input,
//	pick  2 — empty upstream Content-Type → octet-stream fallback,
//	pick  3 — body read failure over a dead context (N3 silent return),
//	pick  4 — request body past the gateway cap → 413,
//	pick  5 — generic body read failure with a live context → 400,
//	pick  6 — malformed JSON → 400,
//	pick  7 — "stream":true refused pre-admission (M5/D5),
//	pick  8 — Accept: text/event-stream refused pre-admission,
//	pick  9 — missing model/input/voice refusals,
//	pick 10 — model-whitelist denial (admission !ok),
//	pick 11 — non-openai-compat provider refused after admission,
//	pick 12 — nil upstream pool refused (502),
//	pick 13 — enforce-mode reservation denial (unpriced model),
//	pick 14 — tenantless request fails the durable start (503, zero provider arrivals),
//	pick 15 — pool refuses the upstream URL (502 pre-dispatch),
//	pick 16 — empty per-model API key falls back to the gateway key,
//	pick 17 — upstream unreachable at Do → 502 upstream_error finalize,
//	pick 18 — upstream aborts mid-body → paid-body 502,
//	pick 19 — non-200 upstream statuses map through readMediaResponse,
//	pick 20 — oversized media payload (direct readMediaResponse probe),
//	pick 21 — read failure over a dead context + mediaTermination arms,
//	pick 22 — terminal-facts commit failure withholds the success bytes,
//	pick 23 — client gone after the paid dispatch (N3 finisher probe),
//	pick 24 — empty provider defaults to openai through the real pipeline,
//	pick 25 — audioUsage parse arms (direct probe),
//	pick 26 — writeAudioBodyError sentinel arms (direct probe).
func fuzzSeedAudioSpeechPipeline(f *fuzzSeedRegistrar) {
	// Regular happy-path seeds: the fuzzed text must stay distinguishable
	// on the wire and survive JSON escaping.
	f.Add(uint8(0), "hello")
	f.Add(uint8(0), "fuzz seed two ✓")
	f.Add(uint8(0), strings.Repeat("abc", 64))
	// Frozen pins, one seed per input-independent contract.
	f.Add(uint8(1), "héllo wörld")
	for pick := uint8(2); pick <= uint8(26); pick++ {
		f.Add(pick, "")
	}

	f.Fuzz(func(t *testing.T, pick uint8, in string) {
		t.Helper()
		if pin, ok := fuzzAudioSpeechPins[pick]; ok {
			pin(t, in)
			return
		}
		fuzzAudioSpeechForwarded(t, in)
	})
}

// fuzzAudioSpeechPins dispatches the frozen input-independent pins; pick 0
// and every unknown pick run the regular happy-path body.
var fuzzAudioSpeechPins = map[uint8]func(*testing.T, string){
	1:  fuzzAudioSpeechUnitPriced,
	2:  fuzzAudioSpeechOctetStream,
	3:  fuzzAudioSpeechBodyGone,
	4:  fuzzAudioSpeechMaxBytes,
	5:  fuzzAudioSpeechBodyError,
	6:  fuzzAudioSpeechMalformedJSON,
	7:  fuzzAudioSpeechStreamFlag,
	8:  fuzzAudioSpeechAcceptSSE,
	9:  fuzzAudioSpeechMissingFields,
	10: fuzzAudioSpeechWhitelistDeny,
	11: fuzzAudioSpeechForeignProvider,
	12: fuzzAudioSpeechPoolNil,
	13: fuzzAudioSpeechReserveDeny,
	14: fuzzAudioSpeechTenantlessStart,
	15: fuzzAudioSpeechPoolGetFail,
	16: fuzzAudioSpeechKeyFallback,
	17: fuzzAudioSpeechDoError,
	18: fuzzAudioSpeechMidBodyAbort,
	19: fuzzAudioSpeechUpstreamStatus,
	20: fuzzAudioSpeechReadOverrun,
	21: fuzzAudioSpeechReadCanceled,
	22: fuzzAudioSpeechFactsFailure,
	23: fuzzAudioSpeechFinishGone,
	24: fuzzAudioSpeechProviderDefault,
	25: fuzzAudioUsageArms,
	26: fuzzAudioBodyErrorSentinels,
}

// errFuzzAudioBody is the scripted read failure for the body-reader pins.
var errFuzzAudioBody = errors.New("fuzz: wire reset mid-body")

// fuzzAudioErrBody is a request body whose reads fail with a scripted error.
type fuzzAudioErrBody struct{ err error }

func (b fuzzAudioErrBody) Read([]byte) (int, error) { return 0, b.err }

func (fuzzAudioErrBody) Close() error { return nil }

// fuzzAudioSpeechForwarded executes the regular happy-path body: the fuzzed
// text is JSON-marshaled as the speech input, forwarded upstream under the
// canonical model, and returned byte-identical with the upstream Content-
// Type while the accounting event settles with zero tokens, usage source
// "none" and the no_usage cost status (D2), and one admitted invocation
// commits its terminal facts.
func fuzzAudioSpeechForwarded(t *testing.T, in string) {
	t.Helper()
	text := "speech: " + strings.ToValidUTF8(in, "\uFFFD")
	audio := []byte("fuzz-speech-audio")
	server, hits := fuzzAudioSpeechUpstream(t, "audio/mpeg", audio, func(r *http.Request, raw []byte) {
		if r.URL.Path != "/v1/audio/speech" {
			t.Errorf("upstream path %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer up-key" {
			t.Errorf("upstream auth %q", got)
		}
		fuzzAudioForwarded(t, raw, text)
	})
	gw := newAudioGateway(t, audioTestModel(server.URL))
	var ev *eventpub.Event
	gw.eventNote = func(e *eventpub.Event) { ev = e }

	rec := fuzzAudioSpeechPostBody(t, gw, text)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), audio) {
		t.Fatalf("audio passthrough mismatch: %q", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "audio/mpeg" {
		t.Fatalf("content type %q", got)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream calls %d", hits.Load())
	}
	fuzzAudioCompletedEvent(t, ev, 0, "no_usage")
	store := gw.invocations.(*fakeInvocationStore)
	if len(store.admitted) != 1 || len(store.facts) != 1 {
		t.Fatalf("durable traces admitted=%d facts=%d", len(store.admitted), len(store.facts))
	}
}

// fuzzAudioSpeechUnitPriced pins the T02 settlement: an operator unit
// catalog pricing tts-1 per character lifts the no_usage base status to
// priced and the cost is rate × unicode input characters.
func fuzzAudioSpeechUnitPriced(t *testing.T, in string) {
	t.Helper()
	text := "paid: " + strings.ToValidUTF8(in, "\uFFFD")
	want := fixtureSpeechRate * float64(utf8.RuneCountInString(text))
	audio := []byte("priced-audio")
	server, hits := fuzzAudioSpeechUpstream(t, "audio/mpeg", audio, nil)
	gw := newAudioGateway(t, audioTestModel(server.URL))
	gw.unitPricer = operatorUnitsForTest(t)
	var ev *eventpub.Event
	gw.eventNote = func(e *eventpub.Event) { ev = e }

	rec := fuzzAudioSpeechPostBody(t, gw, text)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), audio) {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	fuzzAudioCompletedEvent(t, ev, want, "priced")
	if hits.Load() != 1 {
		t.Fatalf("upstream calls %d", hits.Load())
	}
}

// fuzzAudioSpeechOctetStream pins the Content-Type fallback of
// finishAudioSpeech directly: an upstream reply without a Content-Type
// header is served as application/octet-stream (a live httptest upstream
// would sniff one, so the empty-header arm is probed directly).
func fuzzAudioSpeechOctetStream(t *testing.T, _ string) {
	t.Helper()
	audio := []byte("raw-audio")
	gw := &gateway{log: fuzzDiscardLogger()}
	var ev *eventpub.Event
	gw.eventNote = func(e *eventpub.Event) { ev = e }
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("")),
	}

	rec := httptest.NewRecorder()
	gw.finishAudioSpeech(context.Background(), rec, fuzzDiscardLogger(), fuzzAudioAdmitted(),
		"openai", "http://upstream-octet.invalid", resp, time.Now(), "octet", audio)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), audio) {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("content type %q", got)
	}
	fuzzAudioAssertGoneEvent(t, ev)
}

// fuzzAudioSpeechBodyGone pins the N3 arm of readSpeechRequest: a body read
// failure over a dead request context writes nothing at all (the response
// target is gone) and never reaches admission or the upstream.
func fuzzAudioSpeechBodyGone(t *testing.T, _ string) {
	t.Helper()
	server, hits := fuzzAudioSpeechUpstream(t, "audio/mpeg", []byte("x"), nil)
	gw := newAudioGateway(t, audioTestModel(server.URL))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	req := fuzzAudioSpeechReq(t, ctx, fuzzAudioErrBody{err: errFuzzAudioBody}, "")
	rec := fuzzAudioServe(gw, req)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("N3 body-gone wrote status %d body %q", rec.Code, rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream calls %d", hits.Load())
	}
}

// fuzzAudioSpeechMaxBytes pins the gateway cap arm of writeAudioBodyError: a
// body past the MaxBytesReader limit answers 413 request body too large.
func fuzzAudioSpeechMaxBytes(t *testing.T, _ string) {
	t.Helper()
	gw := fuzzAudioRefusalGateway(t)
	req := fuzzAudioSpeechReq(t, context.Background(),
		strings.NewReader(`{"model":"tts","input":"hi","voice":"alloy"}`), "")
	rec := httptest.NewRecorder()
	req.Body = http.MaxBytesReader(rec, req.Body, 10)
	gw.audioSpeech(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge || errorType(t, rec) != apierrors.ErrorCodeInvalidRequest {
		t.Fatalf("max-bytes status %d body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "request body too large") {
		t.Fatalf("413 body %s", rec.Body.String())
	}
}

// fuzzAudioSpeechBodyError pins the else arm of writeAudioBodyError: a
// generic body read failure with a live context answers the 400 envelope.
func fuzzAudioSpeechBodyError(t *testing.T, _ string) {
	t.Helper()
	gw := fuzzAudioRefusalGateway(t)
	req := fuzzAudioSpeechReq(t, context.Background(), fuzzAudioErrBody{err: errFuzzAudioBody}, "")
	rec := fuzzAudioServe(gw, req)

	if rec.Code != http.StatusBadRequest || errorType(t, rec) != apierrors.ErrorCodeInvalidRequest {
		t.Fatalf("body-error status %d body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "request body too large or malformed") {
		t.Fatalf("400 body %s", rec.Body.String())
	}
}

// fuzzAudioSpeechMalformedJSON pins the decode refusal of readSpeechRequest.
func fuzzAudioSpeechMalformedJSON(t *testing.T, _ string) {
	t.Helper()
	rec := postAudioSpeech(t, fuzzAudioRefusalGateway(t), `{"model":`, "")
	if rec.Code != http.StatusBadRequest || errorType(t, rec) != apierrors.ErrorCodeInvalidRequest {
		t.Fatalf("malformed status %d body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "malformed JSON") {
		t.Fatalf("400 body %s", rec.Body.String())
	}
}

// fuzzAudioSpeechStreamFlag pins the M5/D5 refusal: SSE audio is outside the
// v1 subset and is rejected before any admission or upstream work.
func fuzzAudioSpeechStreamFlag(t *testing.T, _ string) {
	t.Helper()
	body := `{"model":"tts","input":"hi","voice":"alloy","stream":true}`
	rec := postAudioSpeech(t, fuzzAudioRefusalGateway(t), body, "")
	fuzzAudioAssertUnsupported(t, rec)
}

// fuzzAudioSpeechAcceptSSE pins the Accept-header arm of the same M5/D5
// refusal (audioWantsEventStream true → 400 unsupported_feature).
func fuzzAudioSpeechAcceptSSE(t *testing.T, _ string) {
	t.Helper()
	rec := postAudioSpeech(t, fuzzAudioRefusalGateway(t),
		`{"model":"tts","input":"hi","voice":"alloy"}`, "text/event-stream")
	fuzzAudioAssertUnsupported(t, rec)
}

// fuzzAudioSpeechMissingFields pins the three field validations of
// readSpeechRequest in order: model, then input, then voice.
func fuzzAudioSpeechMissingFields(t *testing.T, _ string) {
	t.Helper()
	for _, tc := range []struct{ body, want string }{
		{`{"input":"hi","voice":"alloy"}`, "model is required"},
		{`{"model":"tts","voice":"alloy"}`, "input is required"},
		{`{"model":"tts","input":"hi"}`, "voice is required"},
	} {
		rec := postAudioSpeech(t, fuzzAudioRefusalGateway(t), tc.body, "")
		if rec.Code != http.StatusBadRequest || errorType(t, rec) != apierrors.ErrorCodeInvalidRequest {
			t.Fatalf("%s: status %d body %s", tc.want, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("%s: body %s", tc.want, rec.Body.String())
		}
	}
}

// fuzzAudioSpeechWhitelistDeny pins the admission !ok early return: a model
// the API key may not use answers 403 permission_denied with zero durable
// and zero provider traces.
func fuzzAudioSpeechWhitelistDeny(t *testing.T, _ string) {
	t.Helper()
	gw := fuzzAudioRefusalGateway(t)
	gw.wl = fakeAccess{allowed: false}
	rec := fuzzAudioSpeechPostBody(t, gw, "hi")
	if rec.Code != http.StatusForbidden || errorType(t, rec) != apierrors.ErrorCodePermissionDenied {
		t.Fatalf("whitelist status %d body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "not allowed for this API key") {
		t.Fatalf("403 body %s", rec.Body.String())
	}
	store := gw.invocations.(*fakeInvocationStore)
	if len(store.admitted) != 0 {
		t.Fatalf("a refused request must leave no durable trace: %d", len(store.admitted))
	}
}

// fuzzAudioSpeechForeignProvider pins the route guard: a provider outside
// the OpenAI-compat set is refused after admission with the endpoint-derived
// code and zero upstream arrivals.
func fuzzAudioSpeechForeignProvider(t *testing.T, _ string) {
	t.Helper()
	info := audioTestModel("http://127.0.0.1:9")
	info.Provider = "anthropic"
	rec := postAudioSpeech(t, newAudioGateway(t, info), fuzzAudioSpeechValidBody(), "")
	if rec.Code != http.StatusBadRequest || errorType(t, rec) != apierrors.ErrorCodeInvalidRequest {
		t.Fatalf("foreign provider status %d body %s", rec.Code, rec.Body.String())
	}
	if got := fuzzAudioErrCode(t, rec); got != "speech_not_supported_for_provider" {
		t.Fatalf("foreign provider code %q", got)
	}
	if !strings.Contains(rec.Body.String(), "speech is not supported for this provider") {
		t.Fatalf("400 body %s", rec.Body.String())
	}
}

// fuzzAudioSpeechPoolNil pins the second route guard arm: an unwired pool
// answers 502 after admission.
func fuzzAudioSpeechPoolNil(t *testing.T, _ string) {
	t.Helper()
	gw := fuzzAudioRefusalGateway(t)
	gw.pool = nil
	rec := fuzzAudioSpeechPostBody(t, gw, "hi")
	if rec.Code != http.StatusBadGateway || errorType(t, rec) != apierrors.ErrorCodeAPI {
		t.Fatalf("pool-nil status %d body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "upstream is not configured") {
		t.Fatalf("502 body %s", rec.Body.String())
	}
}

// fuzzAudioSpeechReserveDeny pins the reservePlannedRequest !ok early
// return: an enforce-mode controller with nothing priced refuses the
// request 403 model_unpriced before any upstream traffic or durable start.
func fuzzAudioSpeechReserveDeny(t *testing.T, _ string) {
	t.Helper()
	gw := fuzzAudioRefusalGateway(t)
	gw.admission = g4DenyAdmission()
	rec := fuzzAudioSpeechPostBody(t, gw, "hi")
	if rec.Code != http.StatusForbidden || errorType(t, rec) != apierrors.ErrorCodePermissionDenied {
		t.Fatalf("reserve status %d body %s", rec.Code, rec.Body.String())
	}
	if got := fuzzAudioErrCode(t, rec); got != "model_unpriced" {
		t.Fatalf("reserve code %q", got)
	}
	if !strings.Contains(rec.Body.String(), "model pricing unavailable") {
		t.Fatalf("403 body %s", rec.Body.String())
	}
	store := gw.invocations.(*fakeInvocationStore)
	if len(store.admitted) != 0 {
		t.Fatalf("a reserve denial must precede the durable start: %d", len(store.admitted))
	}
}

// fuzzAudioSpeechTenantlessStart pins the confirmPaidStart !ok early return:
// an org-less request fails the fail-closed durable start (no tenant
// attribution) and is answered 503 history_unavailable. The live loopback
// upstream and its hit counter prove the zero-arrival invariant: the client
// body never reaches a provider, even if a regression reordered the
// tenant-identity check after the dispatch.
func fuzzAudioSpeechTenantlessStart(t *testing.T, _ string) {
	t.Helper()
	server, hits := fuzzAudioSpeechUpstream(t, "audio/mpeg", []byte("never-audio"), nil)
	gw := newAudioGateway(t, audioTestModel(server.URL))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost,
		"/v1/audio/speech", strings.NewReader(fuzzAudioSpeechValidBody()))
	req.Header.Set("Content-Type", "application/json") // no identity headers
	rec := fuzzAudioServe(gw, req)

	if rec.Code != http.StatusServiceUnavailable || errorType(t, rec) != apierrors.ErrorCodeServiceUnavailable {
		t.Fatalf("tenantless status %d body %s", rec.Code, rec.Body.String())
	}
	if got := fuzzAudioErrCode(t, rec); got != "history_unavailable" {
		t.Fatalf("tenantless code %q", got)
	}
	if !strings.Contains(rec.Body.String(), "start could not be confirmed") {
		t.Fatalf("503 body %s", rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("a tenantless request must reach zero provider arrivals: %d", hits.Load())
	}
	store := gw.invocations.(*fakeInvocationStore)
	if len(store.admitted) != 0 {
		t.Fatalf("an unwritten start must never admit: %d", len(store.admitted))
	}
}

// fuzzAudioSpeechPoolGetFail pins the mediaDispatch failure arm: a URL the
// pool refuses (non-http scheme) answers 502 before the durable start.
func fuzzAudioSpeechPoolGetFail(t *testing.T, _ string) {
	t.Helper()
	info := audioTestModel("ftp://upstream.invalid/audio")
	gw := newAudioGateway(t, info)
	rec := postAudioSpeech(t, gw, fuzzAudioSpeechValidBody(), "")
	if rec.Code != http.StatusBadGateway || errorType(t, rec) != apierrors.ErrorCodeAPI {
		t.Fatalf("pool-get status %d body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "failed to initialise upstream client") {
		t.Fatalf("502 body %s", rec.Body.String())
	}
	store := gw.invocations.(*fakeInvocationStore)
	if len(store.admitted) != 0 {
		t.Fatalf("a failed dispatch must precede the durable start: %d", len(store.admitted))
	}
}

// fuzzAudioSpeechKeyFallback pins the mediaDispatch key fallback: a model
// without a per-model upstream key dispatches under the gateway API key.
func fuzzAudioSpeechKeyFallback(t *testing.T, _ string) {
	t.Helper()
	audio := []byte("fallback-key-audio")
	server, hits := fuzzAudioSpeechUpstream(t, "audio/mpeg", audio, func(r *http.Request, _ []byte) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-key" {
			t.Errorf("upstream auth %q", got)
		}
	})
	info := audioTestModel(server.URL)
	info.UpstreamAPIKey = ""
	gw := newAudioGateway(t, info)

	rec := fuzzAudioSpeechPostBody(t, gw, "hi")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), audio) {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream calls %d", hits.Load())
	}
}

// fuzzAudioSpeechDoError pins the Do-failure arm of audioSpeech: an
// unreachable upstream answers 502 upstream request failed and finalizes the
// gate with zero success bytes.
func fuzzAudioSpeechDoError(t *testing.T, _ string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Close() // deterministic connection refused
	gw := newAudioGateway(t, audioTestModel(server.URL))
	rec := fuzzAudioSpeechPostBody(t, gw, "hi")
	if rec.Code != http.StatusBadGateway || errorType(t, rec) != apierrors.ErrorCodeAPI {
		t.Fatalf("do-error status %d body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "upstream request failed") {
		t.Fatalf("502 body %s", rec.Body.String())
	}
}

// fuzzAudioSpeechMidBodyAbort pins the read-failure arm of readMediaResponse
// through the real pipeline: an upstream that aborts mid-body is answered
// with the paid-body 502 (never a fabricated success), X-Should-Retry false.
func fuzzAudioSpeechMidBodyAbort(t *testing.T, _ string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush() // put the success prefix on the wire before the abort
		}
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(server.Close)
	gw := newAudioGateway(t, audioTestModel(server.URL))

	rec := fuzzAudioSpeechPostBody(t, gw, "abort")
	if rec.Code != http.StatusBadGateway || errorType(t, rec) != apierrors.ErrorCodeAPI {
		t.Fatalf("abort status %d body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "failed to read upstream response") {
		t.Fatalf("502 body %s", rec.Body.String())
	}
	if got := rec.Header().Get("X-Should-Retry"); got != "false" {
		t.Fatalf("paid body error must forbid a retry: %q", got)
	}
}

// fuzzAudioSpeechUpstreamStatus pins the non-200 arm of readMediaResponse
// through the real pipeline: upstream statuses map through MapUpstreamStatus
// into the gateway envelope with the fixed message.
func fuzzAudioSpeechUpstreamStatus(t *testing.T, _ string) {
	t.Helper()
	for _, tc := range []struct {
		up       int
		want     int
		wantType string
	}{
		{http.StatusBadRequest, http.StatusBadRequest, apierrors.ErrorCodeInvalidRequest},
		{http.StatusForbidden, http.StatusForbidden, apierrors.ErrorCodePermissionDenied},
		{http.StatusServiceUnavailable, http.StatusBadGateway, apierrors.ErrorCodeAPI},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.up)
			_, _ = w.Write([]byte("nope"))
		}))
		t.Cleanup(server.Close)
		gw := newAudioGateway(t, audioTestModel(server.URL))
		rec := fuzzAudioSpeechPostBody(t, gw, "status")
		if rec.Code != tc.want || errorType(t, rec) != tc.wantType {
			t.Fatalf("upstream %d: status %d body %s", tc.up, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "upstream request failed") {
			t.Fatalf("upstream %d: body %s", tc.up, rec.Body.String())
		}
	}
}

// fuzzAudioSpeechReadOverrun pins the size arm of readMediaResponse
// directly: one payload byte past the limit refuses the whole reply with
// the oversized message and X-Should-Retry false — never a truncation.
func fuzzAudioSpeechReadOverrun(t *testing.T, _ string) {
	t.Helper()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("0123456789AB")),
	}
	rec := httptest.NewRecorder()
	audio, ok := readMediaResponse(rec, context.Background(), nil, resp, 10,
		"upstream response exceeds the audio size limit")
	if ok || audio != nil {
		t.Fatalf("oversized payload returned ok=%v audio=%q", ok, audio)
	}
	if rec.Code != http.StatusBadGateway ||
		rec.Header().Get("X-Should-Retry") != "false" ||
		!strings.Contains(rec.Body.String(), "upstream response exceeds the audio size limit") {
		t.Fatalf("oversize status %d body %s", rec.Code, rec.Body.String())
	}
}

// fuzzAudioSpeechReadCanceled pins the dead-context classification of the
// media failures: a read failure over a canceled context still answers the
// paid-body 502, and mediaTermination reports client cancel for the dead
// context and upstream error for a live one.
func fuzzAudioSpeechReadCanceled(t *testing.T, _ string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       fuzzAudioErrBody{err: errFuzzAudioBody},
	}
	rec := httptest.NewRecorder()
	audio, ok := readMediaResponse(rec, ctx, nil, resp, audioResponseLimit, "oversized")
	if ok || audio != nil {
		t.Fatalf("failed read returned ok=%v audio=%q", ok, audio)
	}
	if rec.Code != http.StatusBadGateway ||
		!strings.Contains(rec.Body.String(), "failed to read upstream response") {
		t.Fatalf("read-error status %d body %s", rec.Code, rec.Body.String())
	}
	if got := mediaTermination(ctx); got != budget.TerminationClientCancel {
		t.Fatalf("mediaTermination(canceled) = %v", got)
	}
	if got := mediaTermination(context.Background()); got != budget.TerminationUpstreamErr {
		t.Fatalf("mediaTermination(live) = %v", got)
	}
}

// fuzzAudioSpeechFactsFailure pins the ferr arm of finishAudioSpeech: when
// the terminal facts commit fails after the paid dispatch, the client must
// not see the upstream body as a payable success — the 500 accounting
// envelope answers instead, the event is observed but withheld, and the
// reconciler owns the admitted row.
func fuzzAudioSpeechFactsFailure(t *testing.T, _ string) {
	t.Helper()
	audio := []byte("never-sent-audio")
	server, _ := fuzzAudioSpeechUpstream(t, "audio/mpeg", audio, nil)
	gw := newAudioGateway(t, audioTestModel(server.URL))
	store := gw.invocations.(*fakeInvocationStore)
	store.factsErr = errors.New("fuzz: terminal facts unavailable")
	var ev *eventpub.Event
	gw.eventNote = func(e *eventpub.Event) { ev = e }

	rec := fuzzAudioSpeechPostBody(t, gw, "lost")
	fuzzAudioAssertAccountingEnvelope(t, rec, audio)
	if store.factsCalls != 1 || len(store.facts) != 0 {
		t.Fatalf("facts calls=%d committed=%d, want one failed commit", store.factsCalls, len(store.facts))
	}
	if ev == nil || ev.StatusCode != http.StatusOK || ev.CostStatus != "no_usage" {
		t.Fatalf("eventNote hook must observe the event before the commit: %+v", ev)
	}
}

// fuzzAudioAssertAccountingEnvelope asserts the 500 accounting_commit_failed
// envelope of writeTerminalAccountingFailure: retry forbidden, reconciler
// message, and the upstream audio bytes withheld.
func fuzzAudioAssertAccountingEnvelope(t *testing.T, rec *httptest.ResponseRecorder, withheld []byte) {
	t.Helper()
	if rec.Code != http.StatusInternalServerError || errorType(t, rec) != apierrors.ErrorCodeAPI {
		t.Fatalf("accounting status %d body %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Should-Retry"); got != "false" {
		t.Fatalf("accounting failure must forbid a retry: %q", got)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "accounting_commit_failed") || !strings.Contains(body, "NOT safe to retry") {
		t.Fatalf("500 body %s", body)
	}
	if bytes.Contains(rec.Body.Bytes(), withheld) {
		t.Fatal("a failed terminal commit must withhold the audio bytes")
	}
}

// fuzzAudioSpeechFinishGone pins the N3 arm of finishAudioSpeech directly:
// the provider was fully served, so a client that walked away still gets
// its usage settled durably (terminal facts ride the WithoutCancel funnel)
// while zero success bytes are written to the dead transport.
func fuzzAudioSpeechFinishGone(t *testing.T, _ string) {
	t.Helper()
	store := &fakeInvocationStore{}
	h := newTestIdentity()
	if err := h.beginPaidDispatch(context.Background(), store, invocationKindChat); err != nil {
		t.Fatalf("begin paid dispatch: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rctx := withInvocationIdentity(ctx, h)
	gw := &gateway{log: fuzzDiscardLogger(), invocations: store}
	var ev *eventpub.Event
	gw.eventNote = func(e *eventpub.Event) { ev = e }
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"audio/mpeg"}},
		Body:       io.NopCloser(strings.NewReader("")),
	}

	rec := httptest.NewRecorder()
	gw.finishAudioSpeech(rctx, rec, fuzzDiscardLogger(), fuzzAudioAdmitted(),
		"openai", "http://upstream-gone.invalid", resp, time.Now(), "héllo", []byte("never-sent"))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("N3 finish wrote status %d body %q", rec.Code, rec.Body.String())
	}
	fuzzAudioAssertGoneEvent(t, ev)
	if len(store.facts) != 1 || store.facts[0].InvocationID != h.ID() || store.facts[0].Kind != invocationKindChat {
		t.Fatalf("terminal facts committed=%d", len(store.facts))
	}
}

// fuzzAudioAssertGoneEvent asserts the observed N3 finish event: the
// provider was fully served so the settlement keeps the paid success
// semantics (usage source none, no_usage, 200 on audio.speech).
func fuzzAudioAssertGoneEvent(t *testing.T, ev *eventpub.Event) {
	t.Helper()
	if ev == nil {
		t.Fatal("no request.completed event")
	}
	if ev.StatusCode != http.StatusOK || ev.Endpoint != "audio.speech" ||
		ev.UsageSource != provider.UsageSourceNone || ev.CostStatus != "no_usage" {
		t.Fatalf("N3 finish event %+v", ev)
	}
}

// fuzzAudioSpeechProviderDefault pins providerName's default: a registry
// entry with an empty provider dispatches through the OpenAI-compat base
// provider with the per-model key intact.
func fuzzAudioSpeechProviderDefault(t *testing.T, _ string) {
	t.Helper()
	audio := []byte("defaulted-audio")
	server, hits := fuzzAudioSpeechUpstream(t, "audio/mpeg", audio, func(r *http.Request, raw []byte) {
		if got := r.Header.Get("Authorization"); got != "Bearer up-key" {
			t.Errorf("upstream auth %q", got)
		}
		fuzzAudioForwarded(t, raw, "default")
	})
	info := audioTestModel(server.URL)
	info.Provider = ""
	gw := newAudioGateway(t, info)

	rec := fuzzAudioSpeechPostBody(t, gw, "default")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), audio) {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream calls %d", hits.Load())
	}
}

// fuzzAudioUsageArms pins the audioUsage parse contract directly: no usage
// object or a malformed body maps to the empty source, a present object
// reports the provider source with prompt_tokens winning over input_tokens,
// and hostile counts (negative values, a wrapping sum) are unmeasured.
func fuzzAudioUsageArms(t *testing.T, _ string) {
	t.Helper()
	for _, tc := range []struct {
		body    string
		in, out int64
		source  string
	}{
		{"not json", 0, 0, ""},
		{`{"usage":null}`, 0, 0, ""},
		{`{"usage":{}}`, 0, 0, provider.UsageSourceProvider},
		{`{"usage":{"prompt_tokens":3,"output_tokens":5}}`, 3, 5, provider.UsageSourceProvider},
		{`{"usage":{"input_tokens":7}}`, 7, 0, provider.UsageSourceProvider},
		{`{"usage":{"prompt_tokens":1,"input_tokens":9,"output_tokens":4}}`, 1, 4, provider.UsageSourceProvider},
		{`{"usage":{"prompt_tokens":-3,"output_tokens":5}}`, 0, 0, ""},
		{`{"usage":{"input_tokens":3,"output_tokens":-5}}`, 0, 0, ""},
		{`{"usage":{"input_tokens":9223372036854775807,"output_tokens":1}}`, 0, 0, ""},
	} {
		in, out, source := audioUsage([]byte(tc.body))
		if in != tc.in || out != tc.out || source != tc.source {
			t.Fatalf("audioUsage(%s) = (%d,%d,%q), want (%d,%d,%q)",
				tc.body, in, out, source, tc.in, tc.out, tc.source)
		}
	}
}

// fuzzAudioBodyErrorSentinels pins the audio-multipart sentinel arms of
// writeAudioBodyError directly (unreachable through the speech JSON body):
// the size family answers 413, multiple files 400, anything else the
// malformed-body 400.
func fuzzAudioBodyErrorSentinels(t *testing.T, _ string) {
	t.Helper()
	for _, tc := range []struct {
		err  error
		code int
		msg  string
	}{
		{errAudioPartTooLarge, http.StatusRequestEntityTooLarge, "request body too large"},
		{errAudioFieldTooLarge, http.StatusRequestEntityTooLarge, "request body too large"},
		{errAudioMultipartPartsLimit, http.StatusRequestEntityTooLarge, "request body too large"},
		{errAudioMultipleFiles, http.StatusBadRequest, "multiple file parts are not supported"},
		{errors.New("kaboom"), http.StatusBadRequest, "request body too large or malformed"},
	} {
		rec := httptest.NewRecorder()
		writeAudioBodyError(rec, tc.err)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.msg) {
			t.Fatalf("writeAudioBodyError(%v) = %d %s", tc.err, rec.Code, rec.Body.String())
		}
	}
}

// fuzzAudioSpeechUpstream starts the canned speech upstream: it counts hits,
// hands the request and forwarded body to hook (server-goroutine safe —
// report with Errorf only), and replies with contentType and audio.
func fuzzAudioSpeechUpstream(t *testing.T, contentType string, audio []byte, hook func(*http.Request, []byte)) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if hook != nil {
			hook(r, raw)
		}
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		_, _ = w.Write(audio)
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

// fuzzAudioForwarded verifies the exact JSON payload the gateway forwarded:
// the canonical registry model (never the client alias) and the input text.
func fuzzAudioForwarded(t *testing.T, raw []byte, wantInput string) {
	t.Helper()
	var forwarded struct {
		Model string `json:"model"`
		Input string `json:"input"`
		Voice string `json:"voice"`
	}
	if err := json.Unmarshal(raw, &forwarded); err != nil {
		t.Errorf("forwarded body is not JSON: %v: %s", err, raw)
		return
	}
	if forwarded.Model != "tts-1" {
		t.Errorf("forwarded model %q want tts-1", forwarded.Model)
	}
	if forwarded.Input != wantInput {
		t.Errorf("forwarded input %q want %q", forwarded.Input, wantInput)
	}
	if forwarded.Voice != "alloy" {
		t.Errorf("forwarded voice %q want alloy", forwarded.Voice)
	}
}

// fuzzAudioCompletedEvent verifies the speech settlement event: zero tokens,
// usage source "none", the exact cost and its cost status, the canonical
// model and the audio.speech endpoint.
func fuzzAudioCompletedEvent(t *testing.T, ev *eventpub.Event, wantCost float64, wantStatus string) {
	t.Helper()
	if ev == nil {
		t.Fatal("no request.completed event")
	}
	if ev.EventType != "request.completed" || ev.Endpoint != "audio.speech" || ev.ModelRequested != "tts" {
		t.Fatalf("event type/endpoint/requested: %+v", ev)
	}
	if ev.UsageSource != provider.UsageSourceNone || ev.CostStatus != wantStatus || ev.EstimatedCostUSD != wantCost {
		t.Fatalf("event usage/cost: %+v", ev)
	}
	fuzzAudioCompletedCore(t, ev)
}

// fuzzAudioCompletedCore asserts the settled counters of the speech event:
// audio usage never reports token counts, the reply was a 200 and the
// canonical registry model won.
func fuzzAudioCompletedCore(t *testing.T, ev *eventpub.Event) {
	t.Helper()
	if ev.TokensIn != 0 || ev.TokensOut != 0 || ev.StatusCode != http.StatusOK || ev.ModelUsed != "tts-1" {
		t.Fatalf("event tokens/status/model: %+v", ev)
	}
}

// fuzzAudioSpeechPostBody marshals the speech probe for input and posts it
// with the golden identity.
func fuzzAudioSpeechPostBody(t *testing.T, gw *gateway, input string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(speechRequest{Model: "tts", Input: input, Voice: "alloy"})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	return postAudioSpeech(t, gw, string(body), "")
}

// fuzzAudioSpeechValidBody is the canonical valid speech body.
func fuzzAudioSpeechValidBody() string {
	return `{"model":"tts","input":"hi","voice":"alloy"}`
}

// fuzzAudioSpeechReq builds a handler-direct speech request with the golden
// identity over an explicit context (the refusal/teardown pins).
func fuzzAudioSpeechReq(t *testing.T, ctx context.Context, body io.Reader, accept string) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/audio/speech", body)
	req.Header.Set("Content-Type", "application/json")
	goldenIdentity(req)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	return req
}

// fuzzAudioServe runs the speech handler and returns the recorder.
func fuzzAudioServe(gw *gateway, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	gw.audioSpeech(rec, req)
	return rec
}

// fuzzAudioRefusalGateway builds a bare audio gateway whose upstream is the
// discard port: any accidental dispatch answers 502 and fails the pin
// instead of silently succeeding.
func fuzzAudioRefusalGateway(t *testing.T) *gateway {
	t.Helper()
	return newAudioGateway(t, audioTestModel("http://127.0.0.1:9"))
}

// fuzzAudioAssertUnsupported asserts the M5/D5 SSE refusal envelope.
func fuzzAudioAssertUnsupported(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusBadRequest || errorType(t, rec) != apierrors.ErrorCodeInvalidRequest {
		t.Fatalf("sse status %d body %s", rec.Code, rec.Body.String())
	}
	if got := fuzzAudioErrCode(t, rec); got != apierrors.CodeUnsupportedFeature {
		t.Fatalf("sse code %q", got)
	}
	if !strings.Contains(rec.Body.String(), "audio streaming is not supported") {
		t.Fatalf("400 body %s", rec.Body.String())
	}
}

// fuzzAudioErrCode decodes the machine code of an API error envelope.
func fuzzAudioErrCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("envelope %s: %v", rec.Body.String(), err)
	}
	return env.Error.Code
}

// fuzzAudioAdmitted is the post-admission identity of the direct finisher
// probe: its org/key ids match newTestIdentity so the terminal facts commit
// binds (the invocation holder itself rides the probe's context).
func fuzzAudioAdmitted() admitted {
	return admitted{
		Info:           resolver.ModelInfo{ModelName: "tts-1", Provider: "openai", Enabled: true},
		RequestedModel: "tts",
		OrgID:          "org-1",
		TeamID:         "team-g1",
		APIKeyID:       "7",
		SessionKeyID:   "9",
		SessionID:      "sess-1",
		RequestID:      "req-fz3",
		AgentID:        "agent-fz3",
		UserID:         "user-fz3",
	}
}
