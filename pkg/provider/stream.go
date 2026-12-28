// Package provider — streaming handlers.
//
// StreamHandler implementations read an upstream SSE response and write
// OpenAI-compatible chunks to the client. OpenAI/compat upstreams pass through
// verbatim; Anthropic events are translated in real time via the
// AnthropicStreamTranslator (P3.13a).
//
// Retry and fallback (P3.13b/c) operate only at the connection-setup phase —
// once a 200 response is received and the handler is invoked, the stream is
// committed and the handler forwards events as they complete.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// StreamHandler drains an upstream SSE response into an OpenAI-compatible
// client response. Implementations must:
//
//   - Flush after every write so chunks reach the client immediately
//     (streaming contract: time-to-first-token must be ~network RTT).
//   - Return Usage parsed from the stream when available.
//   - Honour ctx cancellation: when ctx is cancelled, stop reading from
//     resp.Body and return ctx.Err().
//
// Return a mid-stream transport error to the gateway so it can send a terminal
// error event and [DONE] after the complete events already delivered.
//
// Saw-terminal contract (H3, audit extra §R-1): a stream that ends at EOF
// without its provider terminal event ([DONE] line, anthropic message_stop,
// bedrock metadata) must return an error wrapping ErrStreamIncomplete —
// even when the handler synthesizes a client-facing [DONE] to keep the
// OpenAI wire contract. The gateway uses the error to refuse caching the
// truncated prefix and to report the run as failed instead of completed.
type StreamHandler interface {
	// HandleStream reads resp.Body to EOF, writing translated chunks to w.
	// Returns the parsed Usage (zeros when the provider doesn't report it)
	// and any error encountered after at least one successful write.
	HandleStream(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, resp *http.Response) (Usage, error)
}

// ErrStreamIncomplete marks a stream that reached EOF without its provider
// terminal event. Handlers wrap it (fmt.Errorf %w) so callers can match it
// with errors.Is; the gateway treats any drain error — this one included —
// as "incomplete": no cache write, request.failed accounting.
var ErrStreamIncomplete = errors.New("upstream stream ended without its terminal event")

// StreamOptions tunes StreamHandler construction. The zero value
// preserves the pre-RM-03 behaviour exactly.
type StreamOptions struct {
	// SuppressUsageOnlyChunk drops the trailing `choices: []` + usage chunk
	// the gateway requested on the client's behalf via
	// stream_options.include_usage. The chunk is still parsed for Usage —
	// only the client-facing bytes are suppressed.
	SuppressUsageOnlyChunk bool
	// RecoverLegacyCompletionLine keeps a complete JSON data line received
	// by /v1/completions just before a transport failure at the separator.
	RecoverLegacyCompletionLine bool
	// RequestBytes is the upstream request body length. When a stream ends
	// without provider usage, prompt tokens are estimated as ceil(RequestBytes/4).
	RequestBytes int
}

// NewStreamHandler returns the appropriate handler for the given provider.
// "anthropic" and "bedrock" get translating handlers; all others (including
// "openai" and "openai-compat") get the identity passthrough.
func NewStreamHandler(providerName, model string) StreamHandler {
	return NewStreamHandlerWithOptions(providerName, model, StreamOptions{})
}

// NewStreamHandlerWithOptions is NewStreamHandler with RM-03 stream options.
func NewStreamHandlerWithOptions(providerName, model string, opts StreamOptions) StreamHandler {
	if providerName == "anthropic" {
		return &anthropicStreamHandler{model: model, emitUsage: !opts.SuppressUsageOnlyChunk}
	}
	if providerName == "vertex" {
		// Gemini SSE ≠ OpenAI chunks; the translating handler
		// ships with N08-P03-T03. Fail closed instead of a foreign-schema
		// passthrough (I51) — see vertex_stream.go.
		return vertexStreamTerminator{}
	}
	if providerName == "bedrock" {
		// Bedrock ConverseStream is binary AWS eventstream, never
		// SSE — identity passthrough would leak foreign frames to the client.
		return &bedrockStreamHandler{model: model, emitUsage: !opts.SuppressUsageOnlyChunk}
	}
	return &openAIStreamHandler{
		suppressUsageOnlyChunk: opts.SuppressUsageOnlyChunk,
		recoverLegacyLine:      opts.RecoverLegacyCompletionLine,
		requestBytes:           opts.RequestBytes,
	}
}

