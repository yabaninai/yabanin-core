package adminstore

// The wire shape of one request detail row: the JSON the dashboard and every
// machine client read. Every value and every expected key below is written
// by hand.

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// recordedRow is a row that recorded every column.
func recordedRow() *RequestDetail {
	arguments, callID, firstByteMs := `{"cmd":"git status"}`, "call_b1", int64(80)
	row := &RequestDetail{
		RequestID: "req-1", OrgID: "org-1", ModelRequested: "demo", ModelUsed: "demo",
		UpstreamURL: "https://upstream.test/v1", Method: "POST", StatusCode: 200,
		DurationMs: 5, TokensIn: 1, TokensOut: 2,
		CreatedAt:            json.RawMessage(`"2026-12-02T10:00:00.123456+00:00"`),
		PromptHash:           "sha256:abc",
		Response:             json.RawMessage(`{"v":1,"kind":"model_response","status":"complete","content":"served answer"}`),
		UpstreamRequest:      json.RawMessage(`{"model":"demo","messages":[{"role":"user","content":"the question"}]}`),
		UpstreamResponse:     json.RawMessage(`"data: {\"choices\":[0]}\n"`),
		CacheHitType:         "miss",
		Counterfactual:       0.5,
		CostUSD:              0.25,
		ClassifierClass:      "easy",
		ClassifierConfidence: 0.9,
		ClassifierSource:     "router",
		TierUsed:             "easy",
		ABGroup:              "a",
		TaskID:               "task-1",
		AgentID:              "agent-1",
		RoutingDecision:      `{"source":"passthrough"}`,
		HomeRegion:           "us",
		FirstTokenMs:         &firstByteMs,
		ToolCalls:            []RequestToolCall{{ToolName: "bash"}},
		ToolCallInvocations:  []RequestToolCallInvocation{{Seq: 0, CallID: &callID, ToolName: "bash", Arguments: &arguments}},
		Labels:               map[string]string{"env": "prod"},
	}
	row.ResponseView = ParseResponseEnvelope(row.Response)
	return row
}

// requiredKeys are in every detail answer; recordedKeys only when the row
// recorded something for them.
var requiredKeys = []string{
	"attempt_count", "cost_in_usd", "counterfactual_cost_usd", "created_at", "duration_ms",
	"first_token_ms", "home_region", "method", "model_requested", "model_used", "org_id",
	"request_id", "retry_count", "status_code", "tokens_in", "tokens_out",
	"tool_call_invocations", "tool_calls",
}

// uncapturedKeys are what a row that recorded nothing still answers: every
// required key and the denied response, which the store serves as JSON null.
var uncapturedKeys = []string{
	"attempt_count", "cost_in_usd", "counterfactual_cost_usd", "created_at", "duration_ms",
	"first_token_ms", "home_region", "method", "model_requested", "model_used", "org_id",
	"request_id", "response", "retry_count", "status_code", "tokens_in", "tokens_out",
	"tool_call_invocations", "tool_calls",
}

var recordedKeys = []string{
	"ab_group", "agent_id", "cache_hit_type", "classifier_class", "classifier_confidence",
	"classifier_source", "labels", "prompt_hash", "response", "response_view",
	"routing_decision", "task_id", "tier_used", "upstream_request", "upstream_response", "upstream_url",
}

// wireKind is the JSON kind one key of the encoded row holds.
func wireKind(t *testing.T, document []byte, key string) string {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(document, &fields), string(document))
	raw, present := fields[key]
	require.True(t, present, "%s is missing from %s", key, document)
	var value any
	require.NoError(t, json.Unmarshal(raw, &value), string(raw))
	switch value.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case float64:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	default:
		return "object"
	}
}

func wireKeys(t *testing.T, document []byte) []string {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(document, &fields), string(document))
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func TestRequestDetailWireCarriesEveryKeyInItsDocumentedShape(t *testing.T) {
	document, err := json.Marshal(recordedRow())
	require.NoError(t, err)

	var keys []string
	keys = append(keys, requiredKeys...)
	keys = append(keys, recordedKeys...)
	slices.Sort(keys)
	require.Equal(t, keys, wireKeys(t, document), string(document))

	for key, kind := range map[string]string{
		"request_id": "string", "org_id": "string", "model_requested": "string", "model_used": "string",
		"method": "string", "status_code": "number", "duration_ms": "number", "tokens_in": "number",
		"tokens_out": "number", "created_at": "string", "counterfactual_cost_usd": "number",
		"cost_in_usd": "number", "home_region": "string", "first_token_ms": "number",
		"attempt_count": "null", "retry_count": "null", "tool_calls": "array",
		"tool_call_invocations": "array", "labels": "object", "response_view": "object",
		"response": "object", "upstream_request": "object", "upstream_response": "string",
		"classifier_confidence": "number",
	} {
		require.Equal(t, kind, wireKind(t, document, key), key)
	}
	// The timestamp is the database's own text, not a re-encoded one, and a
	// truncated sample stays the string it was stored as.
	require.Contains(t, string(document), `"created_at":"2026-12-02T10:00:00.123456+00:00"`)
	require.Contains(t, string(document), `"upstream_response":"data: {\"choices\":[0]}\n"`)
	require.Contains(t, string(document), `"response_view":{"status":"complete","content":"served answer","truncated":false}`)
}

