package cli

// A test-local relay model predicts the relay's bytes for an SSE stream read
// on an explicit schedule.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/reireirei/yabanin/pkg/adminstore"
	"github.com/reireirei/yabanin/pkg/apiformat"
	"github.com/reireirei/yabanin/pkg/budget"
	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/reireirei/yabanin/pkg/provider"
	"github.com/reireirei/yabanin/pkg/toolpolicy"
	"github.com/stretchr/testify/require"
)

const (
	seedStopRecord  = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	seedErrorRecord = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"seed\"}}\n\n"

	// seedSynthesizedErrorFrame is the fixed closing frame
	// closeOpenAnthropicBlocks appends to a stream that ended without a
	// delivered terminal.
	seedSynthesizedErrorFrame = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"stream interrupted\"}}\n\n"

	seedStopFrameZero = "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"
	seedStopFrameFive = "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":5}\n\n"
	seedStopFrameTwo  = "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":2}\n\n"

	// seedAccountingFailureFrame is the fixed frame
	// writeAnthropicStreamAccountingFailure writes when a stream's durable
	// usage record fails to commit.
	seedAccountingFailureFrame = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"accounting_commit_failed: stream completed but its durable usage record could not be committed; NOT safe to retry — support reconciles the charge\"}}\n\n"

	// seedStreamHead is the stream payload up to (not including) the
	// terminal record.
	seedStreamHead = ": ping\n\n" +
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n"

	seedStreamPayload = seedStreamHead + seedStopRecord

	// seedUsage73Stream bills 5/2 on message_start and replaces them with
	// 7/3 on a top-level message_delta usage (merge replaces present fields).
	seedUsage73Stream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":2}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}\n\n"

	seedJSONPayload = `{"id":"msg_seed","type":"message","role":"assistant","model":"claude-upstream",` +
		`"content":[{"type":"text","text":"seed answer"}],"stop_reason":"end_turn","stop_sequence":null,` +
		`"usage":{"input_tokens":7,"output_tokens":3},"vendor_exotic":{"nested":[1,2,{"x":null}]}}`

	// A usage-bearing start on a lone-CR line, a comment, then the LF
	// separator: the comment forwards at once and the frame closes with
	// the separator's missing LF.
	seedStartDataLine      = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7}}}"
	seedInterleavedComment = seedStartDataLine + "\r:c\n\n"
	seedInterleavedClosed  = ":c\n" + seedStartDataLine + "\r\n\n"
)

// seedArmedHold is a terminal hold wired exactly like armNativeTerminalHold
// arms it for an admitted invocation with a live durable store: the
// recorder's flusher included, so release flushes as production does.
func seedArmedHold(rec *httptest.ResponseRecorder) *nativeTerminalHold {
	return &nativeTerminalHold{
		ResponseWriter: rec,
		name:           nativeEventName,
		success:        anthNativeSuccessTerminals,
		failure:        anthNativeFailureTerminals,
		flusher:        rec,
		armed:          true,
	}
}

// seedPanicWriter emulates net/http's panic on a write to a disconnected
// client (the closeOpenAnthropicBlocks containment contract).
type seedPanicWriter struct {
	writes int
}

func (w *seedPanicWriter) Header() http.Header { return http.Header{} }
func (w *seedPanicWriter) WriteHeader(int)     {}
func (w *seedPanicWriter) Write([]byte) (int, error) {
	w.writes++
	panic("seed: client gone")
}

// seedCountingWriter counts attempted client writes and flushes, and can
// fail every write (the seam contracts: exactly one attempted write, zero
// flushes after a failed one).
type seedCountingWriter struct {
	Body      bytes.Buffer
	writes    int
	flushes   int
	failEvery bool
}

func (w *seedCountingWriter) Header() http.Header { return http.Header{} }
func (w *seedCountingWriter) WriteHeader(int)     {}
func (w *seedCountingWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.failEvery {
		return 0, errClientGoneWrite
	}
	return w.Body.Write(p)
}
func (w *seedCountingWriter) Flush() { w.flushes++ }

// seedNeverUpstream fails every request and fails the test if the gateway
// ever contacts it — refusal paths must produce zero provider arrivals.
func seedNeverUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	hit := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		hit = true
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	// LIFO: the hit check registers first so server.Close (which joins
	// in-flight handlers) runs before it.
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if hit {
			t.Errorf("refusal path must not contact the upstream")
		}
	})
	t.Cleanup(server.Close)
	return server
}

func seedMessagesAttachment() []adminstore.PolicyAttachment {
	return []adminstore.PolicyAttachment{{ModelPattern: "*", Endpoint: "messages", Priority: 1}}
}

func seedMessagesRuntime(t *testing.T, stepsYAML string) *PolicyRuntime {
	t.Helper()
	store := newFakePolicyStore()
	store.add(testOrg, adminstore.PolicyPipeline{
		ID: "seed-blk", OrgID: testOrg, Name: "seed-blk", Enabled: true, CurrentVersion: 1,
	}, map[int]string{1: stepsYAML}, seedMessagesAttachment())
	return newTestRuntime(t, store, nil, PolicyModeEnforce)
}

func seedPostMessagesWithHeader(t *testing.T, gw *gateway, body, key, value string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(key, value)
	rec := httptest.NewRecorder()
	r := chi.NewRouter()
	gw.routes(r)
	r.ServeHTTP(rec, req)
	return rec
}

func seedPostMessagesHeaders(t *testing.T, gw *gateway, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	r := chi.NewRouter()
	gw.routes(r)
	r.ServeHTTP(rec, req)
	return rec
}

