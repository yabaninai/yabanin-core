// Package provider — Vertex :streamGenerateContent SSE → OpenAI chunk
// translation.
//
// With ?alt=sse the Vertex stream endpoint emits one JSON
// generateContentResponse event per SSE data frame. Each event carries zero
// or more candidate parts (text deltas, complete functionCall objects —
// Gemini does NOT split tool-call arguments across events), an optional
// finishReason, and usageMetadata on the terminal event. The handler
// translates each event into zero or more OpenAI chat.completion.chunk
// frames and always terminates the client stream with `data: [DONE]`,
// including when the upstream closes without a finishReason.
//
// The handler carries no per-request state from the wiring site (stream.go
// constructs handlers by provider name with no arguments), so chunk ids are
// generated here and the chunk "model" is the payload's modelVersion echo.
package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// vertexStreamTerminator is the StreamHandler installed for "vertex". The
// historical name is load-bearing: stream.go resolves the handler by provider
// name and constructs it as a zero-field value. It is now a translating
// handler — the Gemini SSE stream is never passed through verbatim.
type vertexStreamTerminator struct{}

// HandleStream implements StreamHandler. Usage comes from the terminal
// event's usageMetadata (canonical fold applied). A stream that ends without
// usageMetadata returns Usage with Source "none" (no request-bytes estimate
// is available at the handler without wiring state).
func (vertexStreamTerminator) HandleStream(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, resp *http.Response) (Usage, error) {
	if resp == nil || resp.Body == nil {
		return Usage{Source: UsageSourceNone}, errors.New("vertex stream: nil upstream response")
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), maxStreamLineBytes)

	tr := newVertexStreamTranslator()
	for scanner.Scan() {
		// Surface client-disconnect / ctx cancellation promptly.
		if err := ctx.Err(); err != nil {
			return tr.usage.usageOnError(), err
		}
		done, err := tr.relayLine(w, flusher, scanner.Bytes())
		if err != nil {
			return tr.usage.usageOnError(), err
		}
		if done {
			return tr.finishStream(w, flusher)
		}
	}
	if err := scanner.Err(); err != nil {
		return tr.usage.usageOnError(), fmt.Errorf("stream read failed: %w", err)
	}

	// Upstream closed without a finishReason event (abrupt disconnect).
	// Emit [DONE] so OpenAI clients terminate cleanly.
	return tr.finishStream(w, flusher)
}

// relayLine maps one SSE line into client chunks; non-data lines carry no
// payload. done reports the finishReason event; the caller then terminates
// the client stream via finishStream.
func (t *vertexStreamTranslator) relayLine(w http.ResponseWriter, flusher http.Flusher, line []byte) (done bool, err error) {
	payload, ok := vertexDataPayload(line)
	if !ok {
		return false, nil
	}
	chunks, done, err := t.translate(payload)
	if err != nil {
		return false, err
	}
	return done, writeChunks(w, flusher, chunks)
}

// vertexDataPayload extracts a data: line's payload. SSE comments and
// non-data field lines carry none.
func vertexDataPayload(line []byte) ([]byte, bool) {
	if !startsWith(line, "data: ") {
		return nil, false
	}
	payload := line[len("data: "):]
	return payload, len(payload) > 0
}

// writeChunks forwards translated chunks as SSE data frames.
func writeChunks(w http.ResponseWriter, flusher http.Flusher, chunks []string) error {
	for _, chunk := range chunks {
		if err := writeSSEData(w, chunk); err != nil {
			return fmt.Errorf("stream write failed: %w", err)
		}
		flusher.Flush()
	}
	return nil
}

// finishStream terminates the client stream with [DONE] and classifies the
// accumulated usage for a stream that ended.
func (t *vertexStreamTranslator) finishStream(w http.ResponseWriter, flusher http.Flusher) (Usage, error) {
	if err := writeDone(w, flusher); err != nil {
		return t.usage.usageOnError(), err
	}
	return t.finishUsage(), nil
}

