package consumer

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/reireirei/yabanin/pkg/metrics"
)

// Tool-call extraction from the captured upstream response sample. The sample
// is one of:
//   - a complete chat.completion document (non-streaming): the calls live at
//     choices[].message.tool_calls[].function.name;
//   - an SSE capture (streaming): data: frames with choices[].delta.
//     tool_calls[] fragments — the name appears on the first fragment per
//     index, later fragments only extend arguments.
//
// Truncated samples may yield nothing or a partial set; that is honest — the
// explorer inspector still shows whatever was captured, and this table is the
// aggregate view, never a fabricated one.

// extractToolCallNames returns the distinct tool names the model requested.
func extractToolCallNames(sample string) []string {
	if strings.TrimSpace(sample) == "" {
		return nil
	}
	var doc interface{}
	if err := json.Unmarshal([]byte(sample), &doc); err == nil {
		return namesFromDoc(doc)
	}
	// Not one JSON document — a streamed SSE capture: scan data: frames.
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(sample, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			continue
		}
		var frame interface{}
		if err := json.Unmarshal([]byte(payload), &frame); err != nil {
			metrics.SilentFailure("audit_ingest_decode", "tool_frame")
			continue
		}
		for _, name := range namesFromDoc(frame) {
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	return out
}

// namesFromDoc walks a decoded JSON document and collects the tool-call
// function names from both the message (completion) and delta (stream chunk)
// positions.
func namesFromDoc(doc interface{}) []string {
	root, ok := doc.(map[string]interface{})
	if !ok {
		return nil
	}
	choices, ok := root["choices"].([]interface{})
	if !ok {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	addFrom := func(holder interface{}) {
		m, ok := holder.(map[string]interface{})
		if !ok {
			return
		}
		if m["tool_calls"] == nil {
			return
		}
		calls, ok := m["tool_calls"].([]interface{})
		if !ok {
			return
		}
		for _, c := range calls {
			call, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			fn, ok := call["function"].(map[string]interface{})
			if !ok {
				continue
			}
			if name, ok := fn["name"].(string); ok && name != "" && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	for _, ch := range choices {
		choice, ok := ch.(map[string]interface{})
		if !ok {
			continue
		}
		addFrom(choice["message"]) // completion shape
		addFrom(choice["delta"])   // stream chunk shape
	}
	return out
}

// Tool-fact INSERT statements come in two shapes and the exact bytes must
// match the baseline schema's indexes (mirroring the settlement intent
// convention at stream.go's settlementIntentStatements); the shape follows
// the event's own identity domain:
//   - legacy bytes: the NULL-domain form for events without an invocation
//     identity — no arbiter, matching the legacy writer exactly (legacy
//     redelivery semantics stay the delivery-inbox dedupe);
//   - invocation bytes carrying the identity column with the partial
//     arbiter "WHERE invocation_id IS NOT NULL" over
//     uniq_tool_calls_invocation / uniq_tool_call_invocations_occurrence,
//     making every entry its own redelivery no-op.
const (
	toolCallInsertLegacyQuery = `INSERT INTO tool_calls (request_id, org_id, task_id, model_used, tool_name)
		 VALUES ($1, $2, $3, $4, $5)`
	toolCallInsertInvocationQuery = `INSERT INTO tool_calls (request_id, org_id, task_id, model_used, tool_name, invocation_id)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (org_id, request_id, invocation_id, tool_name) WHERE invocation_id IS NOT NULL DO NOTHING`
	toolCallInvocationInsertLegacyQuery = `INSERT INTO tool_call_invocations (request_id, org_id, seq, call_id, tool_name, arguments)
		 VALUES ($1, $2, $3, $4, $5, $6)`
	toolCallInvocationInsertInvocationQuery = `INSERT INTO tool_call_invocations (request_id, org_id, seq, call_id, tool_name, arguments, invocation_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 ON CONFLICT (org_id, request_id, invocation_id, seq) WHERE invocation_id IS NOT NULL DO NOTHING`
)

// toolCallInsertStatements selects the exact INSERT bytes for the two
// tool-fact tables from the event's identity domain (invocation nil =
// legacy NULL domain, the exact legacy writer bytes).
func toolCallInsertStatements(invocation any) (names, occurrences string) {
	if invocation == nil {
		return toolCallInsertLegacyQuery, toolCallInvocationInsertLegacyQuery
	}
	return toolCallInsertInvocationQuery, toolCallInvocationInsertInvocationQuery
}

// insertToolCalls persists one row per distinct tool name the model requested in
// this response, plus one tool_call_invocations row per occurrence with the
// reassembled arguments. Runs inside the delivery transaction. An insert
// error is returned, not swallowed: PostgreSQL aborts the whole transaction on
// the first failed statement (later statements would only collect 25P02), so
// "fail-soft inside the tx" cannot exist — the honest contract is a failed
// delivery (rollback, no ack, redelivery), and convergence on replay is
// structural: with an invocation identity every entry carries its own
// ON CONFLICT arbiter so a
// partially written prior attempt cannot suppress missing names or occurrences,
// while legacy-domain inserts stay the exact legacy writer bytes (no
// request-id correlation, no backfill from sibling rows, the rollback left
// no rows behind for the enrichment probe to trip over).
//
// invocationValue is the delivery's own invocation identity (nil for legacy
// events). When present, both tables record it and two invocations sharing
// a client request-id keep independent rows; the linkage is never guessed —
// a nil identity binds the legacy NULL domain.
func (c *StreamConsumer) insertToolCalls(ctx context.Context, tx InboxTx, requestID, orgID, taskID, modelUsed, sample interface{}, invocationValue any) error {
	sampleStr := toString(sample)
	names := extractToolCallNames(sampleStr)
	if len(names) == 0 {
		return nil
	}
	reqStr, _ := requestID.(string)
	if reqStr == "" {
		return nil
	}
	nameStmt, _ := toolCallInsertStatements(invocationValue)
	for _, name := range names {
		args := []any{reqStr, orgID, nullableStringAny(taskID), modelUsed, name}
		if invocationValue != nil {
			args = append(args, invocationValue)
		}
		if _, err := tx.Exec(ctx, nameStmt, args...); err != nil {
			c.logger.Warn("tool_calls insert failed",
				slog.String("request_id", reqStr), slog.String("error", err.Error()))
			return fmt.Errorf("insert tool_calls: %w", err)
		}
	}
	return c.insertToolCallInvocations(ctx, tx, reqStr, orgID, extractToolCallInvocations(sampleStr), invocationValue)
}

// insertToolCallInvocations persists per-occurrence rows (arguments capped).
// Errors return for the same rollback-redelivery contract as the names.
func (c *StreamConsumer) insertToolCallInvocations(ctx context.Context, tx InboxTx, reqStr string, orgID interface{}, invocations []toolCallInvocation, invocationValue any) error {
	_, occurrenceStmt := toolCallInsertStatements(invocationValue)
	for _, inv := range invocations {
		args := TruncateResponse(ScrubSecrets(inv.Args), maxInvocationArgsChars)
		bind := []any{reqStr, orgID, inv.Seq, nullIfEmpty(inv.CallID), inv.Name, nullIfEmpty(args)}
		if invocationValue != nil {
			bind = append(bind, invocationValue)
		}
		if _, err := tx.Exec(ctx, occurrenceStmt, bind...); err != nil {
			c.logger.Warn("tool_call_invocations insert failed",
				slog.String("request_id", reqStr), slog.Int("seq", inv.Seq), slog.String("error", err.Error()))
			return fmt.Errorf("insert tool_call_invocations: %w", err)
		}
	}
	return nil
}

// nullIfEmpty maps an empty string to SQL NULL for nullable columns.
func nullIfEmpty(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func toString(v interface{}) string {
	s, _ := v.(string)
	return s
}

// nullableStringAny maps a nil/empty interface string field to SQL NULL.
func nullableStringAny(v interface{}) interface{} {
	s, _ := v.(string)
	if s == "" {
		return nil
	}
	return s
}