func seedJSONUpstream(t *testing.T, status int, contentType, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func seedStreamUpstream(t *testing.T, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

// Scenario codes: a blob whose first byte names a scenario dispatches that
// shared driver; byte 0 marks a relay seed (the rest is the upstream
// stream); any other leading byte runs the pure relay property.
const (
	seedScenarioRelay byte = iota
	seedScenarioHoldSeams
	seedScenarioRelayWriteSeams
	seedScenarioRelayTailSeams
	seedScenarioCloseSeams
	seedScenarioTaskingRefusal
	seedScenarioPoolUnwired
	seedScenarioRouteHint
	seedScenarioReservation
	seedScenarioClientRefusal
	seedScenarioPostDeny
	seedScenarioPostDenyFactsFault
	seedScenarioPostMask
	seedScenarioJSONFactsFault
	seedScenarioJSONSuccess
	seedScenarioUpstreamErrorFactsFault
	seedScenarioUpstreamErrorNoCT
	seedScenarioStreamSuccess
	seedScenarioStreamFactsFault
	seedScenarioPreDeny
	seedScenarioStartRefusal
	seedScenarioDispatchRefusal
	seedScenarioTruncatedBody
	seedScenarioStreamUpstreamError
	seedScenarioStreamIdleToolGate
	seedScenarioHoldUnarmed
	seedScenarioHoldWriteError
	seedScenarioRelayLimits
	seedScenarioExtraHeaders
	seedScenarioUsageMerge
	seedScenarioSentinel
)

type seedEvent struct {
	name string
	data string
}

// seedSplitLines splits a stream the way the wire grammar frames it: LF,
// CRLF and a lone CR each terminate a line; an unterminated tail is
// reported separately and is always withheld by the relay.
func seedSplitLines(blob []byte) (lines []string, partial string) {
	start, i := 0, 0
	for i < len(blob) {
		switch blob[i] {
		case '\n':
			lines = append(lines, string(blob[start:i+1]))
			i++
			start = i
		case '\r':
			end := i + 1
			if i+1 < len(blob) && blob[i+1] == '\n' {
				end = i + 2
			}
			lines = append(lines, string(blob[start:end]))
			i = end
			start = i
		default:
			i++
		}
	}
	if start < len(blob) {
		partial = string(blob[start:])
	}
	return lines, partial
}

// seedLineContent strips one line terminator.
func seedLineContent(line string) string {
	line = strings.TrimSuffix(line, "\n")
	return strings.TrimSuffix(line, "\r")
}

// seedCutLine splits off the first line including its terminator.
func seedCutLine(s string) (string, string) {
	i := strings.IndexAny(s, "\r\n")
	if i < 0 {
		return s, ""
	}
	if s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n' {
		return s[:i+2], s[i+2:]
	}
	return s[:i+1], s[i+1:]
}

// seedLineLimit is the model's own bound on line and frame buffering:
// deliberately test-local (not apiformat.SSEStreamLineLimit) so the oracle
// cannot silently inherit a change to the code under test.
const seedLineLimit = 8 << 20

// seedField splits a field line per the SSE grammar: the field name is
// everything before the first colon — the whole line when there is none —
// and one space after the colon is not part of the value.
func seedField(content string) (field, value string) {
	field, value, _ = strings.Cut(content, ":")
	return field, strings.TrimPrefix(value, " ")
}

// seedRecordParser batches field lines into one record the way every SSE
// consumer in play does: comments skip, a blank separator dispatches.
type seedRecordParser struct {
	name    string
	data    strings.Builder
	fields  int
	pending bool
}

// feed routes one line's content and reports the record a blank dispatched.
func (p *seedRecordParser) feed(content string) (seedEvent, bool) {
	if content == "" {
		return p.flush()
	}
	if content[0] == ':' {
		return seedEvent{}, false
	}
	field, value := seedField(content)
	switch field {
	case "event":
		p.name, p.pending = value, true
	case "data":
		if p.fields > 0 {
			p.data.WriteByte('\n')
		}
		p.data.WriteString(value)
		p.fields++
		p.pending = true
	}
	return seedEvent{}, false
}

// flush dispatches the record still pending at a stream's end.
func (p *seedRecordParser) flush() (seedEvent, bool) {
	if !p.pending {
		return seedEvent{}, false
	}
	ev := seedEvent{name: p.name, data: p.data.String()}
	p.name, p.pending = "", false
	p.data.Reset()
	p.fields = 0
	return ev, true
}

// seedEachLine hands fn the content of every complete line.
func seedEachLine(s string, fn func(string)) {
	lines, _ := seedSplitLines([]byte(s))
	for _, line := range lines {
		fn(seedLineContent(line))
	}
}

// seedParseStream parses one fresh parser's worth of records — exactly what
// the relay's writeFrame and the hold's classifier each run: Feed, then the
// Flush that settles the tail.
func seedParseStream(s string) []seedEvent {
	var (
		p      seedRecordParser
		events []seedEvent
	)
	seedEachLine(s, func(content string) {
		if ev, ok := p.feed(content); ok {
			events = append(events, ev)
		}
	})
	if ev, ok := p.flush(); ok {
		events = append(events, ev)
	}
	return events
}

// seedCompletedRecords lists the records a blank separator dispatched — the
// ones a client acting on blank separators ever sees. A record still pending
// at the stream's end never reaches such a client, so a terminal counted
// here is complete on the wire.
func seedCompletedRecords(s string) []seedEvent {
	var (
		p      seedRecordParser
		events []seedEvent
	)
	seedEachLine(s, func(content string) {
		if ev, ok := p.feed(content); ok {
			events = append(events, ev)
		}
	})
	return events
}

// seedEventName resolves an event's name independently of production code:
// an explicit event field wins, otherwise the data payload's type field.
func seedEventName(ev seedEvent) string {
	if ev.name != "" {
		return ev.name
	}
	var doc struct {
		Type string `json:"type"`
	}
	if json.Unmarshal([]byte(ev.data), &doc) != nil {
		return ""
	}
	return doc.Type
}

// seedFrameBuffer mirrors the relay's frame accumulator: field lines batch
// until a blank separator; the buffer is salvaged at a boundary-aligned end
// only when its joined data payloads decode.
type seedFrameBuffer struct {
	buf []byte
}

func (f *seedFrameBuffer) add(line string) (blank, overflow bool) {
	// The whole-frame bound is enforced BEFORE the blank check: a frame
	// that would cross the limit never sees its separator acknowledged.
	if len(f.buf)+len(line) > seedLineLimit {
		return false, true
	}
	content := seedLineContent(line)
	if len(content) == 0 {
		return true, false
	}
	f.buf = append(f.buf, line...)
	return false, false
}

func (f *seedFrameBuffer) take() string {
	out := string(f.buf)
	f.buf = nil
	return out
}

// salvageable joins the held frame's data values exactly as seedParseStream
// does — one LF per field, an empty field included — and accepts only the
// [DONE] sentinel or decodable JSON.
func (f *seedFrameBuffer) salvageable() bool {
	var data []byte
	hasData := false
	for rest := string(f.buf); rest != ""; {
		var line string
		line, rest = seedCutLine(rest)
		content := seedLineContent(line)
		if content == "" || content[0] == ':' {
			continue
		}
		field, value := seedField(content)
		if field != "data" {
			continue
		}
		if hasData {
			data = append(data, '\n')
		}
		data = append(data, value...)
		hasData = true
	}
	return hasData && (string(data) == "[DONE]" || json.Valid(data))
}

// seedTailRun scans a written stream for its trailing terminator run
// (capped at two) and a hanging CR, mirroring the passthrough tail tracker.
func seedTailRun(written string) (run int, hang bool) {
	for i := 0; i < len(written); i++ {
		switch written[i] {
		case '\n':
			if hang {
				hang = false
				continue
			}
			if run < 2 {
				run++
			}
		case '\r':
			if run < 2 {
				run++
			}
			hang = true
		default:
			run, hang = 0, false
		}
	}
	return run, hang
}

// seedUsageModel mirrors the relay's usage accumulator: merge replaces the
// fields the payload carries.
type seedUsageModel struct {
	input, output, cacheRead, cacheCreate int64
	seen                                  bool
}

// seedNoteUsage merges one event's usage payload: only message_start and
// message_delta carry usage; a top-level usage wins over the nested one;
// unparsable payloads are dropped.
func seedNoteUsage(u *seedUsageModel, ev seedEvent) {
	switch seedEventName(ev) {
	case "message_start", "message_delta":
	default:
		return
	}
	var doc struct {
		Message struct {
			Usage *seedRawUsage `json:"usage"`
		} `json:"message"`
		Usage *seedRawUsage `json:"usage"`
	}
	if json.Unmarshal([]byte(ev.data), &doc) != nil {
		return
	}
	raw := doc.Usage
	if raw == nil {
		raw = doc.Message.Usage
	}
	if raw == nil {
		return
	}
	u.seen = true
	if raw.Input != nil {
		u.input = *raw.Input
	}
	if raw.Output != nil {
		u.output = *raw.Output
	}
	if raw.CacheRead != nil {
		u.cacheRead = *raw.CacheRead
	}
	if raw.CacheCreate != nil {
		u.cacheCreate = *raw.CacheCreate
	}
}

type seedRawUsage struct {
	Input       *int64 `json:"input_tokens"`
	Output      *int64 `json:"output_tokens"`
	CacheRead   *int64 `json:"cache_read_input_tokens"`
	CacheCreate *int64 `json:"cache_creation_input_tokens"`
}

// seedModelRun is one independent run of the relay state machine against a
// fixed input stream read on a fixed schedule.
type seedModelRun struct {
	armed    bool
	out      strings.Builder // bytes the client received so far
	usage    seedUsageModel
	open     map[int]struct{}
	sawStop  bool
	sawError bool
	held     string
	holdFail bool
	repair   string // tail repair owed behind a held terminal
	frames   seedFrameBuffer
	fed      int // stream bytes read so far
	scanned  int // stream bytes examined for terminators; a trailing CR waits for its successor
	routed   int // stream bytes consumed as complete lines
}

// write mirrors writeFrame for dispatch blobs and the direct composers for
// raw blobs: the armed hold classifies every blob and the client receives what
// survives, dispatch blobs settle usage and lifecycle from the read.
func (m *seedModelRun) write(blob string, dispatch bool) {
	m.out.WriteString(m.holdDeliver(blob))
	if dispatch {
		m.dispatch(blob)
	}
}

// holdDeliver mirrors the armed hold's classification: an error record
// passes through and ends the stream, message_stop latches first-wins and
// withholds until release, everything else passes through unchanged.
func (m *seedModelRun) holdDeliver(blob string) string {
	if !m.armed {
		return blob
	}
	events := seedParseStream(blob)
	if len(events) == 0 {
		return blob
	}
	switch seedEventName(events[0]) {
	case "error":
		m.holdFail = true
		m.held = ""
		return blob
	case "message_stop":
		if m.held == "" && !m.holdFail {
			m.held = blob
		}
		return ""
	}
	return blob
}

// dispatch mirrors the dispatch path's settle work: usage plus lifecycle
// tracking run over every parsed event.
func (m *seedModelRun) dispatch(blob string) {
	for _, ev := range seedParseStream(blob) {
		seedNoteUsage(&m.usage, ev)
		switch seedEventName(ev) {
		case "content_block_start":
			m.trackBlock(ev.data, true)
		case "content_block_stop":
			m.trackBlock(ev.data, false)
		case "message_stop":
			m.sawStop = true
		case "error":
			m.sawError = true
		}
	}
}

// trackBlock mirrors the lifecycle decode asymmetry: a start needs its
// index field present and non-null (otherwise nothing opens), while a stop
// decodes a plain integer — an absent index stops block 0.
func (m *seedModelRun) trackBlock(data string, open bool) {
	if open {
		var doc struct {
			Index *int `json:"index"`
		}
		if json.Unmarshal([]byte(data), &doc) != nil || doc.Index == nil {
			return
		}
		m.open[*doc.Index] = struct{}{}
		return
	}
	var doc struct {
		Index int `json:"index"`
	}
	if json.Unmarshal([]byte(data), &doc) != nil {
		return
	}
	delete(m.open, doc.Index)
}

// drain mirrors the relay's read loop over an explicit read schedule: each
// read routes the lines it completed under the content bound, then bounds
// the bytes still pending after it. Only a boundary-aligned end — every
// byte consumed as a complete line — lets a decodable held frame salvage.
func (m *seedModelRun) drain(stream string, reads []int) {
	for i, n := range reads {
		m.fed += n
		if m.read(stream[:m.fed], i == len(reads)-1) {
			return
		}
	}
	if m.routed == len(stream) && m.frames.salvageable() {
		m.write(m.frames.take()+"\r\n", true)
	}
}

// read routes the lines one read completed, in order, then bounds the
// read's pending bytes — everything not yet consumed as a complete line; it
// reports whether the drain ended. A trailing CR stays pending until a
// later read — or, on the final read, the stream's end — resolves it into
// a line, after the bound was checked with it still pending.
func (m *seedModelRun) read(soFar string, last bool) bool {
	complete := soFar
	if strings.HasSuffix(soFar, "\r") {
		complete = soFar[:len(soFar)-1]
	}
	for _, line := range seedFreshLines(complete, m.routed, m.scanned) {
		if m.drainLine(line) {
			return true
		}
		m.routed += len(line)
	}
	m.scanned = len(complete)
	if len(soFar)-m.routed > seedLineLimit {
		return true
	}
	if last && len(complete) != len(soFar) {
		line := soFar[m.routed:]
		m.routed = len(soFar)
		return m.drainLine(line)
	}
	return false
}

// seedFreshLines returns the complete lines ending inside s[start:], each
// reaching back to the previous line's end — the first carries the partial
// line the earlier reads left before start.
func seedFreshLines(s string, from, start int) []string {
	fresh, _ := seedSplitLines([]byte(s[start:]))
	lines := make([]string, 0, len(fresh))
	for _, piece := range fresh {
		start += len(piece)
		lines = append(lines, s[from:start])
		from = start
	}
	return lines
}

// drainLine routes one complete line and reports whether the drain ended:
// comments forward immediately, field lines batch into frames, a blank
// separator dispatches the frame, the first delivered terminal ends it. A
// line over the content bound ends it too.
func (m *seedModelRun) drainLine(line string) bool {
	content := seedLineContent(line)
	if len(content) > seedLineLimit {
		return true
	}
	if len(content) > 0 && content[0] == ':' {
		m.write(line, true)
		return false
	}
	blank, overflow := m.frames.add(line)
	if overflow {
		return true
	}
	if !blank {
		return false
	}
	m.write(seedDispatchFrame(m.frames.take(), line), true)
	return m.sawStop || m.sawError
}

// seedDispatchFrame composes the blob a blank separator dispatches: the
// frame's field lines and the separator, plus the separator's missing LF
// when a comment forwarded out of the frame left a lone-CR line beside an
// LF separator — meeting as one CRLF they would swallow the blank line.
func seedDispatchFrame(frame, separator string) string {
	blob := frame + separator
	if strings.HasSuffix(frame, "\r") && strings.HasPrefix(separator, "\n") {
		blob += "\n"
	}
	return blob
}

// settle mirrors the relay's settle: close a torn tail, then — only when no
// terminal was delivered — close still-open blocks and synthesize the fixed
// error frame. The repair is sized on every byte handed the hold — held
// terminal included — and lands behind it on release: released wire = bare.
func (m *seedModelRun) settle() {
	delivered := m.out.String() + m.held
	if delivered != "" {
		m.repair = seedTailRepair(delivered)
		if m.held == "" {
			m.out.WriteString(m.repair)
		}
	}
	if m.sawStop || m.sawError {
		return
	}
	indices := make([]int, 0, len(m.open))
	for idx := range m.open {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		m.write("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":"+
			strconv.Itoa(idx)+"}\n\n", false)
	}
	m.write(seedSynthesizedErrorFrame, false)
}

// seedTailRepair returns the bytes closing a torn tail: two LFs for a cut
// mid-line or a hanging CR, one for a dangling line, none for a frame that
// already carries its separator.
func seedTailRepair(written string) string {
	run, hang := seedTailRun(written)
	switch {
	case run >= 2:
		return ""
	case hang || run == 0:
		return "\n\n"
	}
	return "\n"
}

// finish appends the released terminal and the repair deferred behind it.
func (m *seedModelRun) finish() string {
	if m.held != "" {
		m.out.WriteString(m.held)
		m.out.WriteString(m.repair)
	}
	return m.out.String()
}

// terminalName resolves the surviving terminal's literal name: the
// delivered one, else the synthesized error frame's.
func (m *seedModelRun) terminalName() string {
	if m.sawStop {
		return "message_stop"
	}
	return "error"
}

// seedRelayExpectation is the model's full prediction for one input stream.
type seedRelayExpectation struct {
	bare, armed        string
	prompt, completion int64
	seen               bool
	terminal           string
}

// seedModelRelay runs the independent model twice — bare writer and armed
// hold with release — over one read schedule, deriving settled usage as
// the production decoder does: prompt = input + cache read + creation,
// completion = output.
func seedModelRelay(stream string, reads []int) seedRelayExpectation {
	bare := &seedModelRun{open: map[int]struct{}{}}
	bare.drain(stream, reads)
	bare.settle()
	armed := &seedModelRun{open: map[int]struct{}{}, armed: true}
	armed.drain(stream, reads)
	armed.settle()
	return seedRelayExpectation{
		bare:       bare.finish(),
		armed:      armed.finish(),
		prompt:     bare.usage.input + bare.usage.cacheRead + bare.usage.cacheCreate,
		completion: bare.usage.output,
		seen:       bare.usage.seen,
		terminal:   bare.terminalName(),
	}
}

// seedRelayVector pins one frozen relay seed to hand-derived records: exact
// bare and released-hold bytes, settled usage counters, and the surviving
// terminal's literal name — built by hand, independent of relay and model.
type seedRelayVector struct {
	stream             string
	cuts               []int // stream offsets a read must end at; otherwise reads of seedReadCap bytes
	bare, armed        string
	prompt, completion int64
	seen               bool
	terminal           string
	records            []seedEvent // when pinned: every record a blank separator must dispatch, name and joined payload, in order
}

var seedRelayVectorsLiteral = []seedRelayVector{
	// Empty stream: only the synthesized close.
	{stream: "", bare: seedSynthesizedErrorFrame, armed: seedSynthesizedErrorFrame, terminal: "error"},
	// Comment plus separator: passthrough, no terminal, synthesized close.
	{stream: ": ping\n\n",
		bare:     ": ping\n\n" + seedSynthesizedErrorFrame,
		armed:    ": ping\n\n" + seedSynthesizedErrorFrame,
		terminal: "error"},
	// Dangling comment line: torn tail closed with one LF, then the close.
	{stream: ": ping\n",
		bare:     ": ping\n\n" + seedSynthesizedErrorFrame,
		armed:    ": ping\n\n" + seedSynthesizedErrorFrame,
		terminal: "error"},
	// Blank separators only: not torn (two terminators), just the close.
	{stream: "\n\n\n",
		bare:     "\n\n\n" + seedSynthesizedErrorFrame,
		armed:    "\n\n\n" + seedSynthesizedErrorFrame,
		terminal: "error"},
	// Dangling lone CR: hanging tail closed with two LFs, then the close.
	{stream: "\r",
		bare:     "\r\n\n" + seedSynthesizedErrorFrame,
		armed:    "\r\n\n" + seedSynthesizedErrorFrame,
		terminal: "error"},
	// Complete terminal frames dispatch verbatim and end the message.
	{stream: seedStopRecord, bare: seedStopRecord, armed: seedStopRecord, terminal: "message_stop"},
	{stream: "data: {\"type\":\"message_stop\"}\n\n",
		bare:     "data: {\"type\":\"message_stop\"}\n\n",
		armed:    "data: {\"type\":\"message_stop\"}\n\n",
		terminal: "message_stop"},
	{stream: seedErrorRecord, bare: seedErrorRecord, armed: seedErrorRecord, terminal: "error"},
	// A boundary-aligned decodable data line missing only its separator is
	// salvaged with CRLF; the lone-CR line terminator plus the CRLF leaves
	// the tail settled (two terminators), so nothing else is appended.
	{stream: "data: {\"type\":\"message_stop\"}\r",
		bare:     "data: {\"type\":\"message_stop\"}\r\r\n",
		armed:    "data: {\"type\":\"message_stop\"}\r\r\n",
		terminal: "message_stop"},
	// A buffered event line without a data line is not salvageable: withheld.
	{stream: "event: message_stop\n",
		bare:     seedSynthesizedErrorFrame,
		armed:    seedSynthesizedErrorFrame,
		terminal: "error"},
	// A cut partial line is withheld entirely.
	{stream: "data: {\"type\":\"mess\"",
		bare:     seedSynthesizedErrorFrame,
		armed:    seedSynthesizedErrorFrame,
		terminal: "error"},
	// Interleaved comment, decodable start frame, then a cut partial: the
	// torn partial vetoes the salvage, so only the comment forwards and no
	// block was delivered (no synthesized stop).
	{stream: ": ka\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2}\ndata: {\"type\":\"content_block_delta\"",
		bare:     ": ka\n\n" + seedSynthesizedErrorFrame,
		armed:    ": ka\n\n" + seedSynthesizedErrorFrame,
		terminal: "error"},
	// A delivered content_block_start with no content_block_stop and no
	// terminal: the delivered block is closed in ascending index order and
	// the fixed error frame ends the stream.
	{stream: "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2}\n\n",
		bare:     "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2}\n\n" + seedStopFrameTwo + seedSynthesizedErrorFrame,
		armed:    "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":2}\n\n" + seedStopFrameTwo + seedSynthesizedErrorFrame,
		terminal: "error"},
	// Index decode asymmetry: a START without an index field opens nothing
	// (no stop is synthesized for it).
	{stream: "event: content_block_start\ndata: {\"type\":\"content_block_start\"}\n\n",
		bare:     "event: content_block_start\ndata: {\"type\":\"content_block_start\"}\n\n" + seedSynthesizedErrorFrame,
		armed:    "event: content_block_start\ndata: {\"type\":\"content_block_start\"}\n\n" + seedSynthesizedErrorFrame,
		terminal: "error"},
	// A null index is the same: no block opens, nothing is closed.
	{stream: "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":null}\n\n",
		bare:     "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":null}\n\n" + seedSynthesizedErrorFrame,
		armed:    "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":null}\n\n" + seedSynthesizedErrorFrame,
		terminal: "error"},
	// An explicit zero index DOES open block 0.
	{stream: "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0}\n\n",
		bare:     "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0}\n\n" + seedStopFrameZero + seedSynthesizedErrorFrame,
		armed:    "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0}\n\n" + seedStopFrameZero + seedSynthesizedErrorFrame,
		terminal: "error"},
	// A STOP decodes a plain integer: with blocks 0 and 5 open, an
	// absent index deletes block 0 and block 5 is closed synthesized.
	{stream: "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":5}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\"}\n\n",
		bare: "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":5}\n\n" +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\"}\n\n" +
			seedStopFrameFive + seedSynthesizedErrorFrame,
		armed: "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0}\n\n" +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":5}\n\n" +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\"}\n\n" +
			seedStopFrameFive + seedSynthesizedErrorFrame,
		terminal: "error"},
	// Billed usage: message_start 5/2 replaced by message_delta 7/3; the
	// synthesized close follows (no terminal).
	{stream: seedUsage73Stream,
		bare:   seedUsage73Stream + seedSynthesizedErrorFrame,
		armed:  seedUsage73Stream + seedSynthesizedErrorFrame,
		prompt: 7, completion: 3, seen: true,
		terminal: "error"},
	// Signed negative counters: the decoder accepts and settles them
	// verbatim.
	{stream: "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":-4,\"output_tokens\":2}}}\n\n",
		bare:   "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":-4,\"output_tokens\":2}}}\n\n" + seedSynthesizedErrorFrame,
		armed:  "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":-4,\"output_tokens\":2}}}\n\n" + seedSynthesizedErrorFrame,
		prompt: -4, completion: 2, seen: true,
		terminal: "error"},
	// Unparsable usage payload: dropped, no usage source.
	{stream: "data: {bad\n\n",
		bare:     "data: {bad\n\n" + seedSynthesizedErrorFrame,
		armed:    "data: {bad\n\n" + seedSynthesizedErrorFrame,
		terminal: "error"},
	// Unparsable data under a usage-bearing event name: dropped.
	{stream: "event: message_start\ndata: not-json\n\n",
		bare:     "event: message_start\ndata: not-json\n\n" + seedSynthesizedErrorFrame,
		armed:    "event: message_start\ndata: not-json\n\n" + seedSynthesizedErrorFrame,
		terminal: "error"},
	// Non-terminal event types are ignored by usage and lifecycle.
	{stream: "event: ping\ndata: {\"type\":\"ping\",\"vendor_exotic\":1}\n\n",
		bare:     "event: ping\ndata: {\"type\":\"ping\",\"vendor_exotic\":1}\n\n" + seedSynthesizedErrorFrame,
		armed:    "event: ping\ndata: {\"type\":\"ping\",\"vendor_exotic\":1}\n\n" + seedSynthesizedErrorFrame,
		terminal: "error"},
	// Terminal order: the first delivered terminal ends the drain; later
	// records are never pulled.
	{stream: seedStopRecord + seedErrorRecord,
		bare: seedStopRecord, armed: seedStopRecord, terminal: "message_stop"},
	{stream: seedErrorRecord + seedStopRecord,
		bare: seedErrorRecord, armed: seedErrorRecord, terminal: "error"},
	{stream: seedStopRecord + seedStopRecord,
		bare: seedStopRecord, armed: seedStopRecord, terminal: "message_stop"},
	// CRLF dialect frames whole and dispatches on the CRLF separator.
	{stream: "event: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n",
		bare:     "event: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n",
		armed:    "event: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n",
		terminal: "message_stop"},
	// Lone-CR dialect: every line terminates, the final CR is the separator.
	{stream: "event: message_stop\rdata: {\"type\":\"message_stop\"}\r\r",
		bare:     "event: message_stop\rdata: {\"type\":\"message_stop\"}\r\r",
		armed:    "event: message_stop\rdata: {\"type\":\"message_stop\"}\r\r",
		terminal: "message_stop"},
	// Salvaged usage frame: message_start on a lone-CR line, boundary-
	// aligned end, settled usage, synthesized close.
	{stream: "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\r",
		bare:   "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\r\r\n" + seedSynthesizedErrorFrame,
		armed:  "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\r\r\n" + seedSynthesizedErrorFrame,
		prompt: 1, completion: 0, seen: true,
		terminal: "error"},
	// Unknown field lines ride the frame verbatim; content_block_stop only
	// untracks, it never terminates.
	{stream: "id: 7\nretry: 10\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		bare:     "id: 7\nretry: 10\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" + seedSynthesizedErrorFrame,
		armed:    "id: 7\nretry: 10\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" + seedSynthesizedErrorFrame,
		terminal: "error"},
	// The full canonical stream: comment, usage-bearing frames, stop; the
	// armed hold releases a byte-identical stream.
	{stream: seedStreamPayload,
		bare:   seedStreamPayload,
		armed:  seedStreamPayload,
		prompt: 7, completion: 3, seen: true,
		terminal: "message_stop"},
	// Data-field join, empty first field: every data field contributes a
	// value, so "data:\ndata: [DONE]" joins to "\n[DONE]" — neither the
	// sentinel nor JSON — and a boundary-aligned end does NOT salvage it.
	{stream: "data:\ndata: [DONE]\n",
		bare:     seedSynthesizedErrorFrame,
		armed:    seedSynthesizedErrorFrame,
		terminal: "error"},
	// Data-field join, multiline JSON: the joined payload decodes, so the
	// boundary-aligned end salvages the frame with CRLF and the payload's
	// type member ends the stream.
	{stream: "data: {\"type\":\ndata: \"message_stop\"}\n",
		bare:     "data: {\"type\":\ndata: \"message_stop\"}\n\r\n",
		armed:    "data: {\"type\":\ndata: \"message_stop\"}\n\r\n",
		terminal: "message_stop"},
	// Data-field join, multiline non-decodable: "{\n[DONE]" is neither
	// sentinel nor JSON, so the frame is dropped.
	{stream: "data: {\ndata: [DONE]\n",
		bare:     seedSynthesizedErrorFrame,
		armed:    seedSynthesizedErrorFrame,
		terminal: "error"},
	// The bare sentinel is the exact terminator, so the frame is salvaged;
	// [DONE] is not an Anthropic terminal, so the synthesized close follows.
	{stream: "data: [DONE]\n",
		bare:     "data: [DONE]\n\r\n" + seedSynthesizedErrorFrame,
		armed:    "data: [DONE]\n\r\n" + seedSynthesizedErrorFrame,
		terminal: "error"},
	// A data field without a colon is still an empty data field, so the
	// join is "\n[DONE]" again: nothing is salvaged.
	{stream: "data\ndata: [DONE]\n",
		bare:     seedSynthesizedErrorFrame,
		armed:    seedSynthesizedErrorFrame,
		terminal: "error"},
	// An arbitrary non-SSE byte buffers as a partial line and is withheld.
	{stream: "z",
		bare:     seedSynthesizedErrorFrame,
		armed:    seedSynthesizedErrorFrame,
		terminal: "error"},
	// CRLF dialect split across reads — the CR ends one read, its LF opens
	// the next: the boundary leaves the CR pending, the next read pairs it,
	// and the frame dispatches whole.
	{stream: "data: {\"type\":\"message_stop\"}\r\n\n", cuts: []int{len(`data: {"type":"message_stop"}`) + 1},
		bare:     "data: {\"type\":\"message_stop\"}\r\n\n",
		armed:    "data: {\"type\":\"message_stop\"}\r\n\n",
		terminal: "message_stop"},
	// A comment forwarded between a lone-CR data line and its separator
	// leaves the client's data line ending in CR beside the separator LF —
	// one CRLF terminator, not two — so the frame takes one more LF. Behind
	// the armed hold that LF rides inside the held record: the released
	// wire equals the bare one.
	{stream: "data: {\"type\":\"message_stop\"}\r:c\n\n",
		bare:     ":c\ndata: {\"type\":\"message_stop\"}\r\n\n",
		armed:    ":c\ndata: {\"type\":\"message_stop\"}\r\n\n",
		terminal: "message_stop"},
	// A comment forwarded ahead of an already complete terminal frame: the
	// relay hands the hold the comment and the whole frame, so no repair is
	// owed behind the release and the wire is the literal.
	{stream: ":c\ndata: {\"type\":\"message_stop\"}\n\n",
		bare:     ":c\ndata: {\"type\":\"message_stop\"}\n\n",
		armed:    ":c\ndata: {\"type\":\"message_stop\"}\n\n",
		terminal: "message_stop"},
	// The same lone-CR line, comment and separator ahead of a complete
	// error record: the closed start frame dispatches on its own boundary
	// before the error record — two records, two payloads, not one joined.
	{stream: seedInterleavedComment + seedErrorRecord,
		bare:     seedInterleavedClosed + seedErrorRecord,
		armed:    seedInterleavedClosed + seedErrorRecord,
		prompt:   7,
		seen:     true,
		terminal: "error",
		records: []seedEvent{
			{data: `{"type":"message_start","message":{"usage":{"input_tokens":7}}}`},
			{name: "error", data: `{"type":"error","error":{"type":"api_error","message":"seed"}}`},
		}},
}