// A row that captured nothing still answers every required key: an absent
// sample is omitted, a denied response is JSON null, an unknown counter is
// JSON null, and a list is empty.
func TestRequestDetailWireOfARowThatRecordedNothing(t *testing.T) {
	document, err := json.Marshal(&RequestDetail{
		RequestID: "req-1", OrgID: "org-1", Method: "POST",
		CreatedAt: json.RawMessage(`"2026-12-02T10:00:00+00:00"`), Response: json.RawMessage(`null`),
	})
	require.NoError(t, err)

	require.Equal(t, uncapturedKeys, wireKeys(t, document), string(document))
	for key, kind := range map[string]string{
		"created_at": "string", "response": "null", "first_token_ms": "null", "attempt_count": "null",
		"retry_count": "null", "tool_calls": "array", "tool_call_invocations": "array",
	} {
		require.Equal(t, kind, wireKind(t, document, key), key)
	}
	require.JSONEq(t, `{"request_id":"req-1","org_id":"org-1","model_requested":"","model_used":"","method":"POST",
		"status_code":0,"duration_ms":0,"tokens_in":0,"tokens_out":0,"created_at":"2026-12-02T10:00:00+00:00",
		"counterfactual_cost_usd":0,"cost_in_usd":0,"home_region":"","first_token_ms":null,"attempt_count":null,
		"retry_count":null,"tool_calls":[],"tool_call_invocations":[],"response":null}`, string(document))
}

// A stored sample is served as the JSON value it holds — a scalar too: the
// row is a fact, and a client types the samples as unknown.
func TestRequestDetailWireServesAStoredScalarAsTheJSONItHolds(t *testing.T) {
	document, err := json.Marshal(&RequestDetail{
		CreatedAt: json.RawMessage(`"2026-12-02T10:00:00+00:00"`),
		Response:  json.RawMessage(`"ok"`), UpstreamRequest: json.RawMessage(`true`), UpstreamResponse: json.RawMessage(`42`),
	})
	require.NoError(t, err)

	require.Equal(t, "string", wireKind(t, document, "response"))
	require.Equal(t, "bool", wireKind(t, document, "upstream_request"))
	require.Equal(t, "number", wireKind(t, document, "upstream_response"))
	require.Contains(t, string(document), `"upstream_response":42,`)
}

// A list the contract documents as always present is an empty one, never
// JSON null.
func TestRequestDetailWireListsAreNeverNull(t *testing.T) {
	document, err := json.Marshal(&RequestDetail{CreatedAt: json.RawMessage(`"2026-12-02T10:00:00+00:00"`)})
	require.NoError(t, err)

	require.Contains(t, string(document), `"tool_calls":[],"tool_call_invocations":[]`)
	require.Equal(t, "array", wireKind(t, document, "tool_calls"))
	require.Equal(t, "array", wireKind(t, document, "tool_call_invocations"))
}

// A row outside the documented shape is an error naming the field, never a
// plausible-looking fact on the wire.
func TestRequestDetailRefusesARowOutsideItsWireShape(t *testing.T) {
	timestamp := json.RawMessage(`"2026-12-02T10:00:00+00:00"`)
	cases := []struct {
		name  string
		row   *RequestDetail
		field string
	}{
		{name: "no created_at", row: &RequestDetail{}, field: "created_at"},
		{name: "a JSON null created_at", row: &RequestDetail{CreatedAt: json.RawMessage(`null`)}, field: "created_at"},
		{name: "an epoch number created_at", row: &RequestDetail{CreatedAt: json.RawMessage(`1762068000`)}, field: "created_at"},
		{name: "a bool created_at", row: &RequestDetail{CreatedAt: json.RawMessage(`true`)}, field: "created_at"},
		{name: "an object created_at", row: &RequestDetail{CreatedAt: json.RawMessage(`{"t":"2026"}`)}, field: "created_at"},
		{name: "a cut-off response", row: &RequestDetail{CreatedAt: timestamp, Response: json.RawMessage(`{"choices":[`)}, field: "response"},
		{name: "a whitespace response", row: &RequestDetail{CreatedAt: timestamp, Response: json.RawMessage(` `)}, field: "response"},
		{name: "a cut-off upstream request", row: &RequestDetail{CreatedAt: timestamp, UpstreamRequest: json.RawMessage(`[1,`)}, field: "upstream_request"},
		{name: "an unterminated upstream response", row: &RequestDetail{CreatedAt: timestamp, UpstreamResponse: json.RawMessage(`"data: {`)}, field: "upstream_response"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			document, err := json.Marshal(tc.row)

			require.Error(t, err)
			require.Contains(t, err.Error(), tc.field)
			require.Empty(t, document, "nothing of the row reaches a client")
		})
	}
	// A pointer encodes under the same rule as a value.
	_, err := json.Marshal(&RequestDetail{})
	require.ErrorContains(t, err, "created_at")
}