// maxStreamLineBytes bounds a single SSE line. Chunks for text generation are
// small (<4 KB) but tool-call args can reach hundreds of KB. 1 MiB is the same
// bound used by the plan in P3_multi_provider.md.
const maxStreamLineBytes = 1 << 20 // 1 MiB

// openAIStreamHandler is the identity handler for OpenAI and any
// OpenAI-compatible upstream. It passes bytes through unchanged and parses
// usage from the final chunk (the only chunk that carries a usage field).
type openAIStreamHandler struct {
	// suppressUsageOnlyChunk: when the gateway injected
	// stream_options.include_usage on the client's behalf, upstreams answer
	// with a trailing `choices: []` + usage chunk the client never asked
	// for. Set via NewStreamHandlerWithOptions to drop that chunk from the
	// client bytes while still parsing its usage.
	suppressUsageOnlyChunk bool
	recoverLegacyLine      bool
	requestBytes           int
}

func (h *openAIStreamHandler) HandleStream(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, resp *http.Response) (Usage, error) {
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), maxStreamLineBytes)

	var lines streamLineSplitter
	scanner.Split(lines.split)
	first := true
	var run openAIStreamRun
	for scanner.Scan() {
		if lines.unterminated && scanner.Err() != nil {
			break
		}
		if err := ctx.Err(); err != nil {
			return h.withByteEstimate(run.usage.usage(), run.completionBytes), err
		}
		line := scanner.Bytes()
		if first {
			line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
			first = false
		}
		if err := run.line(line, w, flusher, h.suppressUsageOnlyChunk); err != nil {
			return h.withByteEstimate(run.usage.usage(), run.completionBytes), err
		}
	}
	err := run.finish(ctx, scanner.Err(), w, flusher, h.suppressUsageOnlyChunk, h.recoverLegacyLine && !lines.unterminated)
	return h.withByteEstimate(run.usage.usage(), run.completionBytes), err
}