// seedLimitVectors pins the SSE buffering boundary with L = seedLineLimit:
// a completed line's content is bounded by L, the bytes still pending after
// a read are bounded by L, and a frame by its bytes including the separator.
func seedLimitVectors() []seedRelayVector {
	L := seedLineLimit
	exact := "data: {\"type\":\"message_stop\",\"pad\":\"" + strings.Repeat("x", L-40) + "\"}\n\n"
	// A comment whose content is exactly L bytes.
	c := ":" + strings.Repeat("x", L-1)
	passCRLF := c + "\r\n\n" + seedSynthesizedErrorFrame
	passLookahead := c + "\r:q\n\n" + seedSynthesizedErrorFrame
	return []seedRelayVector{
		// Comment content is 1+L bytes: over the completed-line bound.
		{stream: ":" + strings.Repeat("x", L) + "\n",
			bare:     seedSynthesizedErrorFrame,
			armed:    seedSynthesizedErrorFrame,
			terminal: "error"},
		// A field line of L-1 content bytes fits; the separator makes the
		// frame L+1 bytes, over the frame bound.
		{stream: strings.Repeat("x", L-1) + "\n\n",
			bare:     seedSynthesizedErrorFrame,
			armed:    seedSynthesizedErrorFrame,
			terminal: "error"},
		// Terminal frame of exactly L bytes (40 fixed + L-40 padding):
		// delivered whole.
		{stream: exact, bare: exact, armed: exact, terminal: "message_stop"},
		// Comment content is exactly L bytes and its CRLF arrives in one
		// read: the CR is resolved when the read ends, so no pending byte
		// is charged — the comment passes and the dangling CRLF line takes
		// one LF before the close.
		{stream: c + "\r\n", bare: passCRLF, armed: passCRLF, terminal: "error"},
		// Same content, lone CR resolved by the next byte (not an LF) in
		// the same read: two comment lines pass, the second takes one LF.
		{stream: c + "\r:q\n", bare: passLookahead, armed: passLookahead, terminal: "error"},
		// Comment content is exactly L bytes and the stream ends on its CR:
		// the CR is still pending at the final read, so content plus that
		// byte is over the pending bound.
		{stream: c + "\r",
			bare:     seedSynthesizedErrorFrame,
			armed:    seedSynthesizedErrorFrame,
			terminal: "error"},
		// Comment content is exactly L bytes, its CRLF split across reads —
		// the CR ends one read, the LF opens the next: the CR is pending at
		// the read boundary, content plus that byte is over the pending
		// bound, and nothing is delivered.
		{stream: c + "\r\n", cuts: []int{L + 1},
			bare:     seedSynthesizedErrorFrame,
			armed:    seedSynthesizedErrorFrame,
			terminal: "error"},
	}
}