// vertexStreamEvent is one SSE event's generateContentResponse shape (same
// candidate schema as the non-streaming response).
type vertexStreamEvent struct {
	Candidates     []vertexCandidate `json:"candidates"`
	UsageMetadata  json.RawMessage   `json:"usageMetadata"`
	ModelVersion   string            `json:"modelVersion"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

// vertexStreamTranslator converts one event into zero or more OpenAI chunks.
// Event → chunk mapping:
//
//	text part (thought=false) → delta {"content": …}
//	text part (thought=true)  → delta {"reasoning_content": …}
//	functionCall part         → delta {"tool_calls":[complete fragment]}
//	finishReason              → delta chunk with finish_reason + usage-only chunk; done
//	usageMetadata             → accumulated for the terminal usage chunk
//	top-level error object    → error carrying the provider's message verbatim
//	blocked prompt            → error (no successful chunks are fabricated)
type vertexStreamTranslator struct {
	msgID     string
	model     string
	usage     tokenSample
	toolIndex int
	sawTool   bool
	started   bool
	sawFinish bool
}

func newVertexStreamTranslator() *vertexStreamTranslator {
	return &vertexStreamTranslator{msgID: "chatcmpl-vertex-" + vertexRandomHex(16)}
}

// decodeVertexStreamEvent decodes one generateContentResponse and rejects
// provider errors and safety-blocked prompts with the upstream's message.
func decodeVertexStreamEvent(payload []byte) (vertexStreamEvent, error) {
	var ev vertexStreamEvent
	if err := json.Unmarshal(payload, &ev); err != nil {
		return vertexStreamEvent{}, fmt.Errorf("vertex stream: decode event: %w", err)
	}
	if ev.Error != nil {
		return vertexStreamEvent{}, fmt.Errorf("vertex stream error (status %s): %s", ev.Error.Status, ev.Error.Message)
	}
	if ev.PromptFeedback != nil && ev.PromptFeedback.BlockReason != "" {
		return vertexStreamEvent{}, fmt.Errorf("vertex: prompt blocked by the upstream safety filters (blockReason %s)", ev.PromptFeedback.BlockReason)
	}
	return ev, nil
}

// translate processes one SSE event payload. done is true after the event
// that carried the finishReason; the caller then writes [DONE].
func (t *vertexStreamTranslator) translate(payload []byte) (chunks []string, done bool, err error) {
	ev, err := decodeVertexStreamEvent(payload)
	if err != nil {
		return nil, false, err
	}
	if ev.ModelVersion != "" {
		t.model = ev.ModelVersion
	}
	if len(ev.UsageMetadata) != 0 {
		t.usage.mergeSnapshot(decodeVertexUsage(ev.UsageMetadata))
	}

	finish := ""
	for _, cand := range ev.Candidates {
		chunks, err = t.appendContent(chunks, cand)
		if err != nil {
			return nil, false, err
		}
		if cand.FinishReason != "" {
			finish = cand.FinishReason
		}
	}

	if finish != "" {
		t.sawFinish = true
		reason, ferr := vertexFinishReason(finish, t.sawTool)
		if ferr != nil {
			return nil, false, ferr
		}
		chunks = append(chunks, t.deltaChunk(map[string]any{}, &reason), t.usageChunk())
		done = true
	}
	return chunks, done, nil
}

// appendContent converts one candidate's parts into OpenAI chunks, emitting
// the role chunk before the first content delta.
func (t *vertexStreamTranslator) appendContent(chunks []string, cand vertexCandidate) ([]string, error) {
	if cand.Content == nil {
		return chunks, nil
	}
	for _, part := range cand.Content.Parts {
		var err error
		if chunks, err = t.appendPart(chunks, part); err != nil {
			return nil, err
		}
	}
	return chunks, nil
}

// appendPart maps one response part: text (content or reasoning_content),
// a complete functionCall, or nothing for an empty part object.
func (t *vertexStreamTranslator) appendPart(chunks []string, part vertexRespPart) ([]string, error) {
	switch part.kind() {
	case "text":
		if *part.Text == "" {
			return chunks, nil
		}
		if !t.started {
			chunks = append(chunks, t.roleChunk())
			t.started = true
		}
		delta := map[string]any{"content": *part.Text}
		if part.Thought {
			delta = map[string]any{"reasoning_content": *part.Text}
		}
		return append(chunks, t.deltaChunk(delta, nil)), nil
	case "functionCall":
		if !t.started {
			chunks = append(chunks, t.roleChunk())
			t.started = true
		}
		return append(chunks, t.toolCallChunk(part.FunctionCall)), nil
	case "":
		// Empty part object: nothing to map.
		return chunks, nil
	default:
		return nil, fmt.Errorf("vertex stream: unsupported response part kind %q; refusing to map it to an OpenAI chunk", part.kind())
	}
}

func (t *vertexStreamTranslator) toolCallChunk(fc *vertexFunctionCall) string {
	idx := t.toolIndex
	t.toolIndex++
	t.sawTool = true
	// Gemini delivers the complete functionCall in one event, so the
	// OpenAI fragment carries the full arguments (a valid fragment stream:
	// name and arguments on a single index).
	delta := map[string]any{
		"tool_calls": []any{map[string]any{
			"index": idx,
			"id":    "call_" + vertexRandomHex(8),
			"type":  "function",
			"function": map[string]any{
				"name":      fc.Name,
				"arguments": vertexArgsString(fc.Args),
			},
		}},
	}
	return t.deltaChunk(delta, nil)
}

// finishUsage classifies a stream that ended without usageMetadata.
func (t *vertexStreamTranslator) finishUsage() Usage {
	return withComputedTotal(t.usage.usage())
}

func (t *vertexStreamTranslator) roleChunk() string {
	return t.deltaChunk(map[string]any{"role": "assistant"}, nil)
}

func (t *vertexStreamTranslator) usageChunk() string {
	u := t.finishUsage()
	chunk := map[string]any{
		"id":      t.msgID,
		"object":  "chat.completion.chunk",
		"model":   t.model,
		"choices": []any{},
		"usage":   nil,
	}
	addChatTokenUsage(chunk, u)
	b, _ := json.Marshal(chunk)
	return string(b)
}

func (t *vertexStreamTranslator) deltaChunk(delta map[string]any, finishReason *string) string {
	choice := map[string]any{
		"index":         0,
		"delta":         delta,
		"finish_reason": nil,
	}
	if finishReason != nil {
		choice["finish_reason"] = *finishReason
	}
	chunk := map[string]any{
		"id":      t.msgID,
		"object":  "chat.completion.chunk",
		"model":   t.model,
		"choices": []any{choice},
	}
	b, _ := json.Marshal(chunk)
	return string(b)
}
