package cli

// Fuzz seed corpus for pkg/gateway/audio_transcriptions.go (task
// CORE-P3-SEED-AUDIO-TRANSCRIPTIONS-01). One bounded target drives every
// deterministic scenario the transcription handler and its form helpers
// expose: served-path settlement variants, every pre-dispatch and
// post-payment refusal, the form-parser failure family, and direct unit
// exercises of audioFieldValue/audioFilePart/audioFormMetadata/audioRebuildForm.
//
// The mode token selects the scenario; unknown tokens skip, so live fuzzing
// stays bounded (the 64 MiB oversize and 10 MiB limit payloads only exist
// under their exact mode tokens).
//
// The five formerly-zero defensive error arms (audioFormMetadata's marshal
// fallback and audioRebuildForm's WriteField/CreatePart/io.Copy/Close error
// returns) were proven unreachable under the pinned toolchain by independent
// review and removed from production; the seed corpus now leaves zero
// statement-bearing blocks uncovered in audio_transcriptions.go. The
// handler-level rebuild failure stays reachable through the pre-existing
// audioRebuild seam and is covered by the "rebuildfail" mode.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/reireirei/yabanin/pkg/budget"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/resolver"
)

// fuzzAudioWirePart is the wire-level observation of one received multipart
// part; it deliberately does not alias the gateway's audioFormPart so the
// oracle stays independent of the production type.
type fuzzAudioWirePart struct {
	name        string
	filename    string
	contentType string
	value       string
	data        []byte
	file        bool
}

// fuzzAudioWireForm carries the parsed upstream observation (or the parse
// error) from the stub's server goroutine to the test goroutine.
type fuzzAudioWireForm struct {
	parts []fuzzAudioWirePart
	err   error
}

// field returns the first text-field value for name.
func (f *fuzzAudioWireForm) field(name string) string {
	for _, p := range f.parts {
		if !p.file && p.name == name {
			return p.value
		}
	}
	return ""
}

// filePart returns the first file part, or nil.
func (f *fuzzAudioWireForm) filePart() *fuzzAudioWirePart {
	for i := range f.parts {
		if f.parts[i].file {
			return &f.parts[i]
		}
	}
	return nil
}

// fuzzAudioReadWireForm parses the received multipart stream with the
// standard library reader — deliberately independent of audioReadForm, so
// the wire oracle cannot inherit a production parser defect.
func fuzzAudioReadWireForm(r *http.Request) *fuzzAudioWireForm {
	mr, err := r.MultipartReader()
	if err != nil {
		return &fuzzAudioWireForm{err: err}
	}
	form := &fuzzAudioWireForm{}
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return &fuzzAudioWireForm{parts: form.parts, err: err}
		}
		data, err := io.ReadAll(p)
		if err != nil {
			return &fuzzAudioWireForm{parts: form.parts, err: err}
		}
		form.parts = append(form.parts, fuzzAudioWirePart{
			name:        p.FormName(),
			filename:    p.FileName(),
			contentType: p.Header.Get("Content-Type"),
			value:       string(data),
			data:        data,
			file:        p.FileName() != "",
		})
	}
	return form
}