// seedRelayVectors is the frozen vector set: the literal seeds plus the
// buffering-boundary fixtures, built on first use so unrelated gateway
// tests never pay for the megabyte fixtures.
var (
	seedRelayVectorsOnce sync.Once
	seedRelayVectorsAll  []seedRelayVector
)

func seedRelayVectors() []seedRelayVector {
	seedRelayVectorsOnce.Do(func() {
		seedRelayVectorsAll = append(append([]seedRelayVector{}, seedRelayVectorsLiteral...), seedLimitVectors()...)
	})
	return seedRelayVectorsAll
}

// seedRelayVectorsFor reports the frozen vectors pinning a stream — more
// than one when the same bytes are pinned on several read schedules.
func seedRelayVectorsFor(stream string) []seedRelayVector {
	var found []seedRelayVector
	for _, vector := range seedRelayVectors() {
		if vector.stream == stream {
			found = append(found, vector)
		}
	}
	return found
}

// seedReadCap bounds every read the test reader offers, so the relay's
// buffered line reader hands each scheduled read through whole.
const seedReadCap = 1 << 10

// seedChunkReader yields one stream on an explicit read schedule: one Read
// per listed size, so every read boundary the relay sees is named here.
type seedChunkReader struct {
	stream string
	reads  []int
}

func (r *seedChunkReader) Read(p []byte) (int, error) {
	if len(r.reads) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.stream[:min(r.reads[0], len(p))])
	r.reads, r.stream = r.reads[1:], r.stream[n:]
	return n, nil
}

// seedReadSchedule lists the read sizes of an n-byte stream: reads of
// seedReadCap bytes, each cut (a stream offset a read must end at) honored,
// so a terminator can be split from its successor on purpose.
func seedReadSchedule(n int, cuts []int) []int {
	var reads []int
	for pos := 0; pos < n; {
		end := pos + seedReadCap
		for _, cut := range cuts {
			if cut > pos && cut < end {
				end = cut
			}
		}
		if end > n {
			end = n
		}
		reads = append(reads, end-pos)
		pos = end
	}
	return reads
}

// seedBrief renders a compact description of a possibly megabyte-scale
// fixture for failure messages.
func seedBrief(s string) string {
	if len(s) <= 96 {
		return strconv.Quote(s)
	}
	return fmt.Sprintf("%s... (%d bytes, sha256 %x)", strconv.Quote(s[:48]), len(s), sha256.Sum256([]byte(s)))
}

// seedRequireSameBytes asserts byte equality, comparing long values by
// length then digest so a failure never dumps megabytes.
func seedRequireSameBytes(t *testing.T, want, got, label string) {
	t.Helper()
	if len(want) <= 4096 && len(got) <= 4096 {
		require.Equal(t, want, got, "%s: want %s", label, seedBrief(want))
		return
	}
	require.Len(t, got, len(want), "%s: length mismatch, want %d bytes", label, len(want))
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(want))), fmt.Sprintf("%x", sha256.Sum256([]byte(got))),
		"%s: bytes mismatch, want %s", label, seedBrief(want))
}

// seedRequireSingleTerminal asserts the terminal canon with literal event
// names over the records a blank separator dispatched: exactly one terminal
// record, the expected one — zero terminals, one left unterminated at the
// stream's end, two stops, or a stop-after-error all fail.
func seedRequireSingleTerminal(t *testing.T, delivered, want string) {
	t.Helper()
	var terminals []string
	for _, ev := range seedCompletedRecords(delivered) {
		if name := seedEventName(ev); name == "message_stop" || name == "error" {
			terminals = append(terminals, name)
		}
	}
	require.Len(t, terminals, 1, "delivered stream must carry exactly one blank-dispatched terminal record: %s", seedBrief(delivered))
	require.Equal(t, want, terminals[0], "unexpected surviving terminal: %s", seedBrief(delivered))
}

// seedUsageSource is the literal usage-source value the relay settles for a
// stream that did (or did not) carry a parsable usage payload.
func seedUsageSource(seen bool) string {
	if seen {
		return "provider"
	}
	return "none"
}

func assertRelayModelMatchesVector(t *testing.T, expected seedRelayVector, actual seedRelayExpectation, label string) {
	t.Helper()
	seedRequireSameBytes(t, expected.bare, actual.bare, "model bare output vs hand-derived vector for "+label)
	seedRequireSameBytes(t, expected.armed, actual.armed, "model armed output vs hand-derived vector for "+label)
	require.Equal(t, expected.prompt, actual.prompt, "model prompt usage must match the hand-derived vector for %s", label)
	require.Equal(t, expected.completion, actual.completion, "model completion usage must match the hand-derived vector for %s", label)
	require.Equal(t, expected.seen, actual.seen, "model usage source must match the hand-derived vector for %s", label)
	require.Equal(t, expected.terminal, actual.terminal, "model terminal must match the hand-derived vector for %s", label)
}

// seedCheckRelaySeed drives relayAnthropicSSE bare and armed-with-release
// over one stream and read schedule and checks both runs against the model;
// a frozen vector's model run is first pinned to its hand-derived records.
func seedCheckRelaySeed(t *testing.T, stream string, cuts []int, vector *seedRelayVector) {
	t.Helper()
	label := "relay seed " + seedBrief(stream)
	if len(cuts) > 0 {
		label += fmt.Sprintf(" read cuts %v", cuts)
	}
	reads := seedReadSchedule(len(stream), cuts)
	want := seedModelRelay(stream, reads)
	if vector != nil {
		assertRelayModelMatchesVector(t, *vector, want, label)
	}

	bare := httptest.NewRecorder()
	usage, err := relayAnthropicSSE(bare, &seedChunkReader{stream: stream, reads: reads})
	require.NoError(t, err)
	seedRequirePinnedRecords(t, vector, bare.Body.String(), "bare", label)
	seedRequireSameBytes(t, want.bare, bare.Body.String(), "bare relay output vs independent model for "+label)

	armed := httptest.NewRecorder()
	hold := seedArmedHold(armed)
	armedUsage, err := relayAnthropicSSE(hold, &seedChunkReader{stream: stream, reads: reads})
	require.NoError(t, err)
	hold.release()
	seedRequirePinnedRecords(t, vector, armed.Body.String(), "released-hold", label)
	seedRequireSameBytes(t, want.armed, armed.Body.String(), "released-hold output vs independent model for "+label)

	require.Equal(t, want.prompt, usage.PromptTokens, "settled prompt usage must match the independent model for %s", label)
	require.Equal(t, want.completion, usage.CompletionTokens, "settled completion usage must match the independent model for %s", label)
	require.Equal(t, seedUsageSource(want.seen), usage.Source, "usage source must be the literal value the independent model settles for %s", label)
	require.Equal(t, usage, armedUsage, "the armed run must settle the same usage as the bare one for %s", label)
	seedRequireSingleTerminal(t, bare.Body.String(), want.terminal)
	seedRequireSingleTerminal(t, armed.Body.String(), want.terminal)
}

