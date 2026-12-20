package eventpublisher

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/reireirei/yabanin/pkg/attemptmeta"
	"github.com/reireirei/yabanin/pkg/testdb"
	"github.com/stretchr/testify/require"
)

// canonicalCapture is the canonical fact text of twoAnsweredCalls().
const canonicalCapture = `{"dispatched":2,"lifecycle_complete":true,"records":[` +
	`{"ordinal":1,"hop":1,"pass":1,"candidate_id":"alpha","provider":"openai","model_requested":"alpha","outcome":"executed","no_send":false,"http_status":503,"termination":"upstream_error","error_class":"upstream","start_ms":2,"first_byte_ms":5,"end_ms":9},` +
	`{"ordinal":2,"hop":2,"pass":1,"candidate_id":"beta","provider":"anthropic","model_requested":"beta","outcome":"executed","no_send":false,"http_status":200,"termination":"completed","error_class":"","start_ms":12,"first_byte_ms":15,"end_ms":20}]}`

// requireCanonicalCapture compares byte for byte: attemptmeta.Decode re-encodes
// the parsed capture and rejects any other spelling of the same value.
func requireCanonicalCapture(t *testing.T, fact any) {
	t.Helper()
	text, ok := fact.(string)
	require.True(t, ok, "attempt capture fact must be a string scalar, got %T", fact)
	require.True(t, bytes.Equal([]byte(canonicalCapture), []byte(text)), "attempt capture fact is not canonical: %q", text)
}

func twoAnsweredCalls() *attemptmeta.AttemptCapture {
	first, second := 503, 200
	start, firstByte, end := int64(2), int64(5), int64(9)
	nextStart, nextByte, nextEnd := int64(12), int64(15), int64(20)
	return &attemptmeta.AttemptCapture{
		Dispatched:        2,
		LifecycleComplete: true,
		Records: []attemptmeta.AttemptRecord{
			{Ordinal: 1, Hop: 1, Pass: 1, CandidateID: "alpha", Provider: "openai", ModelRequested: "alpha",
				Outcome: "executed", Status: &first, Termination: "upstream_error", ErrorClass: "upstream",
				StartMS: &start, FirstByteMS: &firstByte, EndMS: &end},
			{Ordinal: 2, Hop: 2, Pass: 1, CandidateID: "beta", Provider: "anthropic", ModelRequested: "beta",
				Outcome: "executed", Status: &second, Termination: "completed",
				StartMS: &nextStart, FirstByteMS: &nextByte, EndMS: &nextEnd},
		},
	}
}

// committedFacts marshals the producer facts of accountingFixture after mutate.
func committedFacts(t *testing.T, mutate func(map[string]any)) []byte {
	t.Helper()
	event := accountingFixture()
	fields, err := event.TerminalAccountingFields()
	require.NoError(t, err)
	facts := make(map[string]any, len(fields)+1)
	for key, value := range fields {
		facts[key] = value
	}
	mutate(facts)
	raw, err := json.Marshal(facts)
	require.NoError(t, err)
	return raw
}

func TestTerminalFactsAttemptCaptureEncodedWhenPresent(t *testing.T) {
	plainEvent := accountingFixture()
	plain, err := plainEvent.TerminalAccountingFields()
	require.NoError(t, err)
	require.NotContains(t, plain, attemptmeta.Field)

	event := accountingFixture()
	event.AttemptCapture = twoAnsweredCalls()
	fields, err := event.TerminalAccountingFields()
	require.NoError(t, err)
	requireCanonicalCapture(t, fields[attemptmeta.Field])
	require.Len(t, fields, len(plain)+1)
	for key, value := range plain {
		require.Equal(t, value, fields[key], key)
	}
	recovered, err := attemptmeta.Decode(fields[attemptmeta.Field])
	require.NoError(t, err)
	require.Equal(t, twoAnsweredCalls(), recovered)
}

func TestTerminalFactsInvalidAttemptCaptureDoesNotBlockAccounting(t *testing.T) {
	repeated := twoAnsweredCalls()
	repeated.Records[1].Ordinal = 1
	for name, tc := range map[string]struct {
		capture *attemptmeta.AttemptCapture
		want    string
	}{
		"negative dispatch count": {&attemptmeta.AttemptCapture{Dispatched: -1}, `{"dispatched":0,"lifecycle_complete":false,"records":null}`},
		"repeated ordinal":        {repeated, `{"dispatched":2,"lifecycle_complete":false,"records":null}`},
	} {
		t.Run(name, func(t *testing.T) {
			event := accountingFixture()
			event.AttemptCapture = tc.capture
			fields, err := event.TerminalAccountingFields()
			require.NoError(t, err)
			require.Equal(t, tc.want, fields[attemptmeta.Field])
			require.Equal(t, "0.000032", fields["estimated_cost_usd"])
		})
	}
}

func TestAttemptCaptureFactsAndStreamWireAgree(t *testing.T) {
	rdb := testdb.Redis(t)
	stream := "invocation-attempt-capture-wire"
	p := NewRedisPublisher(rdb, stream)
	event := accountingFixture()
	event.AttemptCapture = twoAnsweredCalls()
	require.NoError(t, p.Publish(t.Context(), &event))
	// No invocation identity means no terminal facts, so the member stays off the wire.
	legacy := event
	legacy.InvocationID = ""
	legacy.TS = 0
	require.NoError(t, p.Publish(t.Context(), &legacy))
	rows, err := rdb.XRevRangeN(t.Context(), stream, "+", "-", 2).Result()
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.NotContains(t, rows[0].Values, attemptmeta.Field)
	requireCanonicalCapture(t, rows[1].Values[attemptmeta.Field])
	fields, err := event.TerminalAccountingFields()
	require.NoError(t, err)
	for key, value := range fields {
		require.Equal(t, value, rows[1].Values[key], key)
	}
}

