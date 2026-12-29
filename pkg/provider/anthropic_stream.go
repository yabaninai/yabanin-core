package provider

import (
	"encoding/json"
	"fmt"
)

// AnthropicEventType is the event-type label in Anthropic SSE.
type AnthropicEventType string

const (
	anthropicEventMessageStart      AnthropicEventType = "message_start"
	anthropicEventContentBlockStart AnthropicEventType = "content_block_start"
	anthropicEventContentBlockDelta AnthropicEventType = "content_block_delta"
	anthropicEventContentBlockStop  AnthropicEventType = "content_block_stop"
	anthropicEventMessageDelta      AnthropicEventType = "message_delta"
	anthropicEventMessageStop       AnthropicEventType = "message_stop"
	anthropicEventError             AnthropicEventType = "error"
	anthropicEventPing              AnthropicEventType = "ping"
)

// AnthropicStreamTranslator converts Anthropic SSE events into OpenAI
// chat.completion.chunk payloads. It keeps per-stream state: message id,
// tool-call indexes, and usage for the optional trailing usage chunk.
type AnthropicStreamTranslator struct {
	model     string
	msgID     string
	toolIdx   int
	blockTool map[int]int
	usage     AnthropicStreamUsage
	emitUsage bool
}

// NewAnthropicStreamTranslator returns a translator bound to the given model
// name (emitted in every OpenAI chunk). Tool indexes start at -1 so the first
// tool_use block becomes OpenAI index 0.
func NewAnthropicStreamTranslator(model string) *AnthropicStreamTranslator {
	return &AnthropicStreamTranslator{model: model, toolIdx: -1, blockTool: map[int]int{}}
}

// SetEmitUsage controls whether message_stop emits a choices:[] usage chunk.
func (t *AnthropicStreamTranslator) SetEmitUsage(v bool) { t.emitUsage = v }

// Translate converts one Anthropic event payload into zero or one OpenAI
// chunk. done is true on message_stop; the caller emits [DONE] after the chunk.
func (t *AnthropicStreamTranslator) Translate(eventType, data string) (chunk string, done bool, err error) {
	switch AnthropicEventType(eventType) {
	case anthropicEventPing, anthropicEventContentBlockStop:
		return "", false, nil
	case anthropicEventMessageStart:
		return t.onMessageStart(data)
	case anthropicEventContentBlockStart:
		return t.onBlockStart(data)
	case anthropicEventContentBlockDelta:
		return t.onBlockDelta(data)
	case anthropicEventMessageDelta:
		return t.onMessageDelta(data)
	case anthropicEventMessageStop:
		if t.emitUsage {
			return t.usageChunk(t.usage.Usage()), true, nil
		}
		return "", true, nil
	case anthropicEventError:
		return "", false, fmt.Errorf("anthropic stream error: %s", data)
	}
	return "", false, nil
}