// seedRequirePinnedRecords asserts, for a vector that pins them, every
// record a blank separator dispatched — each name and joined payload — so a
// record lost into its neighbour fails even when the stream still ends on
// one terminal.
func seedRequirePinnedRecords(t *testing.T, vector *seedRelayVector, delivered, run, label string) {
	t.Helper()
	if vector == nil || vector.records == nil {
		return
	}
	require.Equal(t, vector.records, seedCompletedRecords(delivered),
		"%s relay must dispatch each pinned record on its own boundary for %s", run, label)
}

// seedRunRelaySeed checks a stream on the cap-sized read schedule, or on
// each read schedule its frozen vectors pin.
func seedRunRelaySeed(t *testing.T, stream string) {
	t.Helper()
	vectors := seedRelayVectorsFor(stream)
	if len(vectors) == 0 {
		seedCheckRelaySeed(t, stream, nil, nil)
		return
	}
	for i := range vectors {
		seedCheckRelaySeed(t, stream, vectors[i].cuts, &vectors[i])
	}
}

// fuzzSeedNativeMessagesSeedRelay checks relayAnthropicSSE against the model
// for arbitrary SSE streams — bare and armed — byte-exact in output, settled
// usage counters and source, and one blank-dispatched terminal; frozen seeds
// pin records/scenarios.
func fuzzSeedNativeMessagesSeedRelay(f *fuzzSeedRegistrar) {
	added := map[string]bool{}
	for _, vector := range seedRelayVectors() {
		if !added[vector.stream] {
			f.Add(append([]byte{seedScenarioRelay}, vector.stream...))
			added[vector.stream] = true
		}
	}
	for code := seedScenarioHoldSeams; code < seedScenarioSentinel; code++ {
		f.Add([]byte{code})
	}

	f.Fuzz(func(t *testing.T, blob []byte) {
		t.Helper()
		switch {
		case len(blob) == 0 || blob[0] == seedScenarioRelay:
			var stream []byte
			if len(blob) > 0 {
				stream = blob[1:]
			}
			seedRunRelaySeed(t, string(stream))
		case blob[0] < seedScenarioSentinel:
			seedRunScenario(t, blob[0])
		default:
			seedRunRelaySeed(t, string(blob))
		}
	})
}

// seedHoldSeamScenario: a second success terminal while the first is
// buffered at the seam is dropped, a success after a forwarded failure is
// dropped, event-less records pass through — never two terminals.
func seedHoldSeamScenario(t *testing.T) {
	t.Helper()
	t.Run("duplicate while held", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h := seedArmedHold(rec)
		n, err := h.Write([]byte(seedStopRecord))
		require.NoError(t, err)
		require.Equal(t, len(seedStopRecord), n)
		require.Empty(t, rec.Body.String(), "first success terminal must be held")
		require.NotEmpty(t, h.held)

		n, err = h.Write([]byte(seedStopRecord))
		require.NoError(t, err)
		require.Equal(t, len(seedStopRecord), n)
		require.Empty(t, rec.Body.String(), "post-terminal duplicate must be dropped")

		h.release()
		require.Equal(t, seedStopRecord, rec.Body.String(), "release must deliver the held terminal exactly once")
	})

	t.Run("success after failure dropped", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h := seedArmedHold(rec)
		_, err := h.Write([]byte(seedErrorRecord))
		require.NoError(t, err)
		require.Equal(t, seedErrorRecord, rec.Body.String(), "failure terminal passes through")
		require.True(t, h.failureSeen())

		_, err = h.Write([]byte(seedStopRecord))
		require.NoError(t, err)
		require.Equal(t, seedErrorRecord, rec.Body.String(), "late success terminal after failure must be dropped")
		h.release()
		require.Equal(t, seedErrorRecord, rec.Body.String())
	})

	t.Run("zero-event passthrough", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h := seedArmedHold(rec)
		for _, blob := range []string{": ping\n\n", "\r\n", "\n\n"} {
			n, err := h.Write([]byte(blob))
			require.NoError(t, err)
			require.Equal(t, len(blob), n)
		}
		require.Equal(t, ": ping\n\n\r\n\n\n", rec.Body.String())
		require.Empty(t, h.held, "no terminal may be held for event-less records")
	})
}

// seedRelayWriteSeamScenario: an empty blob is a no-op; a failed
// content_block_start write latches werr so the follow-up stop is never
// attempted (one write, zero flushes); usage still settles from the read.
func seedRelayWriteSeamScenario(t *testing.T) {
	t.Helper()
	none := &seedCountingWriter{}
	newAnthStreamRelay(none).writeFrame(nil)
	require.Equal(t, 0, none.writes, "an empty frame must attempt no write")
	require.Equal(t, 0, none.flushes, "an empty frame must not flush")
	require.Empty(t, none.Body.String())

	latch := &seedCountingWriter{failEvery: true}
	rl := newAnthStreamRelay(latch)
	rl.writeFrame([]byte("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0}\n\n"))
	rl.writeFrame([]byte(seedStopRecord))
	require.Equal(t, 1, latch.writes, "the first failed write must be the only attempted write")
	require.Equal(t, 0, latch.flushes, "a failed write must not reach the flush")
	require.ErrorIs(t, rl.werr, errClientGoneWrite)

	rl.writeFrame([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":4}}}\n\n"))
	require.ErrorIs(t, rl.werr, errClientGoneWrite, "the latch must hold")
	require.Equal(t, 1, latch.writes, "writes must stop after the latch")
	require.Equal(t, 0, latch.flushes)
	require.Equal(t, int64(4), rl.acc.input, "usage settles from what was read")
	require.Empty(t, rl.lifecycle.open, "lifecycle tracks only client-delivered events")
}

// seedRelayTailSeamScenario: a lone-CR-pending event settles at the drain's
// end (Flush feeds usage), the missing terminal synthesizes the in-protocol
// close, and a failing writer aborts mid-close yet still flushes.
func seedRelayTailSeamScenario(t *testing.T) {
	t.Helper()
	const deltaFrame = "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":7}}\r"

	ok := httptest.NewRecorder()
	tail := &ssePassthroughTail{w: ok}
	rl := newAnthStreamRelay(tail)
	events := rl.parser.Feed([]byte(deltaFrame))
	require.Empty(t, events, "the lone-CR separator must leave the event pending, not dispatched")

	usage, err := rl.settle(tail)
	require.NoError(t, err)
	require.Equal(t, int64(7), usage.CompletionTokens, "the settle flush must settle the pending delta's usage")
	require.Equal(t, int64(0), usage.PromptTokens)
	require.False(t, rl.lifecycle.terminal(), "message_delta is not a terminal")
	require.Contains(t, ok.Body.String(), "event: error", "a stream ending without a terminal must be closed in-protocol")

	failing := &seedCountingWriter{failEvery: true}
	failTail := &ssePassthroughTail{w: failing}
	rlFail := newAnthStreamRelay(failTail)
	require.Empty(t, rlFail.parser.Feed([]byte(deltaFrame)), "the failing arm holds the event pending too")
	_, _ = rlFail.settle(failTail)
	require.Equal(t, 1, failing.writes, "a failed chunk must abort the close at its first write")
	require.Equal(t, 1, failing.flushes, "the final frame's write failure does not early-return; the close still flushes")
}

// seedCloseSeamScenario: a client write panic is contained; a failed stop
// write ends the close (no stacked error frame, no flush); a successful
// close emits the fixed error frame then exactly one flush.
func seedCloseSeamScenario(t *testing.T) {
	t.Helper()
	gone := &seedPanicWriter{}
	require.NotPanics(t, func() {
		closeOpenAnthropicBlocks(gone, nil, map[int]struct{}{3: {}})
	})
	require.Equal(t, 1, gone.writes, "the panicking write must be attempted and contained, not avoided")

	stopAttempt := &seedCountingWriter{failEvery: true}
	closeOpenAnthropicBlocks(stopAttempt, stopAttempt, map[int]struct{}{0: {}, 1: {}})
	require.Equal(t, 1, stopAttempt.writes, "after a failed stop write no further frames may be attempted")
	require.Equal(t, 0, stopAttempt.flushes, "a failed close write must not flush")

	// Map iteration order is random: the exact body pins ascending output.
	unsorted := &seedCountingWriter{}
	closeOpenAnthropicBlocks(unsorted, unsorted, map[int]struct{}{9: {}, 5: {}, 2: {}})
	require.Equal(t, seedStopFrameTwo+seedStopFrameFive+
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":9}\n\n"+
		seedSynthesizedErrorFrame, unsorted.Body.String(),
		"open blocks must close in ascending index order regardless of map order")

	errorAttempt := &seedCountingWriter{}
	closeOpenAnthropicBlocks(errorAttempt, errorAttempt, nil)
	require.Equal(t, seedSynthesizedErrorFrame, errorAttempt.Body.String(), "the bare close writes exactly the fixed error frame")
	require.Equal(t, 1, errorAttempt.flushes, "a successful close flushes exactly once")

	acctFail := &seedCountingWriter{failEvery: true}
	writeAnthropicStreamAccountingFailure(acctFail)
	require.Equal(t, 1, acctFail.writes, "the accounting-failure close stops at its first failed write")
	require.Equal(t, 0, acctFail.flushes, "a failed accounting write must not flush")
	acctOK := &seedCountingWriter{}
	writeAnthropicStreamAccountingFailure(acctOK)
	require.Equal(t, seedAccountingFailureFrame, acctOK.Body.String(), "the accounting-failure frame is fixed")
	require.Equal(t, 1, acctOK.flushes, "a successful accounting close flushes exactly once")
}

// TestMessagesNativeSeedBlocks_UsageNoteMalformedDropped: a usage event
// whose data is not JSON is dropped — no usage source, no synthesized
// counters.
func TestMessagesNativeSeedBlocks_UsageNoteMalformedDropped(t *testing.T) {
	var u anthStreamUsage
	u.note(apiformat.SSEEvent{Event: "message_delta", Data: "{not-json"})
	require.Equal(t, provider.UsageSourceNone, u.usage().Source)

	u.note(apiformat.SSEEvent{Event: "message_start", Data: `{"type":"message_start","message":{"usage":{"input_tokens":9}}}`})
	usage := u.usage()
	require.NotEqual(t, provider.UsageSourceNone, usage.Source)
	require.Equal(t, "provider", usage.Source, "a parsable usage payload must settle the provider source")
	require.Equal(t, int64(9), usage.PromptTokens)
}

// seedTaskingRefusalScenario: a malformed X-Yabanin-Task header refuses in
// admission with 400, zero upstream arrivals, zero events.
func seedTaskingRefusalScenario(t *testing.T) {
	t.Helper()
	server := seedNeverUpstream(t)
	gw := nativeMessagesGateway(t, server.URL)

	published := 0
	restore := observeEvent(func(*eventpub.Event) { published++ })
	defer restore()
	rec := seedPostMessagesWithHeader(t, gw,
		`{"model":"claude-3-5-sonnet","max_tokens":1,"messages":[{"role":"user","content":"seed"}]}`,
		"X-Yabanin-Task", "bad task!")
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "X-Yabanin-Task must match")
	require.Zero(t, published, "a tasking refusal must not publish analytics events")
}