// fuzzAudioUpstream starts a stub transcription upstream answering every hit
// with the fixed body/Content-Type and counting hits. The parsed wire form
// (or its parse error) is handed to the test goroutine through a buffered
// channel — nothing asserts inside the server goroutine.
func fuzzAudioUpstream(t *testing.T, contentType, body string, hits *atomic.Int64) (*httptest.Server, <-chan *fuzzAudioWireForm) {
	t.Helper()
	wire := make(chan *fuzzAudioWireForm, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		form := fuzzAudioReadWireForm(r)
		select {
		case wire <- form:
		default:
		}
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server, wire
}

// fuzzAudioPost drives the transcription handler directly with an explicit
// request context (postAudioTranscriptions pins t.Context(); the cancel
// scenarios need a controllable lifetime) and the golden identity headers.
func fuzzAudioPost(t *testing.T, gw *gateway, ctx context.Context, body []byte, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/audio/transcriptions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", contentType)
	goldenIdentity(req)
	rec := httptest.NewRecorder()
	gw.audioTranscriptions(rec, req)
	return rec
}

// fuzzAudioFormBody builds the canonical multipart request: the given text
// fields and one audio/wav file part holding the synthesized hello.wav.
func fuzzAudioFormBody(t *testing.T, fields map[string]string) ([]byte, string) {
	t.Helper()
	return buildAudioMultipart(t, fields, "file", "hello.wav", "audio/wav", audioFixtureBytes(t, "hello.wav"))
}

func fuzzAudioModeSeeds() []string {
	return []string{
		"happy", "langfields", "usage", "unit", "unitnodur", "unitwrong",
		"noct", "admitdeny", "providerdeny", "reservedeny", "pooldeny",
		"rebuildfail", "confirmfail", "transportfail", "factsfail",
		"paidcancel", "oversize", "twofiles", "badct", "nomodel", "nofile",
		"eofbody", "toomanyparts", "reqcanceled", "afv", "afp", "meta",
		"rebuilddirect", "bigfield", "bigfile", "formtrunc",
	}
}

// FuzzAudioTranscriptionsSeedScenarios executes the seed corpus covering
// every statement-bearing block of audio_transcriptions.go. The model string
// is a live fuzz input (it flows through resolution, the metadata projection
// and the rebuild as an arbitrary alias); every other input is fixed per
// mode so the replay stays deterministic. The success partition itself is
// seeded for deterministic replay: happy and langfields each pin the empty
// refusal, both registry aliases and a distinct in-limit fallback name, so
// a regression that rewrites every non-empty name to whisper-1 fails on
// seeds alone.
func FuzzAudioTranscriptionsSeedScenarios(f *testing.F) {
	for _, mode := range fuzzAudioModeSeeds() {
		f.Add(mode, "m")
	}
	for _, mode := range []string{"happy", "langfields"} {
		f.Add(mode, "")
		f.Add(mode, "tts")
		f.Add(mode, "fallback-model")
	}

	f.Fuzz(func(t *testing.T, mode, model string) {
		switch mode {
		case "happy":
			fuzzAudioHappy(t, model)
		case "langfields":
			fuzzAudioLangFields(t, model)
		case "usage":
			fuzzAudioUsageBlock(t)
		case "unit":
			fuzzAudioUnitPricedDuration(t)
		case "unitnodur":
			fuzzAudioUnitPricedNoDuration(t)
		case "unitwrong":
			fuzzAudioUnitUnpricedModel(t)
		case "noct":
			fuzzAudioNoContentType(t)
		case "admitdeny":
			fuzzAudioAdmitDeny(t)
		case "providerdeny":
			fuzzAudioProviderDeny(t)
		case "reservedeny":
			fuzzAudioReserveDeny(t)
		case "pooldeny":
			fuzzAudioPoolDeny(t)
		case "rebuildfail":
			fuzzAudioRebuildFail(t)
		case "confirmfail":
			fuzzAudioConfirmFail(t)
		case "transportfail":
			fuzzAudioTransportFail(t)
		case "factsfail":
			fuzzAudioFactsFail(t)
		case "paidcancel":
			fuzzAudioPaidCancel(t)
		case "oversize":
			fuzzAudioOversize(t)
		case "twofiles":
			fuzzAudioTwoFiles(t)
		case "badct":
			fuzzAudioBadContentType(t)
		case "nomodel":
			fuzzAudioNoModel(t)
		case "nofile":
			fuzzAudioNoFile(t)
		case "eofbody":
			fuzzAudioEOFBody(t)
		case "toomanyparts":
			fuzzAudioTooManyParts(t)
		case "reqcanceled":
			fuzzAudioCanceledUpload(t)
		case "afv":
			fuzzAudioFieldValueDirect(t)
		case "afp":
			fuzzAudioFilePartDirect(t)
		case "meta":
			fuzzAudioFormMetadataDirect(t)
		case "rebuilddirect":
			fuzzAudioRebuildFormDirect(t)
		case "bigfield":
			fuzzAudioFieldTooLargeDirect(t)
		case "bigfile":
			fuzzAudioFileTooLargeDirect(t)
		case "formtrunc":
			fuzzAudioFormTruncated(t)
		default:
			t.Skipf("unknown mode %q", mode)
		}
	})
}

// fuzzAudioHappy: the canonical served path — alias rewritten to the
// registry name, fields forwarded, the file byte-identical, the upstream
// JSON answered verbatim with the upstream Content-Type forwarded (a
// distinct explicit type, so a handler that hardcodes the default literal
// fails this oracle; noct owns the empty-header default), and the completed
// event settled zero-cost with no invented tokens. The fuzz model is
// partitioned explicitly: empty refused, oversize refused 413, alias
// domain rewritten, fallback names forwarded unchanged.
func fuzzAudioHappy(t *testing.T, model string) {
	wav := audioFixtureBytes(t, "hello.wav")
	const upstreamCT = "application/json; charset=utf-8"
	var hits atomic.Int64
	server, wire := fuzzAudioUpstream(t, upstreamCT, `{"text":"ok"}`, &hits)
	gw := newAudioGateway(t, audioTranscriptionModel(server.URL))
	read := unitEventCapture(gw)

	if model == "" {
		// Independent oracle: readTranscriptionRequest refuses an empty
		// model name before admission or dispatch — 400, no upstream
		// arrival, no completed event.
		body, ct := buildAudioMultipart(t, map[string]string{"model": model, "prompt": "hello there"}, "file", "hello.wav", "audio/wav", wav)
		rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "model is required") {
			t.Fatalf("empty model: status %d body %s", rec.Code, rec.Body.String())
		}
		if hits.Load() != 0 {
			t.Fatalf("empty model reached upstream %d times", hits.Load())
		}
		if ev := read(); ev != nil {
			t.Fatalf("empty model emitted %+v", ev)
		}
		return
	}

	if len(model) > audioMaxFieldBytes {
		// Size qualification: a model past the 10 MiB field cap is
		// refused by the form reader before resolution — 413, zero
		// arrivals, no event. Without this arm the identity oracle
		// would claim a 200 for inputs production never serves.
		body, ct := buildAudioMultipart(t, map[string]string{"model": model, "prompt": "hello there"}, "file", "hello.wav", "audio/wav", wav)
		rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "request body too large") {
			t.Fatalf("oversize model: status %d body %s", rec.Code, rec.Body.String())
		}
		if hits.Load() != 0 {
			t.Fatalf("oversize model reached upstream %d times", hits.Load())
		}
		if ev := read(); ev != nil {
			t.Fatalf("oversize model emitted %+v", ev)
		}
		return
	}

	// Success domain: the stub resolver aliases "m" and "tts" to
	// whisper-1; any other in-limit non-empty name resolves through the
	// fallback policy and is forwarded unchanged.
	wantModel := model
	if model == "m" || model == "tts" {
		wantModel = "whisper-1"
	}
	body, ct := buildAudioMultipart(t, map[string]string{"model": model, "prompt": "hello there"}, "file", "hello.wav", "audio/wav", wav)
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"text":"ok"}` {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != upstreamCT {
		t.Fatalf("content type %q, want the upstream type forwarded verbatim (%s)", got, upstreamCT)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream arrivals %d", hits.Load())
	}
	obs := <-wire
	if obs.err != nil {
		t.Fatalf("wire form parse: %v", obs.err)
	}
	fp := obs.filePart()
	if obs.field("model") != wantModel || obs.field("prompt") != "hello there" ||
		fp == nil || !bytes.Equal(fp.data, wav) {
		t.Fatalf("upstream saw model=%q prompt=%q file-match=%v",
			obs.field("model"), obs.field("prompt"), fp != nil && bytes.Equal(fp.data, wav))
	}
	ev := read()
	if ev == nil {
		t.Fatal("no request.completed event")
	}
	// Termination is stamped by the reservation gate's attach step; the
	// light test gateway runs reservations-off (nil admission -> nil gate),
	// so the stamp is skipped here. The completed/cancel outcomes are
	// pinned by the reservation-armed suites (agent_hop_budget_int_test,
	// fuzz_family01_test) and completionTermination's own tests.
	if ev.Endpoint != "audio.transcriptions" || ev.ModelRequested != model || ev.ModelUsed != wantModel ||
		ev.StatusCode != http.StatusOK ||
		ev.UsageSource != "none" || ev.CostStatus != "no_usage" ||
		ev.TokensIn != 0 || ev.TokensOut != 0 || ev.EstimatedCostUSD != 0 {
		t.Fatalf("event %+v", ev)
	}
}

// fuzzAudioLangFields: every optional transcription field survives the
// stream-parse/rebuild round trip verbatim; only the model value is
// rewritten, following fuzzAudioHappy's explicit partition (empty name
// refused 400 with zero arrivals and NO completed event, oversize names
// refused 413, the alias domain rewritten to the registry name, other
// in-limit non-empty names forwarded unchanged).
func fuzzAudioLangFields(t *testing.T, model string) {
	var hits atomic.Int64
	server, wire := fuzzAudioUpstream(t, "application/json", `{"text":"ok"}`, &hits)
	gw := newAudioGateway(t, audioTranscriptionModel(server.URL))
	read := unitEventCapture(gw)
	fields := map[string]string{
		"model": model, "language": "en", "prompt": "transcribe",
		"temperature": "0.2", "response_format": "verbose_json",
	}
	body, ct := fuzzAudioFormBody(t, fields)

	if model == "" {
		// Independent oracle: readTranscriptionRequest refuses an empty
		// model name before admission or dispatch — 400, no upstream
		// arrival, no completed event. The event capture mirrors happy:
		// a refusal that emitted request.completed would fail here.
		rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "model is required") {
			t.Fatalf("empty model: status %d body %s", rec.Code, rec.Body.String())
		}
		if hits.Load() != 0 {
			t.Fatalf("empty model reached upstream %d times", hits.Load())
		}
		if ev := read(); ev != nil {
			t.Fatalf("empty model emitted %+v", ev)
		}
		return
	}

	if len(model) > audioMaxFieldBytes {
		// Size qualification mirrors happy: past the 10 MiB field cap the
		// form reader refuses before resolution — 413, zero arrivals, no
		// event.
		rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "request body too large") {
			t.Fatalf("oversize model: status %d body %s", rec.Code, rec.Body.String())
		}
		if hits.Load() != 0 {
			t.Fatalf("oversize model reached upstream %d times", hits.Load())
		}
		if ev := read(); ev != nil {
			t.Fatalf("oversize model emitted %+v", ev)
		}
		return
	}

	wantModel := model
	if model == "m" || model == "tts" {
		wantModel = "whisper-1"
	}
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("status %d hits %d body %s", rec.Code, hits.Load(), rec.Body.String())
	}
	obs := <-wire
	if obs.err != nil {
		t.Fatalf("wire form parse: %v", obs.err)
	}
	for _, name := range []string{"model", "language", "prompt", "temperature", "response_format"} {
		want := fields[name]
		if name == "model" {
			want = wantModel
		}
		if got := obs.field(name); got != want {
			t.Fatalf("upstream field %s = %q, want %q", name, got, want)
		}
	}
}

// fuzzAudioUsageBlock: a provider usage block flows through as tokens with
// source "provider"; the unit fallback must not fire even though the same
// response carries a duration — the status stays honestly unknown_price.
func fuzzAudioUsageBlock(t *testing.T) {
	var hits atomic.Int64
	server, _ := fuzzAudioUpstream(t, "application/json",
		`{"text":"hi","duration":7.5,"usage":{"prompt_tokens":11,"output_tokens":3}}`, &hits)
	gw := newAudioGateway(t, audioTranscriptionModel(server.URL))
	gw.unitPricer = operatorUnitsForTest(t)
	read := unitEventCapture(gw)

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m", "response_format": "verbose_json"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	ev := read()
	if ev == nil {
		t.Fatal("no request.completed event")
	}
	if ev.TokensIn != 11 || ev.TokensOut != 3 || ev.UsageSource != "provider" {
		t.Fatalf("provider usage must flow through: %+v", ev)
	}
	if ev.EstimatedCostUSD != 0 || ev.CostStatus != "unknown_price" {
		t.Fatalf("unit rate must not fire on provider usage: %+v", ev)
	}
}

// fuzzAudioUnitPricedDuration: with the synthetic operator catalog wired, a
// verbose_json duration settles at rate × seconds; usage source stays
// "none" with zero tokens and the status lifts to priced.
func fuzzAudioUnitPricedDuration(t *testing.T) {
	var hits atomic.Int64
	server, _ := fuzzAudioUpstream(t, "application/json", `{"text":"hi","duration":7.5,"language":"en"}`, &hits)
	gw := newAudioGateway(t, audioTranscriptionModel(server.URL))
	gw.unitPricer = operatorUnitsForTest(t)
	read := unitEventCapture(gw)

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m", "response_format": "verbose_json"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"text":"hi","duration":7.5,"language":"en"}` {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	ev := read()
	if ev == nil {
		t.Fatal("no request.completed event")
	}
	if want := fixtureTranscriptionRate * 7.5; math.Abs(ev.EstimatedCostUSD-want) > 1e-12 {
		t.Fatalf("cost %v, want %v", ev.EstimatedCostUSD, want)
	}
	if ev.UsageSource != "none" || ev.TokensIn != 0 || ev.TokensOut != 0 || ev.CostStatus != "priced" {
		t.Fatalf("event must settle priced with zero-none tokens: %+v", ev)
	}
}