func (r *openAIStreamRun) finish(ctx context.Context, readErr error, w io.Writer, flusher http.Flusher, suppressUsage, recoverLegacyLine bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if readErr != nil {
		return r.finishReadFailure(ctx, readErr, w, flusher, suppressUsage, recoverLegacyLine)
	}
	// Some providers omit the blank line after their final JSON or [DONE].
	if len(r.frame) > 0 {
		if err := r.emit(w, flusher, suppressUsage, true); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !r.sawDone {
		return fmt.Errorf("openai stream ended without [DONE] terminator: %w", ErrStreamIncomplete)
	}
	return nil
}

func (r *openAIStreamRun) finishReadFailure(ctx context.Context, readErr error, w io.Writer, flusher http.Flusher, suppressUsage, recoverLegacyLine bool) error {
	if recoverLegacyLine && r.hasRecoverableJSONLine(readErr) {
		if err := r.emit(w, flusher, suppressUsage, true); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return fmt.Errorf("stream read failed: %w", readErr)
}

// A CR ends a line immediately. A following LF belongs to the same
// terminator even if it arrives in a later read.
type streamLineSplitter struct {
	afterCR      bool
	unterminated bool
}

func (s *streamLineSplitter) split(data []byte, atEOF bool) (int, []byte, error) {
	start := 0
	if s.afterCR && len(data) != 0 {
		if data[0] == '\n' {
			start = 1
		}
		s.afterCR = false
	}
	i := bytes.IndexAny(data[start:], "\r\n")
	if i < 0 {
		if atEOF && len(data) > start {
			s.unterminated = true
			return len(data), data[start:], nil
		}
		return start, nil, nil
	}
	end := start + i
	s.afterCR = data[end] == '\r'
	return end + 1, data[start:end], nil
}

type openAIStreamRun struct {
	frame           []byte
	usage           tokenSample
	completionBytes int
	sawDone         bool
}

func (r *openAIStreamRun) hasRecoverableJSONLine(readErr error) bool {
	line := bytes.TrimSuffix(r.frame, []byte("\n"))
	payload, isData := bytes.CutPrefix(line, []byte("data:"))
	return !errors.Is(readErr, bufio.ErrTooLong) && isData && !bytes.ContainsRune(line, '\n') && json.Valid(payload)
}

func (r *openAIStreamRun) line(line []byte, w io.Writer, flusher http.Flusher, suppressUsage bool) error {
	// Many small data fields can form one SSE event. Bound their combined
	// size independently of the scanner's per-line limit.
	const maxEventBytes = 8 << 20
	if len(r.frame)+len(line)+1 > maxEventBytes {
		return fmt.Errorf("openai stream event exceeds %d bytes", maxEventBytes)
	}
	if len(r.frame) == 0 && bytes.HasPrefix(line, []byte(":")) {
		r.frame = append(r.frame, line...)
		return r.write(w, flusher)
	}
	if len(line) == 0 {
		return r.emit(w, flusher, suppressUsage, false)
	}
	r.frame = append(r.frame, line...)
	r.frame = append(r.frame, '\n')
	return nil
}

// openAIEventData joins SSE data fields with LF into the single data line
// used by the usage and delta parsers. Keep the common single field zero-copy.
func openAIEventData(frame []byte) []byte {
	frame = bytes.TrimSuffix(frame, []byte("\n"))
	if bytes.HasPrefix(frame, []byte("data: ")) && !bytes.ContainsRune(frame, '\n') {
		return frame
	}
	var data []byte
	for line := range bytes.SplitSeq(frame, []byte("\n")) {
		value, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			if !bytes.Equal(line, []byte("data")) {
				continue
			}
			value = nil
		}
		if data == nil {
			data = append(data, "data: "...)
		} else {
			data = append(data, '\n')
		}
		data = append(data, bytes.TrimPrefix(value, []byte(" "))...)
	}
	return data
}

// FrameEndsWithDoneLine reports whether an assembled SSE frame's final
// line is the [DONE] terminator: a malformed upstream that omits the blank
// separator before [DONE] glues it into the previous event as its last
// data field. A JSON chunk line never ends a frame with a bare terminator
// line, so content merely mentioning "[DONE]" cannot trip the check (same
// argument as isDoneDataLine).
func FrameEndsWithDoneLine(frame []byte) bool {
	f := bytes.TrimSuffix(frame, []byte("\n"))
	if len(f) == 0 {
		return false
	}
	return isDoneDataLine(f[bytes.LastIndexByte(f, '\n')+1:])
}

// Compact usage-only chunks are relayed verbatim and cannot establish a
// measurement; other shapes, including errors, parse normally.
func compactSingleDataLine(frame []byte) bool {
	f := bytes.TrimSuffix(frame, []byte("\n"))
	return bytes.HasPrefix(f, []byte("data:")) && !bytes.HasPrefix(f, []byte("data: ")) && !bytes.ContainsRune(f, '\n')
}

// frameIsTerminal reports whether this frame completes the stream's [DONE]
// terminator: the assembled data line itself, or (upstream side) a
// terminator glued to an unfinished event as its final data field. The bytes
// still pass through verbatim (the passthrough contract), but the terminal is
// recognized so the drain succeeds — an unrecognized one fails with
// ErrStreamIncomplete and the finisher appends a duplicate terminator the
// client already effectively received.
func (r *openAIStreamRun) frameIsTerminal(data []byte) bool {
	if isDoneDataLine(data) {
		return true
	}
	return FrameEndsWithDoneLine(r.frame)
}

// dropTrailingFrame reports whether an emit at stream end (no blank separator
// seen) should discard the frame: the tail can be a torn final line, so only
// a complete JSON event or the terminator is safe to relay.
func dropTrailingFrame(data []byte, done, trailing bool) bool {
	return trailing && !done && !json.Valid(bytes.TrimPrefix(data, []byte("data: ")))
}

func (r *openAIStreamRun) emit(w io.Writer, flusher http.Flusher, suppressUsage, trailing bool) error {
	data := openAIEventData(r.frame)
	done := r.frameIsTerminal(data)
	if dropTrailingFrame(data, done, trailing) {
		return nil
	}
	compact := compactSingleDataLine(r.frame)
	usageOnly := (compact || suppressUsage) && isUsageOnlyChunk(data)
	if suppressUsage && !compact && usageOnly {
		parseOpenAIChunkUsage(data, &r.usage, true)
		r.frame = r.frame[:0]
		return nil
	}
	if err := r.write(w, flusher); err != nil {
		return err
	}
	r.sawDone = r.sawDone || done
	r.completionBytes += streamDeltaBytes(data)
	parseOpenAIChunkUsage(data, &r.usage, !compact || !usageOnly)
	return nil
}

func (r *openAIStreamRun) write(w io.Writer, flusher http.Flusher) error {
	frame := append(r.frame, '\n')
	n, err := w.Write(frame)
	if err == nil && n != len(frame) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("stream write failed: %w", err)
	}
	flusher.Flush()
	r.frame = frame[:0]
	return nil
}