// seedPoolUnwiredScenario: an admitted request on a gateway without an
// upstream pool answers the 502 fail-closed envelope.
func seedPoolUnwiredScenario(t *testing.T) {
	t.Helper()
	server := seedNeverUpstream(t)
	gw := nativeMessagesGateway(t, server.URL)
	gw.pool = nil

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":1,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "upstream is not configured")
}

// seedRouteHintScenario: an enforce-mode route hint naming a foreign
// provider refuses the single-candidate native pipeline with 400 before
// any reservation or provider dial.
func seedRouteHintScenario(t *testing.T) {
	t.Helper()
	server := seedNeverUpstream(t)
	gw := nativeMessagesGateway(t, server.URL)
	gw.policyRuntime = seedMessagesRuntime(t, routeHintYAML("seed-hint", "openai"))

	rec := postMessagesForOrg(t, gw,
		`{"model":"claude-3-5-sonnet","max_tokens":1,"messages":[{"role":"user","content":"seed"}]}`, testOrg)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "no fallback chain to reorder")
}

// seedReservationScenario: an enforce-mode reservation admission with no
// rate source refuses the unpriced model with 403 before any provider dial.
func seedReservationScenario(t *testing.T) {
	t.Helper()
	server := seedNeverUpstream(t)
	gw := nativeMessagesGateway(t, server.URL)
	gw.admission = budget.NewAdmission(nil, budget.ScopedRateSource{}, gw.log,
		"seed-blk", budget.ModeEnforce, g2EnforceLoader, budget.AdmissionConfig{})

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":1,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "model pricing unavailable")
}

// seedClientRefusalScenario: a model whose upstream URL fails pool
// validation refuses with the 502 client envelope before any client is
// built.
func seedClientRefusalScenario(t *testing.T) {
	t.Helper()
	server := seedNeverUpstream(t)
	gw := responsesTestGateway(t, server.URL)
	gw.res = stubModelResolver{
		"claude-3-5-sonnet": {
			ModelName:      "claude-upstream",
			Provider:       "anthropic",
			UpstreamURL:    (&url.URL{Scheme: "http", Host: "blocked.invalid", User: url.UserPassword("fixture", "fixture")}).String(),
			UpstreamAPIKey: "seed-key",
			Enabled:        true,
		},
	}

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":1,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "failed to initialise upstream client")
}

// seedPostDenyScenario: the post-upstream deny answers 400 with the policy
// envelope, the trigger never reaches the client, and exactly one
// request.failed event is billed with the upstream usage verbatim.
func seedPostDenyScenario(t *testing.T) {
	t.Helper()
	up := seedJSONUpstream(t, http.StatusOK, "application/json",
		`{"id":"msg_seed","type":"message","role":"assistant","model":"claude-upstream",`+
			`"content":[{"type":"text","text":"answer with seedleak inside"}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":5,"output_tokens":2}}`)
	gw := nativeMessagesGateway(t, up.URL)
	gw.policyRuntime = seedMessagesRuntime(t, r011PostUpstreamYAML(r011DenyWordStep("seedleak")))

	var failed, billedIn, billedOut = 0, int64(0), int64(0)
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint == "messages" && e.EventType == "request.failed" {
			failed++
			billedIn, billedOut = e.TokensIn, e.TokensOut
		}
	})
	t.Cleanup(restore)

	rec := postMessagesForOrg(t, gw,
		`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`, testOrg)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "seedleak")
	require.Contains(t, rec.Body.String(), "blocked by organization policy")
	require.Equal(t, 1, failed, "the denial must settle exactly one request.failed event")
	require.Equal(t, int64(5), billedIn, "the denial must bill the upstream input usage verbatim")
	require.Equal(t, int64(2), billedOut, "the denial must bill the upstream output usage verbatim")

	store := gw.invocations.(*fakeInvocationStore)
	require.Equal(t, 1, store.factsCalls, "the denial must attempt exactly one durable terminal-facts commit")
	require.Len(t, store.facts, 1, "a healthy store must retain the denial facts")
	require.Equal(t, "5", store.facts[0].Fields["tokens_in"], "the retained facts must carry the settled input usage")
	require.Equal(t, "2", store.facts[0].Fields["tokens_out"], "the retained facts must carry the settled output usage")
	require.Equal(t, "request.failed", store.facts[0].Fields["event_type"], "the retained facts must carry the terminal kind")
}

// seedPostDenyFactsFaultScenario: a failed terminal-facts commit under a
// denial is log-only — the client envelope stays the 400 policy refusal,
// the commit was attempted exactly once, and the event stays withheld.
func seedPostDenyFactsFaultScenario(t *testing.T) {
	t.Helper()
	up := seedJSONUpstream(t, http.StatusOK, "application/json",
		`{"id":"msg_seed","type":"message","role":"assistant","model":"claude-upstream",`+
			`"content":[{"type":"text","text":"answer with seedleak inside"}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":5,"output_tokens":2}}`)
	gw := nativeMessagesGateway(t, up.URL)
	gw.policyRuntime = seedMessagesRuntime(t, r011PostUpstreamYAML(r011DenyWordStep("seedleak")))
	store := &fakeInvocationStore{factsErr: errors.New("seed: facts store down")}
	gw.invocations = store

	var failed int
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint == "messages" && e.EventType == "request.failed" {
			failed++
		}
	})
	t.Cleanup(restore)

	rec := postMessagesForOrg(t, gw,
		`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`, testOrg)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "seedleak")
	require.Contains(t, rec.Body.String(), "blocked by organization policy")
	require.Equal(t, 0, failed, "the failed durable commit withholds the consumer event")
	require.Equal(t, 1, store.factsCalls, "the commit must be attempted exactly once")
	require.Empty(t, store.facts, "the failed commit must withhold the terminal facts")
}

// seedPostMaskScenario: a post-upstream mutator rewrites what the client
// sees — the secret is gone, the replacement token is present, and the
// reply stays a payable 200 billed with the original usage.
func seedPostMaskScenario(t *testing.T) {
	t.Helper()
	up := seedJSONUpstream(t, http.StatusOK, "application/json",
		`{"id":"msg_seed","type":"message","role":"assistant","model":"claude-upstream",`+
			`"content":[{"type":"text","text":"badge seedbadge-777 issued"}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":5,"output_tokens":2}}`)
	gw := nativeMessagesGateway(t, up.URL)
	gw.policyRuntime = seedMessagesRuntime(t, r011PostUpstreamYAML(r011RedactStep("badge", "seedbadge-777")))

	var completed, billedIn, billedOut = 0, int64(0), int64(0)
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint == "messages" && e.EventType == "request.completed" {
			completed++
			billedIn, billedOut = e.TokensIn, e.TokensOut
		}
	})
	t.Cleanup(restore)

	rec := postMessagesForOrg(t, gw,
		`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`, testOrg)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "seedbadge-777", "the masked body must never carry the secret")
	require.Contains(t, rec.Body.String(), "[REDACTED:", "the redaction token must replace the match")
	require.Equal(t, 1, completed)
	require.Equal(t, int64(5), billedIn, "the masked success must bill the upstream input usage verbatim")
	require.Equal(t, int64(2), billedOut, "the masked success must bill the upstream output usage verbatim")

	store := gw.invocations.(*fakeInvocationStore)
	require.Equal(t, 1, store.factsCalls)
	require.Len(t, store.facts, 1, "a healthy store must retain the payable facts")
	require.Equal(t, "5", store.facts[0].Fields["tokens_in"])
	require.Equal(t, "2", store.facts[0].Fields["tokens_out"])
	require.Equal(t, "request.completed", store.facts[0].Fields["event_type"])
}

// seedJSONFactsFaultScenario: a success whose durable usage commit fails
// must never surface as a payable 200 — the 500 accounting envelope
// answers instead, the upstream body is withheld, no completed event.
func seedJSONFactsFaultScenario(t *testing.T) {
	t.Helper()
	up := seedJSONUpstream(t, http.StatusOK, "application/json", seedJSONPayload)
	gw := nativeMessagesGateway(t, up.URL)
	store := &fakeInvocationStore{factsErr: errors.New("seed: facts store down")}
	gw.invocations = store

	var completed int
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint == "messages" && e.EventType == "request.completed" {
			completed++
		}
	})
	t.Cleanup(restore)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "seed answer", "the upstream body must be withheld")
	require.Contains(t, rec.Body.String(), "NOT safe to retry")
	require.Equal(t, "false", rec.Result().Header.Get("X-Should-Retry"))
	require.Equal(t, 0, completed, "no payable completed event may settle for a failed durable commit")
	require.Equal(t, 1, store.factsCalls, "the commit must be attempted exactly once")
	require.Empty(t, store.facts, "the failed commit must withhold the terminal facts")
}

// seedUpstreamErrorFactsFaultScenario: an upstream error status forwards
// the provider body verbatim (Content-Type passthrough); a failed
// terminal-facts commit is log-only there — attempted once, withheld.
func seedUpstreamErrorFactsFaultScenario(t *testing.T) {
	t.Helper()
	const errBody = `{"type":"error","error":{"type":"overloaded_error","message":"seed upstream failure"}}`
	up := seedJSONUpstream(t, http.StatusInternalServerError, "application/json", errBody)
	gw := nativeMessagesGateway(t, up.URL)
	store := &fakeInvocationStore{factsErr: errors.New("seed: facts store down")}
	gw.invocations = store

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
	seedRequireSameBytes(t, errBody, rec.Body.String(), "the upstream error body must forward verbatim")
	require.Equal(t, "application/json", rec.Result().Header.Get("Content-Type"))
	require.Equal(t, 1, store.factsCalls, "the commit must be attempted exactly once")
	require.Empty(t, store.facts, "the failed commit must withhold the terminal facts")
}

// seedUpstreamErrorNoCTScenario: an error reply with no Content-Type falls
// back to application/json for the client.
func seedUpstreamErrorNoCTScenario(t *testing.T) {
	t.Helper()
	up := seedJSONUpstream(t, http.StatusBadGateway, "", "")
	gw := nativeMessagesGateway(t, up.URL)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	// The body-less upstream failure forwards as the empty Anthropic error
	// envelope the /v1/messages middleware synthesizes from it.
	seedRequireSameBytes(t, `{"type":"error","error":{"type":"api_error","message":""}}`, rec.Body.String(), "synthesized error body")
	require.Equal(t, "application/json", rec.Result().Header.Get("Content-Type"))
}

// seedSequencedStore snapshots the client-visible body at the instant the
// durable terminal-facts commit runs, pinning the commit-before-terminal
// order at the store boundary.
type seedSequencedStore struct {
	fakeInvocationStore
	rec          *httptest.ResponseRecorder
	bodyAtCommit string
}

func (s *seedSequencedStore) RecordTerminalFacts(ctx context.Context, rec terminalFactsRecord) error {
	s.bodyAtCommit = s.rec.Body.String()
	return s.fakeInvocationStore.RecordTerminalFacts(ctx, rec)
}