// fuzzAudioUnitPricedNoDuration: the catalog is wired but a plain JSON
// response without a duration keeps the legacy settlement — the size-derived
// reservation quantity is never reused for billing.
func fuzzAudioUnitPricedNoDuration(t *testing.T) {
	var hits atomic.Int64
	server, _ := fuzzAudioUpstream(t, "application/json", `{"text":"hi"}`, &hits)
	gw := newAudioGateway(t, audioTranscriptionModel(server.URL))
	gw.unitPricer = operatorUnitsForTest(t)
	read := unitEventCapture(gw)

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	ev := read()
	if ev == nil {
		t.Fatal("no request.completed event")
	}
	if ev.EstimatedCostUSD != 0 || ev.CostStatus != "no_usage" || ev.UsageSource != "none" {
		t.Fatalf("no-duration response must stay zero-cost no_usage: %+v", ev)
	}
}

// fuzzAudioUnitUnpricedModel: a model the wired catalog does not price stays
// zero-cost no_usage — the per-second fallback only fires on a catalog hit.
func fuzzAudioUnitUnpricedModel(t *testing.T) {
	var hits atomic.Int64
	server, _ := fuzzAudioUpstream(t, "application/json", `{"text":"hi","duration":7.5}`, &hits)
	info := audioTranscriptionModel(server.URL)
	info.ModelName = "whisper-1-unpriced"
	gw := newAudioGateway(t, info)
	gw.unitPricer = operatorUnitsForTest(t)
	read := unitEventCapture(gw)

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	ev := read()
	if ev == nil {
		t.Fatal("no request.completed event")
	}
	if ev.EstimatedCostUSD != 0 || ev.CostStatus != "no_usage" {
		t.Fatalf("unpriced model must stay zero-cost no_usage: %+v", ev)
	}
	if ev.ModelUsed != "whisper-1-unpriced" {
		t.Fatalf("model used %q", ev.ModelUsed)
	}
}