// withByteEstimate attaches the byte-count usage estimate when no provider
// usage was parsed. Every abnormal drain exit routes through it so the
// §8.2 "estimate over what actually streamed" contract holds uniformly,
// independent of which exit (cancel, write failure, read error, EOF) fired.
func (h *openAIStreamHandler) withByteEstimate(usage Usage, completionBytes int) Usage {
	if usage.Source != UsageSourceProvider {
		return estimatedStreamUsage(h.requestBytes, completionBytes)
	}
	return usage
}

// isDoneDataLine reports whether an SSE line is the OpenAI [DONE] terminator.
// Both "data: [DONE]" and the no-space "data:[DONE]" spelling (seen on some
// compatible upstreams) count; a [DONE]-shaped payload on any other prefix
// does not.
func isDoneDataLine(line []byte) bool {
	if startsWith(line, "data: ") {
		return equal(line[len("data: "):], []byte("[DONE]"))
	}
	if startsWith(line, "data:") {
		return equal(line[len("data:"):], []byte("[DONE]"))
	}
	return false
}

// isUsageOnlyChunk reports whether an SSE data line is the final
// usage-bearing chunk OpenAI-compatible upstreams emit when asked for
// include_usage: empty choices array plus a non-null usage object.
func isUsageOnlyChunk(line []byte) bool {
	const prefix = "data: "
	if !startsWith(line, prefix) {
		return false
	}
	payload := line[len(prefix):]
	if equal(payload, []byte("[DONE]")) {
		return false
	}
	var chunk struct {
		Choices []json.RawMessage `json:"choices"`
		Usage   json.RawMessage   `json:"usage"`
		Error   *json.RawMessage  `json:"error"`
	}
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return false
	}
	return chunk.Choices != nil && len(chunk.Choices) == 0 && chunk.Error == nil && len(chunk.Usage) > 0 && !equal(chunk.Usage, []byte("null"))
}

func streamDeltaBytes(line []byte) int {
	const prefix = "data: "
	if !startsWith(line, prefix) || equal(line[len(prefix):], []byte("[DONE]")) {
		return 0
	}
	var chunk struct {
		Choices []struct {
			Text  string `json:"text"`
			Delta struct {
				Content   json.RawMessage `json:"content"`
				ToolCalls []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(line[len(prefix):], &chunk); err != nil {
		return 0
	}
	n := 0
	for _, choice := range chunk.Choices {
		n += len(choice.Text)
		if len(choice.Delta.Content) > 0 && string(choice.Delta.Content) != "null" {
			var text string
			if err := json.Unmarshal(choice.Delta.Content, &text); err == nil {
				n += len(text)
			}
		}
		for _, call := range choice.Delta.ToolCalls {
			n += len(call.Function.Arguments)
		}
	}
	return n
}

func estimatedStreamUsage(requestBytes, completionBytes int) Usage {
	prompt := ceilDiv4(requestBytes)
	completion := ceilDiv4(completionBytes)
	return Usage{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      prompt + completion,
		Source:           UsageSourceEstimated,
	}
}

func ceilDiv4(n int) int64 {
	if n <= 0 {
		return 0
	}
	return int64((n + 3) / 4)
}

// anthropicStreamHandler translates Anthropic SSE events to OpenAI
// chat.completion.chunk frames in real time.
type anthropicStreamHandler struct {
	model     string
	emitUsage bool
}

func (h *anthropicStreamHandler) HandleStream(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, resp *http.Response) (usage Usage, err error) {
	tr := NewAnthropicStreamTranslator(h.model)
	tr.SetEmitUsage(h.emitUsage)
	defer func() { usage = tr.usage.Usage() }()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), maxStreamLineBytes)
	relay := anthropicStreamRelay{tr: tr}

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return usage, err
		}
		terminated, err := relay.relayLine(w, flusher, scanner.Bytes())
		if terminated || err != nil {
			return usage, err
		}
	}

	if err := scanner.Err(); err != nil {
		return usage, fmt.Errorf("stream read failed: %w", err)
	}

	// Stream ended without an explicit message_stop — the upstream truncated
	// the run (saw-terminal contract). Emit [DONE] so OpenAI clients
	// terminate cleanly (the client already saw stream frames; a dangling
	// stream is worse than a synthesized terminator), but report the run as
	// incomplete: the gateway must not cache the prefix and must not account
	// it as a completed request.
	if err := writeDone(w, flusher); err != nil {
		return usage, err
	}
	return usage, fmt.Errorf("anthropic stream ended without message_stop: %w", ErrStreamIncomplete)
}