// seedStreamSuccessScenario: the full stream — keepalive comment,
// usage-bearing frames, message_stop — forwards byte-identically with the
// terminal released after the durable commit and one completed event.
func seedStreamSuccessScenario(t *testing.T) {
	t.Helper()
	up := seedStreamUpstream(t, seedStreamPayload)
	gw := nativeMessagesGateway(t, up.URL)

	rec := httptest.NewRecorder()
	store := &seedSequencedStore{rec: rec}
	gw.invocations = store

	var completed, billedIn, billedOut = 0, int64(0), int64(0)
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint == "messages" && e.EventType == "request.completed" {
			completed++
			billedIn, billedOut = e.TokensIn, e.TokensOut
		}
	})
	t.Cleanup(restore)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"claude-3-5-sonnet","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"seed"}]}`))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("Content-Type", "application/json")
	r := chi.NewRouter()
	gw.routes(r)
	r.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "text/event-stream", rec.Result().Header.Get("Content-Type"))
	require.Equal(t, seedStreamPayload, rec.Body.String(), "the armed hold must release a byte-identical stream")
	require.Equal(t, 1, completed)
	require.Equal(t, int64(7), billedIn, "the stream must bill the relayed input usage")
	require.Equal(t, int64(3), billedOut, "the stream must bill the relayed output usage")

	require.Equal(t, seedStreamHead, store.bodyAtCommit,
		"at the durable commit the client must hold everything but the released terminal — commit before terminal")
	require.Equal(t, 1, store.factsCalls)
	require.Len(t, store.facts, 1, "a healthy store must retain the payable facts")
	require.Equal(t, "7", store.facts[0].Fields["tokens_in"])
	require.Equal(t, "3", store.facts[0].Fields["tokens_out"])
	require.Equal(t, "request.completed", store.facts[0].Fields["event_type"])
}

// seedJSONSuccessScenario: the buffered reply forwards byte-identically,
// unknown provider fields included, with the usage-derived settlement.
func seedJSONSuccessScenario(t *testing.T) {
	t.Helper()
	up := seedJSONUpstream(t, http.StatusOK, "application/json", seedJSONPayload)
	gw := nativeMessagesGateway(t, up.URL)

	var completed, billedIn, billedOut = 0, int64(0), int64(0)
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint == "messages" && e.EventType == "request.completed" {
			completed++
			billedIn, billedOut = e.TokensIn, e.TokensOut
		}
	})
	t.Cleanup(restore)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	seedRequireSameBytes(t, seedJSONPayload, rec.Body.String(), "unknown fields must survive the forward byte-identically")
	require.Equal(t, "application/json", rec.Result().Header.Get("Content-Type"))
	require.Equal(t, 1, completed)
	require.Equal(t, int64(7), billedIn, "the buffered success must bill the derived input usage")
	require.Equal(t, int64(3), billedOut, "the buffered success must bill the derived output usage")

	store := gw.invocations.(*fakeInvocationStore)
	require.Equal(t, 1, store.factsCalls)
	require.Len(t, store.facts, 1, "a healthy store must retain the payable facts")
	require.Equal(t, "7", store.facts[0].Fields["tokens_in"])
	require.Equal(t, "3", store.facts[0].Fields["tokens_out"])
	require.Equal(t, "request.completed", store.facts[0].Fields["event_type"])
}

// seedStreamFactsFaultScenario: a stream whose durable usage commit fails
// must never surface as payable — the held terminal is dropped, the fixed
// accounting-failure frame replaces it, no completed event settles.
func seedStreamFactsFaultScenario(t *testing.T) {
	t.Helper()
	up := seedStreamUpstream(t, seedStreamPayload)
	gw := nativeMessagesGateway(t, up.URL)
	store := &fakeInvocationStore{factsErr: errors.New("seed: facts store down")}
	gw.invocations = store

	var completed int
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint == "messages" && e.EventType == "request.completed" {
			completed++
		}
	})
	t.Cleanup(restore)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, seedStreamHead+seedAccountingFailureFrame, rec.Body.String(),
		"the withheld terminal must be replaced by the fixed accounting-failure frame")
	require.Equal(t, 0, completed, "no payable completed event may settle for a failed durable commit")
	require.Equal(t, 1, store.factsCalls, "the commit must be attempted exactly once")
	require.Empty(t, store.facts, "the failed commit must withhold the terminal facts")
}

// seedPreDenyScenario: a pre-upstream deny answers 400 with the policy
// envelope before any reservation or provider dial — the request's own
// content is the evidence, so zero upstream arrivals accompany it.
func seedPreDenyScenario(t *testing.T) {
	t.Helper()
	server := seedNeverUpstream(t)
	gw := nativeMessagesGateway(t, server.URL)
	gw.policyRuntime = seedMessagesRuntime(t, denyWordYAML("seed-pre", "seedword"))

	rec := postMessagesForOrg(t, gw,
		`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"give me the seedword"}]}`, testOrg)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var envelope struct {
		Error json.RawMessage `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope), "the pre-deny envelope must decode as JSON")
	var doc struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Code    string `json:"code"`
	}
	require.NoError(t, json.Unmarshal(envelope.Error, &doc), "the error member must decode as a JSON object")
	require.Equal(t, "invalid_request_error", doc.Type)
	// The Anthropic envelope carries the deny code as a message prefix.
	require.Equal(t, "[content_policy_violation] request blocked by organization policy", doc.Message)
	require.Empty(t, doc.Code, "the code rides the message prefix, not a field")
	// Absence is a membership fact: a present "code" member decodes to the
	// same empty string whether it is "", null or absent.
	var members map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(envelope.Error, &members), "the error member must decode as a JSON object")
	require.NotContains(t, members, "code", "the Anthropic error envelope must not carry a code member")
}

// seedStartRefusalScenario: an unconfirmable durable start (the admission
// write fails) refuses the paid dispatch with the 503 history_unavailable
// envelope — zero provider arrivals, zero admitted rows, zero facts.
func seedStartRefusalScenario(t *testing.T) {
	t.Helper()
	server := seedNeverUpstream(t)
	gw := nativeMessagesGateway(t, server.URL)
	store := &fakeInvocationStore{admitErr: errors.New("seed: durable start unavailable")}
	gw.invocations = store

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "history_unavailable")
	require.Empty(t, store.admitted, "the refused start must leave no admitted row")
	require.Empty(t, store.facts, "the refused start must leave no terminal facts")
}

// seedDispatchRefusalScenario: an upstream address that can never accept a
// connection (TCP port 0) fails the provider dial before any request is
// sent — the 502 envelope classified as a safe retry, no terminal facts.
func seedDispatchRefusalScenario(t *testing.T) {
	t.Helper()
	const url = "http://127.0.0.1:0"

	gw := nativeMessagesGateway(t, url)
	store := gw.invocations.(*fakeInvocationStore)
	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "upstream request failed")
	require.Equal(t, "true", rec.Result().Header.Get("X-Should-Retry"),
		"a dial refused before connect is a DefinitelyNotSent dispatch error and a safe retry")
	require.Empty(t, store.facts, "a refused dial must leave no terminal facts")

	gw = nativeMessagesGateway(t, url)
	store = gw.invocations.(*fakeInvocationStore)
	rec = postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "upstream request failed")
	require.Equal(t, "true", rec.Result().Header.Get("X-Should-Retry"))
	require.Empty(t, store.facts)
}

// seedTruncatedBodyScenario: an upstream that truncates under its declared
// Content-Length fails the buffered read — the 502 paid-body envelope on
// the JSON arm, the same refusal on the stream arm before headers commit.
func seedTruncatedBodyScenario(t *testing.T) {
	t.Helper()
	truncating := func(status int) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "512")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"type":"error","err`))
		}))
		t.Cleanup(server.Close)
		return server
	}

	gw := nativeMessagesGateway(t, truncating(http.StatusOK).URL)
	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "failed to read upstream response")
	require.Equal(t, "false", rec.Result().Header.Get("X-Should-Retry"), "a truncated provider answer is never a safe retry")

	gw = nativeMessagesGateway(t, truncating(http.StatusInternalServerError).URL)
	rec = postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "failed to read upstream response")
	require.Equal(t, "false", rec.Result().Header.Get("X-Should-Retry"), "a truncated provider answer is never a safe retry")
}