// fuzzAudioNoContentType: an upstream reply whose headers carry no
// Content-Type at all is served as application/json — the handler's
// JSON-default fallback arm. net/http server-side sniffing always
// materializes a Content-Type on stub responses (a JSON body gets
// text/plain), so the header-less case needs a raw-TCP upstream that
// answers with a hand-rolled CT-less response.
func fuzzAudioNoContentType(t *testing.T) {
	const reply = `{"text":"noct"}`
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		var seen []byte
		chunk := make([]byte, 4096)
		for !bytes.Contains(seen, []byte("\r\n\r\n")) {
			n, rerr := conn.Read(chunk)
			if n > 0 {
				seen = append(seen, chunk[:n]...)
			}
			if rerr != nil {
				break
			}
		}
		// Drain the full POST body before replying: replying while the
		// request body is still unread lets the close surface as a TCP
		// reset and fail this mode for transport reasons instead of the
		// Content-Type policy under test.
		split := bytes.Index(seen, []byte("\r\n\r\n"))
		if split < 0 {
			split = len(seen) - 4
		}
		if split < 0 {
			split = 0
		}
		clen := 0
		for _, line := range bytes.Split(seen[:split], []byte("\r\n")) {
			kv := bytes.SplitN(line, []byte(":"), 2)
			if len(kv) == 2 && bytes.Equal(bytes.TrimSpace(kv[0]), []byte("Content-Length")) {
				if n, err := strconv.Atoi(string(bytes.TrimSpace(kv[1]))); err == nil {
					clen = n
				}
			}
		}
		have := len(seen) - split - 4
		for have < clen {
			n, rerr := conn.Read(chunk)
			have += n
			if rerr != nil {
				break
			}
		}
		resp := "HTTP/1.1 200 OK\r\nContent-Length: " + strconv.Itoa(len(reply)) +
			"\r\nConnection: close\r\n\r\n" + reply
		_, _ = conn.Write([]byte(resp))
	}()
	gw := newAudioGateway(t, audioTranscriptionModel(fmt.Sprintf("http://127.0.0.1:%d", ln.Addr().(*net.TCPAddr).Port)))
	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusOK || rec.Body.String() != reply {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("content type %q, want the application/json fallback", got)
	}
}