// anthropicStreamRelay carries the state shared by the lines of one SSE
// frame: the translator and the event: line seen before the data: payload.
type anthropicStreamRelay struct {
	tr               *AnthropicStreamTranslator
	pendingEventType string // Anthropic SSE frame: "event: X\ndata: Y"
}

// relayLine processes one SSE line: it tracks the frame's event type,
// translates data payloads and forwards the resulting chunk. It writes the
// client [DONE] for both an upstream in-band [DONE] and a translated
// message_stop; terminated reports a complete client stream.
func (r *anthropicStreamRelay) relayLine(w http.ResponseWriter, flusher http.Flusher, line []byte) (terminated bool, err error) {
	if len(line) == 0 {
		r.pendingEventType = "" // blank line completes the frame's event/data pair
		return false, nil
	}
	if startsWith(line, "event: ") {
		r.pendingEventType = string(line[len("event: "):])
		return false, nil
	}
	if !startsWith(line, "data: ") {
		// Unexpected line format — skip silently rather than fail the stream.
		return false, nil
	}
	payload := string(line[len("data: "):])
	if payload == "[DONE]" {
		// Anthropic doesn't send [DONE] but be defensive: terminate cleanly.
		return true, writeDone(w, flusher)
	}
	return r.relayEvent(w, flusher, payload)
}

// relayEvent translates one data payload and forwards the chunk it produces,
// emitting [DONE] on the translated terminal event.
func (r *anthropicStreamRelay) relayEvent(w http.ResponseWriter, flusher http.Flusher, payload string) (terminated bool, err error) {
	chunk, done, terr := r.tr.Translate(r.pendingEventType, payload)
	if terr != nil {
		return false, fmt.Errorf("translate anthropic event %q: %w", r.pendingEventType, terr)
	}
	if chunk != "" {
		if err := writeSSEData(w, chunk); err != nil {
			return false, fmt.Errorf("stream write failed: %w", err)
		}
		flusher.Flush()
	}
	if !done {
		return false, nil
	}
	return true, writeDone(w, flusher)
}

// writeSSEData writes one "data: <chunk>\n\n" SSE frame and turns a short
// write (fewer bytes acknowledged than the frame, nil error) into
// io.ErrShortWrite: a truncating writer would otherwise silently cut the
// client stream mid-frame while the handler reports success. Every
// translating relay writes its frames through this helper.
func writeSSEData(w io.Writer, chunk string) error {
	frame := []byte("data: " + chunk + "\n\n")
	n, err := w.Write(frame)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}

// writeDone emits the OpenAI stream terminator. Returns the underlying write
// error (wrapped, not flattened) so the caller can stop cleanly on client
// disconnect and errors.Is can match the original cause.
func writeDone(w http.ResponseWriter, flusher http.Flusher) error {
	if err := writeSSEData(w, "[DONE]"); err != nil {
		return fmt.Errorf("write [DONE] failed: %w", err)
	}
	flusher.Flush()
	return nil
}

// startsWith is a bytes-aware strings.HasPrefix — avoids allocating a string
// for every line in the hot path.
func startsWith(b []byte, prefix string) bool {
	if len(b) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if b[i] != prefix[i] {
			return false
		}
	}
	return true
}

// equal reports whether two byte slices are equal. Equivalent to bytes.Equal
// but inlined to avoid the package import in the hot path.
func equal(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