func (t *AnthropicStreamTranslator) onMessageStart(data string) (string, bool, error) {
	var ms struct {
		Message struct {
			ID    string          `json:"id"`
			Usage json.RawMessage `json:"usage"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(data), &ms); err != nil {
		return "", false, fmt.Errorf("decode message_start: %w", err)
	}
	t.msgID = ms.Message.ID
	t.usage.note(ms.Message.Usage)
	return t.deltaChunk(map[string]any{"role": "assistant"}, nil), false, nil
}

func (t *AnthropicStreamTranslator) onBlockStart(data string) (string, bool, error) {
	var ev struct {
		Index        int `json:"index"`
		ContentBlock struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content_block"`
	}
	if err := json.Unmarshal([]byte(data), &ev); err != nil {
		return "", false, fmt.Errorf("decode content_block_start: %w", err)
	}
	if ev.ContentBlock.Type != "tool_use" {
		return "", false, nil
	}
	t.toolIdx++
	t.blockTool[ev.Index] = t.toolIdx
	delta := map[string]any{
		"tool_calls": []any{map[string]any{
			"index": t.toolIdx,
			"id":    ev.ContentBlock.ID,
			"type":  "function",
			"function": map[string]any{
				"name":      ev.ContentBlock.Name,
				"arguments": "",
			},
		}},
	}
	return t.deltaChunk(delta, nil), false, nil
}

func (t *AnthropicStreamTranslator) onBlockDelta(data string) (string, bool, error) {
	var d struct {
		Index int `json:"index"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
		} `json:"delta"`
	}
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		return "", false, fmt.Errorf("decode content_block_delta: %w", err)
	}
	switch d.Delta.Type {
	case "text_delta":
		if d.Delta.Text == "" {
			return "", false, nil
		}
		return t.deltaChunk(map[string]any{"content": d.Delta.Text}, nil), false, nil
	case "input_json_delta":
		idx, ok := t.blockTool[d.Index]
		if !ok {
			return "", false, nil
		}
		delta := map[string]any{
			"tool_calls": []any{map[string]any{
				"index": idx,
				"function": map[string]any{
					"arguments": d.Delta.PartialJSON,
				},
			}},
		}
		return t.deltaChunk(delta, nil), false, nil
	default:
		// thinking_delta and signature_delta have no OpenAI chunk.
		return "", false, nil
	}
}

func (t *AnthropicStreamTranslator) onMessageDelta(data string) (string, bool, error) {
	var md struct {
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
		Usage json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &md); err != nil {
		return "", false, fmt.Errorf("decode message_delta: %w", err)
	}
	t.usage.note(md.Usage)
	if md.Delta.StopReason == "" {
		return "", false, nil
	}
	reason := mapAnthropicStop(md.Delta.StopReason)
	return t.deltaChunk(map[string]any{}, &reason), false, nil
}

func (t *AnthropicStreamTranslator) usageChunk(u Usage) string {
	// Streaming has historically exposed cache reads only.
	u.CacheCreationTokens = 0
	chunk := map[string]any{
		"id":      t.chunkID(),
		"object":  "chat.completion.chunk",
		"model":   t.model,
		"choices": []any{},
		"usage":   nil,
	}
	addChatTokenUsage(chunk, u)
	b, _ := json.Marshal(chunk)
	return string(b)
}

// AnthropicStreamUsage is the metering state shared by native and translated SSE.
type AnthropicStreamUsage struct{ sample tokenSample }

// NoteEvent extracts usage from a native message_start or message_delta event.
func (u *AnthropicStreamUsage) NoteEvent(eventType, data string) {
	switch AnthropicEventType(eventType) {
	case anthropicEventMessageStart, anthropicEventMessageDelta:
	default:
		return
	}
	var ev struct {
		usageEnvelope
		Message usageEnvelope `json:"message"`
	}
	if json.Unmarshal([]byte(data), &ev) != nil {
		// A malformed event invalidates the running sample but not the
		// history: the stream did carry usage members before it.
		u.sample = tokenSample{memberSeen: u.sample.memberSeen}
		return
	}
	if len(ev.Usage) == 0 {
		ev.Usage = ev.Message.Usage
	}
	u.note(ev.Usage)
}

func (u *AnthropicStreamUsage) note(raw json.RawMessage) {
	if len(raw) != 0 {
		u.sample.merge(decodeAnthropicUsage(raw))
	}
}

// Usage returns a measurement only when both counts have been observed.
func (u AnthropicStreamUsage) Usage() Usage {
	return withComputedTotal(u.sample.foldedUsage())
}

func (t *AnthropicStreamTranslator) deltaChunk(delta map[string]any, finishReason *string) string {
	choice := map[string]any{
		"index":         0,
		"delta":         delta,
		"finish_reason": nil,
	}
	if finishReason != nil {
		choice["finish_reason"] = *finishReason
	}
	chunk := map[string]any{
		"id":      t.chunkID(),
		"object":  "chat.completion.chunk",
		"model":   t.model,
		"choices": []any{choice},
	}
	b, _ := json.Marshal(chunk)
	return string(b)
}

func (t *AnthropicStreamTranslator) chunkID() string {
	return "chatcmpl-" + t.msgID
}