func TestEventJSONAttemptCaptureMember(t *testing.T) {
	event := accountingFixture()
	raw, err := json.Marshal(&event)
	require.NoError(t, err)
	require.NotContains(t, string(raw), attemptmeta.Field)

	event.AttemptCapture = twoAnsweredCalls()
	raw, err = json.Marshal(&event)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"`+attemptmeta.Field+`":`+canonicalCapture)

	var decoded Event
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, twoAnsweredCalls(), decoded.AttemptCapture)
	fields, err := decoded.TerminalAccountingFields()
	require.NoError(t, err)
	requireCanonicalCapture(t, fields[attemptmeta.Field])
}

func TestEventJSONAttemptCaptureDecodesAbsent(t *testing.T) {
	for name, member := range map[string]string{"omitted": "", "null": `,"attempt_capture_v1":null`} {
		t.Run(name, func(t *testing.T) {
			var event Event
			require.NoError(t, json.Unmarshal([]byte(`{"event_type":"request.completed"`+member+`}`), &event))
			require.Nil(t, event.AttemptCapture)
		})
	}
}

func TestEventJSONRejectsMalformedAttemptCapture(t *testing.T) {
	for _, member := range []string{`"not an object"`, `12`, `["not an object"]`, `{"dispatched":"two"}`, `{"records":[{"ordinal":"first"}]}`} {
		var event Event
		err := json.Unmarshal([]byte(`{"event_type":"request.completed","attempt_capture_v1":`+member+`}`), &event)
		require.ErrorContains(t, err, attemptmeta.Field, "%s", member)
	}
}

func TestDecodeTerminalFactsAttemptCapture(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		got, err := DecodeTerminalAccounting(committedFacts(t, func(map[string]any) {}), invocationFixtureID, "org-a")
		require.NoError(t, err)
		require.NotContains(t, got, attemptmeta.Field)
		require.Equal(t, "0.000037", got["resale_cost_usd"])
	})
	// Recovery returns the committed text verbatim; only the consumer's Decode rejects it.
	for _, want := range []string{canonicalCapture, `{"dispatched":1,"dispatched":0,"lifecycle_complete":true,"records":null}`} {
		raw := committedFacts(t, func(facts map[string]any) { facts[attemptmeta.Field] = want })
		got, err := DecodeTerminalAccounting(raw, invocationFixtureID, "org-a")
		require.NoError(t, err)
		require.Equal(t, want, got[attemptmeta.Field])
		require.Equal(t, "7", got["tokens_in"])
	}
}

func TestDecodeTerminalFactsRecoverExactCommittedFacts(t *testing.T) {
	event := accountingFixture()
	event.AttemptCapture = twoAnsweredCalls()
	committed, err := event.TerminalAccountingFields()
	require.NoError(t, err)
	raw, err := json.Marshal(committed)
	require.NoError(t, err)
	got, err := DecodeTerminalAccounting(raw, event.InvocationID, event.OrgID)
	require.NoError(t, err)
	requireCanonicalCapture(t, got[attemptmeta.Field])
	require.Len(t, got, len(committed))
	for key, value := range committed {
		require.Equal(t, value, got[key], key)
	}
}

func TestDecodeTerminalFactsNonScalarAttemptCapture(t *testing.T) {
	for _, capture := range []any{nil, 1, true, []string{"unexpected"}, map[string]any{"dispatched": "two"}} {
		raw := committedFacts(t, func(facts map[string]any) { facts[attemptmeta.Field] = capture })
		got, err := DecodeTerminalAccounting(raw, invocationFixtureID, "org-a")
		require.NoError(t, err, "%T", capture)
		require.Contains(t, got, attemptmeta.Field, "%T", capture)
		require.Empty(t, got[attemptmeta.Field], "%T", capture)
		require.Equal(t, "0.000037", got["resale_cost_usd"], "%T", capture)
	}
}

func TestDecodeTerminalFactsNonScalarCaptureKeepsValidation(t *testing.T) {
	for name, tc := range map[string]struct {
		tamper func(map[string]any)
		want   string
	}{
		"non-string scalar": {func(f map[string]any) { f["resale_cost_usd"] = 1 }, "cannot unmarshal number"},
		"invalid scalar":    {func(f map[string]any) { f["resale_cost_usd"] = "NaN" }, "invalid terminal accounting scalar resale_cost_usd"},
		"missing scalar":    {func(f map[string]any) { delete(f, "team_id") }, "unexpected terminal accounting field count"},
		"added field":       {func(f map[string]any) { f["payload"] = "not-for-recovery" }, "unexpected terminal accounting field count"},
		"other tenant":      {func(f map[string]any) { f["org_id"] = "other-tenant" }, "terminal accounting does not match admission"},
	} {
		t.Run(name, func(t *testing.T) {
			raw := committedFacts(t, func(facts map[string]any) {
				facts[attemptmeta.Field] = []string{"unexpected"}
				tc.tamper(facts)
			})
			_, err := DecodeTerminalAccounting(raw, invocationFixtureID, "org-a")
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestDecodeTerminalFactsRejectsMalformedJSON(t *testing.T) {
	// A type error without a capture member has nothing recoverable, so the
	// original decode error is returned.
	for _, raw := range []string{``, `{`, `[]`, `"facts"`, `{"resale_cost_usd":1}`} {
		_, err := DecodeTerminalAccounting([]byte(raw), invocationFixtureID, "org-a")
		require.ErrorContains(t, err, "decode terminal accounting:", "%q", raw)
	}
}
