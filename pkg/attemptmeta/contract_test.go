package attemptmeta

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// answeredCall is a record the contract accepts: one executed call, answered,
// with all three clocks.
func answeredCall(n int) AttemptRecord {
	start, firstByte, end := int64(2), int64(5), int64(9)
	status := 200
	return AttemptRecord{
		Ordinal:        n,
		Hop:            1,
		Pass:           1,
		CandidateID:    "alpha",
		Provider:       "openai",
		ModelRequested: "alpha",
		Outcome:        "executed",
		Status:         &status,
		Termination:    "completed",
		StartMS:        &start,
		FirstByteMS:    &firstByte,
		EndMS:          &end,
	}
}

// canonicalTwoCalls is a decodeable capture of two answered calls.
func canonicalTwoCalls() string {
	b, err := json.Marshal(AttemptCapture{Dispatched: 2, LifecycleComplete: true, Records: []AttemptRecord{answeredCall(1), answeredCall(2)}})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestSchemaVersionAcceptReject(t *testing.T) {
	// Only a sealed v1 set is readable evidence; any other version is unknown.
	require.Equal(t, 1, SchemaVersion)
	for _, tc := range []struct {
		version int
		want    bool
	}{
		{1, true},
		{0, false},
		{2, false},
		{-1, false},
		{100, false},
	} {
		require.Equal(t, tc.want, SupportedSchemaVersion(tc.version), "schema version %d", tc.version)
	}
}

func TestPageSizeBoundaries(t *testing.T) {
	// Ascending-ordinal pages, default 25, permitted range 1-100.
	require.Equal(t, 1, PageSizeMin)
	require.Equal(t, 25, PageSizeDefault)
	require.Equal(t, 100, PageSizeMax)
	for _, tc := range []struct {
		limit int
		want  bool
	}{
		{-1, false},
		{0, false},
		{1, true},
		{2, true},
		{25, true},
		{26, true},
		{99, true},
		{100, true},
		{101, false},
	} {
		require.Equal(t, tc.want, ValidPageSize(tc.limit), "page limit %d", tc.limit)
	}
}

func TestRedactionRules(t *testing.T) {
	// One marker per prohibited class of the redaction clause, nothing else.
	// Expected names are literals from the contract, not the constants under test.
	require.ElementsMatch(t, []RedactionClass{
		"raw_error_text",
		"url",
		"header",
		"key",
		"idempotency_token",
		"prompt",
		"tool_argument",
		"response",
		"stream_fragment",
	}, RedactionRules())
}

// TestRedactionCanariesNeverSurviveDecode injects one canary per prohibited
// class as an extra JSON member of the wire form: the canonical member
// allowlist is the boundary that keeps the class out of storage.
func TestRedactionCanariesNeverSurviveDecode(t *testing.T) {
	for _, rule := range RedactionRules() {
		raw := `{"dispatched":1,"lifecycle_complete":false,"records":null,"probe":"CANARY-` + string(rule) + `"}`
		_, err := Decode(raw)
		require.Error(t, err, "canary of class %q must not survive decode", rule)
	}
	require.Len(t, mustDecode(t, canonicalTwoCalls()).Records, 2)
}

// Storage bounds identifier fields to the configured-target charset; it cannot
// distinguish a configured name from a key- or token-shaped one. The key and
// idempotency rules bind producers and the verification's canary-absence
// check, so only their samples are charset-compatible here.
func TestRedactionIdentifierCharset(t *testing.T) {
	for _, tc := range []struct {
		class  RedactionClass
		sample string
		want   bool
	}{
		{RedactErrorText, "dial tcp 10.1.2.3:443: connect: connection refused", false},
		{RedactURL, "https://api.example.com/v1/chat", false},
		{RedactHeader, "Authorization: Bearer CANARY-header", false},
		{RedactKey, "sk-CANARY-key", true},
		{RedactIdempotency, "idem-CANARY-token", true},
		{RedactPrompt, "Summarize the CANARY-prompt transcript", false},
		{RedactToolArgument, `{"path":"CANARY-argument"}`, false},
		{RedactResponse, `data: {"delta":"CANARY-response"}`, false},
		{RedactStreamFragment, "data: [DONE]\n\nCANARY-fragment", false},
	} {
		require.Equal(t, tc.want, ValidTarget(tc.sample), "class %q sample %q", tc.class, tc.sample)
	}
}

func TestRetentionBound(t *testing.T) {
	// At most the first 256 dispatch ordinals per invocation.
	require.Equal(t, 256, MaxRequestAttempts)
	rows := make([]AttemptRecord, 257)
	for i := range rows {
		rows[i] = answeredCall(i + 1)
	}
	// The bound is inclusive: the last permitted ordinal is retained.
	_, _, err := (AttemptCapture{Dispatched: 256, LifecycleComplete: true, Records: rows[:256]}).Shape()
	require.NoError(t, err, "exactly 256 retained records are valid telemetry")
	_, _, err = (AttemptCapture{Dispatched: 257, LifecycleComplete: true, Records: rows}).Shape()
	require.Error(t, err, "a 257th retained record must be invalid telemetry")
}

// TestReadScopeFields pins the set identity the read stays inside: the
// organization, invocation and row key of request_attempt_sets.
func TestReadScopeFields(t *testing.T) {
	b, err := json.Marshal(ReadScope{OrgID: "org", InvocationID: "inv", RowKey: 7})
	require.NoError(t, err)
	require.JSONEq(t, `{"org_id":"org","invocation_id":"inv","row_key":7}`, string(b))
}

func TestWireBound(t *testing.T) {
	require.Equal(t, 256*1024, MaxWireBytes)
	// The size guard and a parse failure return the same error, so Decode
	// cannot show which one refused an input: this pins the bound's value only.
	// No canonical capture reaches it (the largest recorded one is 166,604 bytes).
	_, err := Decode(strings.Repeat("x", MaxWireBytes+1))
	require.Error(t, err, "an oversize capture scalar must be refused")
}

func mustDecode(t *testing.T, raw string) *AttemptCapture {
	t.Helper()
	c, err := Decode(raw)
	require.NoError(t, err)
	return c
}
