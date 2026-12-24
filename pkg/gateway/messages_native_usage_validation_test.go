package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	eventpub "github.com/reireirei/yabanin/pkg/eventpublisher"
	"github.com/stretchr/testify/require"
)

func TestMessagesNativeUsageValidation(t *testing.T) {
	const content = "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"canary\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n"
	const start = `{"type":"message_start","message":{"id":"x"`
	const delta = `{"type":"message_delta","delta":{"stop_reason":"end_turn"}`
	const measured = `,"usage":{"input_tokens":5,"output_tokens":3}`
	for _, tc := range []struct {
		name, initial, final, source string
		in, out                      int64
	}{
		{"missing", "", "", "none", 0, 0},
		{"missing output", `,"usage":{"input_tokens":5}`, "", "none", 0, 0},
		{"null", measured, `,"usage":null`, "none", 0, 0},
		{"null input", `,"usage":{"input_tokens":null}`, `,"usage":{"output_tokens":3}`, "none", 0, 0},
		{"fractional update after complete", measured, `,"usage":{"output_tokens":0.5}`, "none", 0, 0},
		{"fractional update after input only", `,"usage":{"input_tokens":5}`, `,"usage":{"output_tokens":0.5}`, "none", 0, 0},
		{"negative", measured, `,"usage":{"output_tokens":-1}`, "none", 0, 0},
		{"oversize", measured, `,"usage":{"output_tokens":2147483648}`, "none", 0, 0},
		{"wrong type", measured, `,"usage":{"output_tokens":"3"}`, "none", 0, 0},
		{"split", `,"usage":{"input_tokens":5}`, `,"usage":{"output_tokens":3}`, "provider", 5, 3},
		{"zero input", `,"usage":{"input_tokens":0}`, `,"usage":{"output_tokens":3}`, "provider", 0, 3},
		{"zero update", measured, `,"usage":{"output_tokens":0}`, "provider", 5, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := "event: message_start\ndata: " + start + tc.initial + "}}\n\n" + content +
				"event: message_delta\ndata: " + delta + tc.final + "}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, wire)
			}))
			t.Cleanup(up.Close)
			gw := nativeMessagesGateway(t, up.URL)
			var events []*eventpub.Event
			t.Cleanup(observeEvent(func(e *eventpub.Event) {
				if e.Endpoint == "messages" && e.EventType == "request.completed" {
					events = append(events, e)
				}
			}))
			rec := postMessages(t, gw, `{"model":"claude-3-5-sonnet","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"stream":true}`)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, wire, rec.Body.String())
			require.Len(t, events, 1)
			require.Equal(t, tc.source, events[0].UsageSource)
			require.Equal(t, tc.in, events[0].TokensIn)
			require.Equal(t, tc.out, events[0].TokensOut)
		})
	}
}