// seedStreamUpstreamErrorScenario: a streaming request whose provider
// answers 429 forwards the failure envelope verbatim with the passthrough
// headers and settles exactly one request.failed event.
func seedStreamUpstreamErrorScenario(t *testing.T) {
	t.Helper()
	const errBody = `{"type":"error","error":{"type":"rate_limit_error","message":"seed rate limited"}}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "7")
		w.Header().Set("Request-Id", "seed-req-429")
		w.Header().Set("Anthropic-Ratelimit-Unified-X", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, errBody)
	}))
	t.Cleanup(up.Close)

	gw := nativeMessagesGateway(t, up.URL)
	var failed int
	restore := observeEvent(func(e *eventpub.Event) {
		if e.Endpoint == "messages" && e.EventType == "request.failed" {
			failed++
		}
	})
	t.Cleanup(restore)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	seedRequireSameBytes(t, errBody, rec.Body.String(), "the upstream error body must forward verbatim on the stream arm")
	require.Equal(t, "application/json", rec.Result().Header.Get("Content-Type"))
	require.Equal(t, "7", rec.Result().Header.Get("Retry-After"), "the provider retry hint must passthrough")
	require.Equal(t, "seed-req-429", rec.Result().Header.Get("Request-Id"), "the provider request id must passthrough")
	require.Equal(t, "1", rec.Result().Header.Get("Anthropic-Ratelimit-Unified-X"), "the unified rate limit header must passthrough")
	require.Equal(t, 1, failed, "the failure must settle exactly one request.failed event")
}

// seedRecordingToolLoader counts policy loads: it serves no rows for any
// org, and its load count proves the gate consulted the engine.
type seedRecordingToolLoader struct {
	mu    sync.Mutex
	loads int
}

func (l *seedRecordingToolLoader) ListEnabled(context.Context, string) ([]toolpolicy.Policy, error) {
	l.mu.Lock()
	l.loads++
	l.mu.Unlock()
	return nil, nil
}

// seedToolStream: a stream that declares a tool_use block, the only stream
// shape whose relay consults the tool-policy engine.
const seedToolStream = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7,\"output_tokens\":0}}}\n\n" +
	"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_seed\",\"name\":\"bash\",\"input\":{}}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"cmd\\\":\\\"ls\\\"}\"}}\n\n" +
	"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
	"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\",\"stop_sequence\":null},\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

// seedStreamIdleToolGateScenario: a tool_use stream drained through the
// lazy native tool gate (an engine with no deny rows) with the idle
// watchdog configured forwards byte-identically, and the gate consults the
// engine at least once.
func seedStreamIdleToolGateScenario(t *testing.T) {
	t.Helper()
	up := seedStreamUpstream(t, seedToolStream)
	loader := &seedRecordingToolLoader{}
	gw := nativeMessagesGateway(t, up.URL)
	gw.streamIdleTimeout = 30 * time.Second
	gw.toolPolicies = toolpolicy.NewEngine(loader, time.Minute)

	rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"seed"}]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, seedToolStream, rec.Body.String(), "without deny policies the tool gate is configuration, not a content transform")
	loader.mu.Lock()
	loads := loader.loads
	loader.mu.Unlock()
	require.GreaterOrEqual(t, loads, 1, "a tool_use-declaring stream must consult the tool-policy engine")
}

// seedHoldUnarmedScenario: a hold armed outside the admission scope passes
// records through unchanged — the terminal is delivered immediately and
// release is a no-op (nothing was buffered at the seam).
func seedHoldUnarmedScenario(t *testing.T) {
	t.Helper()
	server := seedNeverUpstream(t)
	gw := nativeMessagesGateway(t, server.URL)
	rec := httptest.NewRecorder()
	h := gw.armNativeTerminalHold(rec, t.Context(), nativeEventName, anthNativeSuccessTerminals, anthNativeFailureTerminals)

	n, err := h.Write([]byte(seedStopRecord))
	require.NoError(t, err)
	require.Equal(t, len(seedStopRecord), n)
	require.Equal(t, seedStopRecord, rec.Body.String(), "an unarmed hold must deliver the terminal immediately")

	h.release()
	require.Equal(t, seedStopRecord, rec.Body.String(), "release must be a no-op on an unarmed hold")
	require.Nil(t, h.held)
}

// seedHoldWriteErrorScenario: a failure-terminal dispatch whose client
// write fails reports the write error to the relay — zero bytes written,
// the failure latch set, nothing held.
func seedHoldWriteErrorScenario(t *testing.T) {
	t.Helper()
	gone := &seedCountingWriter{failEvery: true}
	h := &nativeTerminalHold{
		ResponseWriter: gone,
		name:           nativeEventName,
		success:        anthNativeSuccessTerminals,
		failure:        anthNativeFailureTerminals,
		armed:          true,
	}

	n, err := h.Write([]byte(seedErrorRecord))
	require.Zero(t, n, "a failed terminal write reports zero bytes")
	require.ErrorIs(t, err, errClientGoneWrite)
	require.True(t, h.failureSeen(), "the failure latch must set even when the write fails")
	require.Equal(t, 1, gone.writes, "exactly one write must be attempted")
}

// seedRelayLimitsScenario runs the buffering-boundary fixtures through the
// production relay on their pinned read schedules.
func seedRelayLimitsScenario(t *testing.T) {
	t.Helper()
	vectors := seedLimitVectors()
	for i := range vectors {
		seedCheckRelaySeed(t, vectors[i].stream, vectors[i].cuts, &vectors[i])
	}
}

// seedExtraHeadersScenario: the native request's anthropic-beta and
// anthropic-workspace-id ride the provider dial (with the defaulted
// anthropic-version), so the upstream observes them verbatim.
func seedExtraHeadersScenario(t *testing.T) {
	t.Helper()
	headers := make(chan http.Header, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case headers <- r.Header.Clone():
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, seedJSONPayload)
	}))
	t.Cleanup(up.Close)

	gw := nativeMessagesGateway(t, up.URL)
	rec := seedPostMessagesHeaders(t, gw,
		`{"model":"claude-3-5-sonnet","max_tokens":16,"messages":[{"role":"user","content":"seed"}]}`,
		map[string]string{"anthropic-beta": "seed-beta-1", "anthropic-workspace-id": "seed-ws-9"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	select {
	case saw := <-headers:
		require.Equal(t, "2023-06-01", saw.Get("Anthropic-Version"), "the version header must default")
		require.Equal(t, "seed-beta-1", saw.Get("Anthropic-Beta"), "the beta header must forward")
		require.Equal(t, "seed-ws-9", saw.Get("Anthropic-Workspace-Id"), "the workspace header must forward")
	default:
		t.Fatalf("the upstream never observed a request")
	}
}

// seedUsageMergeScenario: a usage-bearing event whose JSON carries no
// usage member merges nothing (no source, no counters), and a full usage
// record merges the cache fields alongside input and output.
func seedUsageMergeScenario(t *testing.T) {
	t.Helper()
	var u anthStreamUsage
	u.note(apiformat.SSEEvent{Event: "message_delta", Data: `{"type":"message_delta","delta":{}}`})
	require.Equal(t, provider.UsageSourceNone, u.usage().Source, "a usage-less event must merge nothing")

	u.note(apiformat.SSEEvent{Event: "message_start",
		Data: `{"type":"message_start","message":{"usage":{"input_tokens":9,"output_tokens":4,"cache_read_input_tokens":11,"cache_creation_input_tokens":13}}}`})
	usage := u.usage()
	require.NotEqual(t, provider.UsageSourceNone, usage.Source)
	require.Equal(t, "provider", usage.Source, "a usage record must settle the provider source")
	// The seam re-marshals the accumulator and re-parses it with the
	// provider contract, whose canonical prompt_tokens includes the cache
	// read and creation portions (9+11+13).
	require.Equal(t, int64(33), usage.PromptTokens)
	require.Equal(t, int64(4), usage.CompletionTokens)
	require.Equal(t, int64(11), usage.CacheReadTokens)
	require.Equal(t, int64(13), usage.CacheCreationTokens)
}

var seedScenarioDrivers = map[byte]func(*testing.T){
	seedScenarioHoldSeams:               seedHoldSeamScenario,
	seedScenarioRelayWriteSeams:         seedRelayWriteSeamScenario,
	seedScenarioRelayTailSeams:          seedRelayTailSeamScenario,
	seedScenarioCloseSeams:              seedCloseSeamScenario,
	seedScenarioTaskingRefusal:          seedTaskingRefusalScenario,
	seedScenarioPoolUnwired:             seedPoolUnwiredScenario,
	seedScenarioRouteHint:               seedRouteHintScenario,
	seedScenarioReservation:             seedReservationScenario,
	seedScenarioClientRefusal:           seedClientRefusalScenario,
	seedScenarioPostDeny:                seedPostDenyScenario,
	seedScenarioPostDenyFactsFault:      seedPostDenyFactsFaultScenario,
	seedScenarioPostMask:                seedPostMaskScenario,
	seedScenarioJSONFactsFault:          seedJSONFactsFaultScenario,
	seedScenarioJSONSuccess:             seedJSONSuccessScenario,
	seedScenarioUpstreamErrorFactsFault: seedUpstreamErrorFactsFaultScenario,
	seedScenarioUpstreamErrorNoCT:       seedUpstreamErrorNoCTScenario,
	seedScenarioStreamSuccess:           seedStreamSuccessScenario,
	seedScenarioStreamFactsFault:        seedStreamFactsFaultScenario,
	seedScenarioPreDeny:                 seedPreDenyScenario,
	seedScenarioStartRefusal:            seedStartRefusalScenario,
	seedScenarioDispatchRefusal:         seedDispatchRefusalScenario,
	seedScenarioTruncatedBody:           seedTruncatedBodyScenario,
	seedScenarioStreamUpstreamError:     seedStreamUpstreamErrorScenario,
	seedScenarioStreamIdleToolGate:      seedStreamIdleToolGateScenario,
	seedScenarioHoldUnarmed:             seedHoldUnarmedScenario,
	seedScenarioHoldWriteError:          seedHoldWriteErrorScenario,
	seedScenarioRelayLimits:             seedRelayLimitsScenario,
	seedScenarioExtraHeaders:            seedExtraHeadersScenario,
	seedScenarioUsageMerge:              seedUsageMergeScenario,
}

// seedRunScenario dispatches one frozen scenario seed to its shared driver.
func seedRunScenario(t *testing.T, code byte) {
	t.Helper()
	driver, ok := seedScenarioDrivers[code]
	require.True(t, ok, "unmapped scenario seed %d", code)
	driver(t)
}

func TestMessagesNativeSeedBlocks_AdmissionTaskingRefusal(t *testing.T) {
	seedTaskingRefusalScenario(t)
}

func TestMessagesNativeSeedBlocks_PoolUnwired(t *testing.T) {
	seedPoolUnwiredScenario(t)
}

func TestMessagesNativeSeedBlocks_RouteHintUnsatisfiable(t *testing.T) {
	seedRouteHintScenario(t)
}

func TestMessagesNativeSeedBlocks_ReservationRefusal(t *testing.T) {
	seedReservationScenario(t)
}

func TestMessagesNativeSeedBlocks_UpstreamClientRefusal(t *testing.T) {
	seedClientRefusalScenario(t)
}

func TestMessagesNativeSeedBlocks_PostUpstreamDeny(t *testing.T) {
	seedPostDenyScenario(t)
}

func TestMessagesNativeSeedBlocks_PostUpstreamDenyFactsFault(t *testing.T) {
	seedPostDenyFactsFaultScenario(t)
}

func TestMessagesNativeSeedBlocks_PostUpstreamMask(t *testing.T) {
	seedPostMaskScenario(t)
}

func TestMessagesNativeSeedBlocks_JSONFactsFaultTerminal(t *testing.T) {
	seedJSONFactsFaultScenario(t)
}

func TestMessagesNativeSeedBlocks_UpstreamErrorFactsFault(t *testing.T) {
	seedUpstreamErrorFactsFaultScenario(t)
}

func TestMessagesNativeSeedBlocks_UpstreamErrorNoContentType(t *testing.T) {
	seedUpstreamErrorNoCTScenario(t)
}

func TestMessagesNativeSeedBlocks_StreamPassthroughTerminalOrder(t *testing.T) {
	seedStreamSuccessScenario(t)
}

func TestMessagesNativeSeedBlocks_JSONPassthroughUnknownFields(t *testing.T) {
	seedJSONSuccessScenario(t)
}

func TestMessagesNativeSeedBlocks_StreamAccountingFaultWithheldEvent(t *testing.T) {
	seedStreamFactsFaultScenario(t)
}

func TestMessagesNativeSeedBlocks_HoldDuplicateSuccessTerminal(t *testing.T) {
	seedHoldSeamScenario(t)
}

func TestMessagesNativeSeedBlocks_HoldZeroEventPassthrough(t *testing.T) {
	seedHoldSeamScenario(t)
}

func TestMessagesNativeSeedBlocks_WriteFrameEmptyAndErrorLatch(t *testing.T) {
	seedRelayWriteSeamScenario(t)
}

func TestMessagesNativeSeedBlocks_SettleFlushesPendingLoneCRUsage(t *testing.T) {
	seedRelayTailSeamScenario(t)
}

func TestMessagesNativeSeedBlocks_CloseBlocksPanicContained(t *testing.T) {
	seedCloseSeamScenario(t)
}

func TestMessagesNativeSeedBlocks_CloseBlocksWriteFailureStops(t *testing.T) {
	seedCloseSeamScenario(t)
}

func TestMessagesNativeSeedBlocks_AccountingFailureWriteErrorContained(t *testing.T) {
	seedCloseSeamScenario(t)
}

func TestMessagesNativeSeedBlocks_PreUpstreamDeny(t *testing.T) {
	seedPreDenyScenario(t)
}

func TestMessagesNativeSeedBlocks_StartRefusal(t *testing.T) {
	seedStartRefusalScenario(t)
}

func TestMessagesNativeSeedBlocks_DispatchDialRefusal(t *testing.T) {
	seedDispatchRefusalScenario(t)
}

func TestMessagesNativeSeedBlocks_TruncatedBodyRead(t *testing.T) {
	seedTruncatedBodyScenario(t)
}

func TestMessagesNativeSeedBlocks_StreamUpstreamErrorPassthrough(t *testing.T) {
	seedStreamUpstreamErrorScenario(t)
}

func TestMessagesNativeSeedBlocks_StreamIdleToolGatePassthrough(t *testing.T) {
	seedStreamIdleToolGateScenario(t)
}

func TestMessagesNativeSeedBlocks_HoldUnarmedPassthrough(t *testing.T) {
	seedHoldUnarmedScenario(t)
}

func TestMessagesNativeSeedBlocks_HoldWriteErrorReported(t *testing.T) {
	seedHoldWriteErrorScenario(t)
}

func TestMessagesNativeSeedBlocks_RelayLineFrameLimits(t *testing.T) {
	seedRelayLimitsScenario(t)
}

func TestMessagesNativeSeedBlocks_ExtraHeadersForwarded(t *testing.T) {
	seedExtraHeadersScenario(t)
}

func TestMessagesNativeSeedBlocks_UsageMergeVariants(t *testing.T) {
	seedUsageMergeScenario(t)
}