// fuzzAudioAdmitDeny: unknownModelPolicy=reject plus a fallback registry
// entry refuses pre-dispatch with 404 model_not_found and zero upstream
// arrivals.
func fuzzAudioAdmitDeny(t *testing.T) {
	var hits atomic.Int64
	server, _ := fuzzAudioUpstream(t, "application/json", `{}`, &hits)
	info := audioTranscriptionModel(server.URL)
	info.Fallback = true
	gw := newAudioGateway(t, info)
	gw.unknownModelPolicy = "reject"

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusNotFound || errorType(t, rec) != "not_found_error" {
		t.Fatalf("status %d type %s body %s", rec.Code, errorType(t, rec), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "model_not_found") {
		t.Fatalf("body %s", rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream arrivals %d", hits.Load())
	}
}

// fuzzAudioProviderDeny: a provider outside the OpenAI-compatible set is
// refused after admission, before any reservation side effect.
func fuzzAudioProviderDeny(t *testing.T) {
	var hits atomic.Int64
	server, _ := fuzzAudioUpstream(t, "application/json", `{}`, &hits)
	info := audioTranscriptionModel(server.URL)
	info.Provider = "anthropic"
	gw := newAudioGateway(t, info)

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusBadRequest || errorType(t, rec) != "invalid_request_error" {
		t.Fatalf("status %d type %s body %s", rec.Code, errorType(t, rec), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "transcriptions_not_supported_for_provider") {
		t.Fatalf("body %s", rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream arrivals %d", hits.Load())
	}
}

// fuzzAudioReserveDeny: a history-only deployment in reject mode with the
// history leg down refuses the reservation with 503 history_unavailable.
func fuzzAudioReserveDeny(t *testing.T) {
	var hits atomic.Int64
	server, _ := fuzzAudioUpstream(t, "application/json", `{}`, &hits)
	gw := newAudioGateway(t, audioTranscriptionModel(server.URL))
	gw.admission = historyOnlyController(t,
		stubHistoryProbe{state: budget.HistoryStateWriteUnavailable, err: errors.New("loggerd signal stale")},
		budget.HistoryModeReject)

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusServiceUnavailable || errorType(t, rec) != "service_unavailable_error" {
		t.Fatalf("status %d type %s body %s", rec.Code, errorType(t, rec), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "history_unavailable") {
		t.Fatalf("body %s", rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream arrivals %d", hits.Load())
	}
}

// fuzzAudioPoolDeny: an upstream URL the pool cannot validate (credentials
// in the URL) fails client construction with 502 and zero upstream arrivals.
func fuzzAudioPoolDeny(t *testing.T) {
	info := resolver.ModelInfo{
		ModelName: "whisper-1", Provider: "openai",
		UpstreamURL: "http://user:pass@127.0.0.1:1", UpstreamAPIKey: "up", Enabled: true,
	}
	gw := newAudioGateway(t, info)
	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusBadGateway || errorType(t, rec) != "api_error" {
		t.Fatalf("status %d type %s body %s", rec.Code, errorType(t, rec), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "failed to initialise upstream client") {
		t.Fatalf("body %s", rec.Body.String())
	}
}

// fuzzAudioRebuildFail: the audioRebuild seam forces the defensive encode
// failure the bytes.Buffer-backed writer cannot produce itself — the request
// is refused 502 before any paid dispatch.
func fuzzAudioRebuildFail(t *testing.T) {
	var hits atomic.Int64
	server, _ := fuzzAudioUpstream(t, "application/json", `{}`, &hits)
	gw := newAudioGateway(t, audioTranscriptionModel(server.URL))
	saved := audioRebuild
	audioRebuild = func([]audioFormPart, string) ([]byte, http.Header, error) {
		return nil, nil, errors.New("forced encode failure")
	}
	defer func() { audioRebuild = saved }()

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusBadGateway || errorType(t, rec) != "api_error" {
		t.Fatalf("status %d type %s body %s", rec.Code, errorType(t, rec), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "failed to encode upstream request") {
		t.Fatalf("body %s", rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream arrivals %d", hits.Load())
	}
}

// fuzzAudioConfirmFail: an unwritable durable start refuses the request with
// the history_unavailable envelope and zero provider arrivals.
func fuzzAudioConfirmFail(t *testing.T) {
	var hits atomic.Int64
	server, _ := fuzzAudioUpstream(t, "application/json", `{}`, &hits)
	gw := newAudioGateway(t, audioTranscriptionModel(server.URL))
	gw.invocations = &fakeInvocationStore{admitErr: errors.New("durable start unwritten")}

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusServiceUnavailable || errorType(t, rec) != "service_unavailable_error" {
		t.Fatalf("status %d type %s body %s", rec.Code, errorType(t, rec), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "history_unavailable") {
		t.Fatalf("body %s", rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream arrivals %d", hits.Load())
	}
}

// fuzzAudioTransportFail: an upstream that accepts and closes without a
// response fails the dispatch — 502 upstream request failed, reservation
// released without an event. The peer is a controlled local listener, so
// the failure never depends on a foreign port happening to be closed.
func fuzzAudioTransportFail(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	info := resolver.ModelInfo{
		ModelName: "whisper-1", Provider: "openai",
		UpstreamURL:    fmt.Sprintf("http://127.0.0.1:%d", ln.Addr().(*net.TCPAddr).Port),
		UpstreamAPIKey: "up", Enabled: true,
	}
	gw := newAudioGateway(t, info)
	read := unitEventCapture(gw)

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusBadGateway || errorType(t, rec) != "api_error" {
		t.Fatalf("status %d type %s body %s", rec.Code, errorType(t, rec), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "upstream request failed") {
		t.Fatalf("body %s", rec.Body.String())
	}
	if ev := read(); ev != nil {
		t.Fatalf("no event expected on transport failure: %+v", ev)
	}
}

// fuzzAudioFactsFail: a lost terminal-facts commit must not show the client
// the upstream body as a payable success — 500 accounting_commit_failed,
// X-Should-Retry false, reply withheld.
func fuzzAudioFactsFail(t *testing.T) {
	var hits atomic.Int64
	server, _ := fuzzAudioUpstream(t, "application/json", `{"text":"paid-and-settled"}`, &hits)
	gw := newAudioGateway(t, audioTranscriptionModel(server.URL))
	gw.invocations = &fakeInvocationStore{factsErr: errors.New("commit lost")}

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusInternalServerError || errorType(t, rec) != "api_error" {
		t.Fatalf("status %d type %s body %s", rec.Code, errorType(t, rec), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "accounting_commit_failed") {
		t.Fatalf("body %s", rec.Body.String())
	}
	if got := rec.Header().Get("X-Should-Retry"); got != "false" {
		t.Fatalf("X-Should-Retry %q", got)
	}
	if strings.Contains(rec.Body.String(), "paid-and-settled") {
		t.Fatalf("upstream body leaked after commit failure: %s", rec.Body.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream arrivals %d", hits.Load())
	}
}

// fuzzAudioCtxProbeStore records the context error the store observes at
// the terminal write: fakeInvocationStore alone ignores its context
// argument, so an attempt count cannot distinguish a live WithoutCancel
// funnel commit from one racing a dead context.
type fuzzAudioCtxProbeStore struct {
	fakeInvocationStore
	mu     sync.Mutex
	ctxErr error
}

func (s *fuzzAudioCtxProbeStore) RecordTerminalFacts(ctx context.Context, rec terminalFactsRecord) error {
	s.mu.Lock()
	s.ctxErr = ctx.Err()
	s.mu.Unlock()
	return s.fakeInvocationStore.RecordTerminalFacts(ctx, rec)
}

// fuzzAudioPaidCancel: the client walks away after the provider was paid —
// the request context cancels inside the eventNote hook (before the
// terminal commit), the settlement still completes durably through a
// context the store proves was live (the WithoutCancel funnel), and the
// dead transport receives zero success bytes.
func fuzzAudioPaidCancel(t *testing.T) {
	var hits atomic.Int64
	server, _ := fuzzAudioUpstream(t, "application/json", `{"text":"paid"}`, &hits)
	gw := newAudioGateway(t, audioTranscriptionModel(server.URL))
	store := &fuzzAudioCtxProbeStore{}
	gw.invocations = store
	ctx, cancel := context.WithCancel(t.Context())
	evCh := make(chan *eventpub.Event, 1)
	gw.eventNote = func(e *eventpub.Event) {
		evCh <- e
		cancel()
	}

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, ctx, body, ct)
	cancel()
	if rec.Body.Len() != 0 {
		t.Fatalf("dead transport must receive no success bytes, got %q", rec.Body.String())
	}
	var ev *eventpub.Event
	select {
	case ev = <-evCh:
	default:
	}
	if ev == nil {
		t.Fatal("no completed event observed")
	}
	// The durable settlement must have survived the dead client context:
	// the terminal commit observed a LIVE context and exactly one recorded
	// fact.
	store.mu.Lock()
	ctxErr := store.ctxErr
	store.mu.Unlock()
	if ctxErr != nil {
		t.Fatalf("terminal commit observed a non-live context: %v", ctxErr)
	}
	if store.factsCalls != 1 || len(store.facts) != 1 {
		t.Fatalf("terminal facts attempts %d recorded %d, want 1/1", store.factsCalls, len(store.facts))
	}
	// Termination is stamped by the reservation gate's attach step; the
	// reservations-off test gateway skips it. The client_cancel value
	// itself is pinned by completionTermination's unit tests and the
	// reservation-armed suites (agent_hop_budget_int_test, fuzz_family01).
	if ev.Termination != "" {
		t.Fatalf("termination %q, want unstamped under the reservations-off gate", ev.Termination)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream arrivals %d", hits.Load())
	}
}

// fuzzAudioOversize: an upstream body one byte past audioResponseLimit is
// refused — 502 with the oversize message, X-Should-Retry false, and the
// oversized body never reaches the client. Gated: the 64 MiB payload exists
// only under this exact mode token.
func fuzzAudioOversize(t *testing.T) {
	var hits atomic.Int64
	big := strings.Repeat("a", int(audioResponseLimit)+1)
	server, _ := fuzzAudioUpstream(t, "application/json", big, &hits)
	gw := newAudioGateway(t, audioTranscriptionModel(server.URL))

	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusBadGateway || errorType(t, rec) != "api_error" {
		t.Fatalf("status %d type %s body len %d", rec.Code, errorType(t, rec), rec.Body.Len())
	}
	if !strings.Contains(rec.Body.String(), "upstream response exceeds the audio size limit") {
		t.Fatalf("body %s", rec.Body.String())
	}
	if got := rec.Header().Get("X-Should-Retry"); got != "false" {
		t.Fatalf("X-Should-Retry %q", got)
	}
	if rec.Body.Len() > 2048 || strings.Contains(rec.Body.String(), strings.Repeat("a", 64)) {
		t.Fatalf("oversized upstream body leaked: len %d", rec.Body.Len())
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream arrivals %d", hits.Load())
	}
}

// fuzzAudioTwoFiles: a second file part is a malformed transcription request
// (400 multiple file parts) — only one binary part is supported.
func fuzzAudioTwoFiles(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("model", "m"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="a%d.wav"`, i))
		h.Set("Content-Type", "audio/wav")
		fw, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write([]byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	gw := newAudioGateway(t, audioTranscriptionModel("http://unused.invalid"))
	rec := fuzzAudioPost(t, gw, t.Context(), buf.Bytes(), mw.FormDataContentType())
	if rec.Code != http.StatusBadRequest || errorType(t, rec) != "invalid_request_error" {
		t.Fatalf("status %d type %s body %s", rec.Code, errorType(t, rec), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "multiple file parts are not supported") {
		t.Fatalf("body %s", rec.Body.String())
	}
}

// fuzzAudioBadContentType: a non-multipart body is refused up front.
func fuzzAudioBadContentType(t *testing.T) {
	gw := newAudioGateway(t, audioTranscriptionModel("http://unused.invalid"))
	rec := fuzzAudioPost(t, gw, t.Context(), []byte(`{"model":"m"}`), "application/json")
	if rec.Code != http.StatusBadRequest || errorType(t, rec) != "invalid_request_error" {
		t.Fatalf("status %d type %s body %s", rec.Code, errorType(t, rec), rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "expected a multipart/form-data request") {
		t.Fatalf("body %s", rec.Body.String())
	}
}

// fuzzAudioNoModel: a form without the model field is a 400 before any
// admission work.
func fuzzAudioNoModel(t *testing.T) {
	gw := newAudioGateway(t, audioTranscriptionModel("http://unused.invalid"))
	body, ct := fuzzAudioFormBody(t, map[string]string{"prompt": "no model"})
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "model is required") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

// fuzzAudioNoFile: a form without a file part is a 400 before any admission
// work.
func fuzzAudioNoFile(t *testing.T) {
	gw := newAudioGateway(t, audioTranscriptionModel("http://unused.invalid"))
	body, ct := buildAudioMultipart(t, map[string]string{"model": "m"}, "file", "", "", nil)
	rec := fuzzAudioPost(t, gw, t.Context(), body, ct)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "file is required") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

// fuzzAudioEOFBody: a multipart Content-Type over an empty body fails the
// stream parse with the malformed-body 400 envelope.
func fuzzAudioEOFBody(t *testing.T) {
	mw := multipart.NewWriter(io.Discard)
	ct := mw.FormDataContentType()
	gw := newAudioGateway(t, audioTranscriptionModel("http://unused.invalid"))
	rec := fuzzAudioPost(t, gw, t.Context(), nil, ct)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "request body too large or malformed") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

// fuzzAudioTooManyParts: one part past the 32-part cap fails the read with
// the sentinel that maps to 413.
func fuzzAudioTooManyParts(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for i := 0; i <= audioMaxMultipartParts; i++ {
		if err := mw.WriteField(fmt.Sprintf("f%d", i), "v"); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	gw := newAudioGateway(t, audioTranscriptionModel("http://unused.invalid"))
	rec := fuzzAudioPost(t, gw, t.Context(), buf.Bytes(), mw.FormDataContentType())
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "request body too large") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

// fuzzAudioCanceledUpload: the client context dies mid-upload — the read
// error returns silently (no envelope write racing conn teardown), the
// recorder stays at its zero-value success with no bytes.
func fuzzAudioCanceledUpload(t *testing.T) {
	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/audio/transcriptions", bytes.NewReader(body[:len(body)-64]))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", ct)
	goldenIdentity(req)
	rec := httptest.NewRecorder()
	gw := newAudioGateway(t, audioTranscriptionModel("http://unused.invalid"))
	gw.audioTranscriptions(rec, req)
	if rec.Body.Len() != 0 || rec.Code != http.StatusOK {
		t.Fatalf("canceled upload must answer silently, got %d %q", rec.Code, rec.Body.String())
	}
}

// fuzzAudioFieldValueDirect pins first-match-wins over text fields, the
// file-part skip and the miss arm. The matching file lookalike sits BEFORE
// both text matches: a lookup that dropped the !p.file guard would return
// "binary-lookalike" and fail this oracle instead of silently passing.
func fuzzAudioFieldValueDirect(t *testing.T) {
	parts := []audioFormPart{
		{name: "model", value: "binary-lookalike", file: true, data: []byte("x")},
		{name: "model", value: "first"},
		{name: "model", value: "second"},
		{name: "prompt", value: "p"},
	}
	if got := audioFieldValue(parts, "model"); got != "first" {
		t.Fatalf("first match %q", got)
	}
	if got := audioFieldValue(parts, "absent"); got != "" {
		t.Fatalf("miss %q", got)
	}
	if got := audioFieldValue(nil, "model"); got != "" {
		t.Fatalf("nil parts %q", got)
	}
}

// fuzzAudioFilePartDirect pins nil-when-no-file and first-file-wins.
func fuzzAudioFilePartDirect(t *testing.T) {
	if audioFilePart(nil) != nil {
		t.Fatal("nil parts must yield nil")
	}
	if got := audioFilePart([]audioFormPart{{name: "model", value: "m"}}); got != nil {
		t.Fatalf("text-only parts must yield nil, got %+v", got)
	}
	files := []audioFormPart{
		{name: "file", filename: "a.wav", file: true, data: []byte("aa")},
		{name: "file", filename: "b.wav", file: true, data: []byte("bb")},
	}
	if got := audioFilePart(files); got == nil || got.filename != "a.wav" {
		t.Fatalf("first file part %+v", got)
	}
}

// fuzzAudioFormMetadataDirect pins the exact metadata projection: text
// fields verbatim, the file reduced to name/size/content-type, sorted JSON
// keys, and never the audio bytes.
func fuzzAudioFormMetadataDirect(t *testing.T) {
	wav := audioFixtureBytes(t, "hello.wav")
	parts := []audioFormPart{
		{name: "model", value: "m"},
		{name: "prompt", value: "p"},
		{name: "file", filename: "a.wav", contentType: "audio/wav", data: wav, file: true},
	}
	meta := audioFormMetadata(parts, audioFilePart(parts))
	want := fmt.Sprintf(`{"file":{"content_type":"audio/wav","filename":"a.wav","size":%d},"model":"m","prompt":"p"}`, len(wav))
	if string(meta) != want {
		t.Fatalf("metadata %s, want %s", meta, want)
	}
	if bytes.Contains(meta, wav[:16]) {
		t.Fatal("audio bytes leaked into metadata")
	}
}

// fuzzAudioParseMultipart walks a multipart stream with the standard
// reader and returns the ordered parts (the production parser refuses
// multi-file bodies, so rebuilt streams are inspected with this).
func fuzzAudioParseMultipart(t *testing.T, body []byte, boundary string) []audioFormPart {
	t.Helper()
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	var parts []audioFormPart
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("next part: %v", err)
		}
		data, err := io.ReadAll(p)
		if err != nil {
			t.Fatalf("part %s: %v", p.FormName(), err)
		}
		parts = append(parts, audioFormPart{
			name:        p.FormName(),
			value:       string(data),
			filename:    p.FileName(),
			contentType: p.Header.Get("Content-Type"),
			data:        data,
			file:        p.FileName() != "",
		})
	}
	return parts
}

// fuzzAudioRebuildFormDirect round-trips the rebuilt upstream stream: the
// model value replaced, sibling fields preserved, file bytes identical, and
// the file part's Content-Type kept only when the client sent one.
func fuzzAudioRebuildFormDirect(t *testing.T) {
	parts := []audioFormPart{
		{name: "model", value: "alias"},
		{name: "language", value: "en"},
		{name: "file", filename: "a.wav", contentType: "audio/wav", data: []byte("wav-bytes"), file: true},
		{name: "file", filename: "b.bin", data: []byte{0x00, 0x01}, file: true},
	}
	rebuilt, extra, err := audioRebuildForm(parts, "whisper-1")
	if err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	boundary := strings.TrimPrefix(extra.Get("Content-Type"), "multipart/form-data; boundary=")
	if boundary == "" || !strings.Contains(extra.Get("Content-Type"), boundary) {
		t.Fatalf("content type %q", extra.Get("Content-Type"))
	}
	// audioReadForm rejects multi-file streams (errAudioMultipleFiles), so
	// the rebuilt stream is walked with the standard reader instead.
	got := fuzzAudioParseMultipart(t, rebuilt, boundary)
	if audioFieldValue(got, "model") != "whisper-1" || audioFieldValue(got, "language") != "en" {
		t.Fatalf("fields model=%q language=%q", audioFieldValue(got, "model"), audioFieldValue(got, "language"))
	}
	var files []audioFormPart
	for _, p := range got {
		if p.file {
			files = append(files, p)
		}
	}
	if len(files) != 2 ||
		files[0].filename != "a.wav" || string(files[0].data) != "wav-bytes" || files[0].contentType != "audio/wav" ||
		files[1].filename != "b.bin" || !bytes.Equal(files[1].data, []byte{0x00, 0x01}) || files[1].contentType != "" {
		t.Fatalf("rebuilt files %+v", files)
	}
}

// fuzzAudioFieldTooLargeDirect: a text field past the 10 MiB field cap fails
// the form read with the sentinel that maps to 413. Gated: the 10 MiB
// payload exists only under this exact mode token.
func fuzzAudioFieldTooLargeDirect(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("prompt", strings.Repeat("a", audioMaxFieldBytes+1)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := audioReadForm(multipart.NewReader(&buf, mw.Boundary())); !errors.Is(err, errAudioFieldTooLarge) {
		t.Fatalf("err %v, want errAudioFieldTooLarge", err)
	}
}

// fuzzAudioFileTooLargeDirect: a file part one byte past the 10 MiB binary
// cap fails the form read with the 413 sentinel. Gated: the 10 MiB payload
// exists only under this exact mode token.
func fuzzAudioFileTooLargeDirect(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="file"; filename="big.wav"`)
	h.Set("Content-Type", "audio/wav")
	fw, err := mw.CreatePart(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(make([]byte, audioMaxFieldBytes+1)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := audioReadForm(multipart.NewReader(&buf, mw.Boundary())); !errors.Is(err, errAudioPartTooLarge) {
		t.Fatalf("err %v, want errAudioPartTooLarge", err)
	}
}

// fuzzAudioFormTruncated covers both mid-stream read failures of the form
// parser: truncation inside file bytes (the part read fails) and a cut
// closing delimiter (the next-part scan fails).
func fuzzAudioFormTruncated(t *testing.T) {
	body, ct := fuzzAudioFormBody(t, map[string]string{"model": "m"})
	boundary := strings.TrimPrefix(ct, "multipart/form-data; boundary=")

	if _, err := audioReadForm(multipart.NewReader(bytes.NewReader(body[:len(body)-64]), boundary)); err == nil {
		t.Fatal("mid-file truncation must fail the read")
	}
	marker := "--" + boundary + "--"
	cut := bytes.Index(body, []byte(marker))
	if cut < 0 {
		t.Fatal("closing delimiter missing from built body")
	}
	// Keep through the closing delimiter minus its final "--": the last part
	// ends at an intermediate boundary, so the next-part scan walks off the
	// end of the body.
	if _, err := audioReadForm(multipart.NewReader(bytes.NewReader(body[:cut+2+len(boundary)]), boundary)); err == nil || err == io.EOF {
		t.Fatalf("cut closing delimiter must fail the next-part scan, got %v", err)
	}
}
