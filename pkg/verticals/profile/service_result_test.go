package profile

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	resultRevision = "rev-1"
	resultText     = "é X7"
	resultFinding  = `{"field":"text","start":3,"end":5,"type":"marker"}`
	resultEmpty    = `{"revision":"rev-1","findings":[]}`
)

func serviceResultFixture(t *testing.T) (*ServiceSchemas, ServiceDecl) {
	t.Helper()
	d := projectionDecl()
	d.ReplyByteCap = 8192
	s, err := CompileServiceSchemas(d)
	require.NoError(t, err)
	return s, d
}

func TestDecodeServiceResultByteSpans(t *testing.T) {
	s, d := serviceResultFixture(t)
	for _, tc := range []struct {
		name  string
		text  string
		start int
		end   int
		match string
	}{
		{"ASCII after multibyte rune", resultText, 3, 5, "X7"},
		{"whole multibyte rune", resultText, 0, 2, "é"},
		{"same byte length, different boundaries", "a X77", 1, 5, " X77"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"revision":"rev-1","findings":[{"field":"text","start":%d,"end":%d,"type":"marker"}]}`, tc.start, tc.end)
			got, err := decodeServiceResult([]byte(body), s, d, resultRevision, tc.text, []string{"marker"}, len(body))
			require.NoError(t, err)
			require.Equal(t, []serviceSpan{{Field: "text", Start: tc.start, End: tc.end, Type: "marker"}}, got)
			require.Equal(t, tc.match, tc.text[got[0].Start:got[0].End])
		})
	}
}

func TestDecodeServiceResultRejectsSpansAtomically(t *testing.T) {
	s, d := serviceResultFixture(t)
	for _, tc := range []struct {
		name, field string
		start, end  int
	}{
		{"start inside rune", "text", 1, 5},
		{"end past text", "text", 3, 6},
		{"reversed", "text", 5, 3},
		{"empty", "text", 3, 3},
		{"end inside rune", "text", 0, 1},
		{"negative start", "text", -1, 5},
		{"source field is not the wire field", "prompt", 3, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"revision":"rev-1","findings":[%s,{"field":%q,"start":%d,"end":%d,"type":"marker"}]}`, resultFinding, tc.field, tc.start, tc.end)
			got, err := decodeServiceResult([]byte(body), s, d, resultRevision, resultText, []string{"marker"}, len(body))
			require.ErrorIs(t, err, ErrServiceResultSpan)
			require.Nil(t, got)
		})
	}
}

func TestDecodeServiceResultSchemaRefusals(t *testing.T) {
	s, d := serviceResultFixture(t)
	for _, tc := range []struct {
		name, body string
		want       ServiceResultError
	}{
		{"wrong revision", `{"revision":"rev-2","findings":[]}`, ErrServiceResultVersion},
		{"missing revision", `{"findings":[]}`, ErrServiceResultSchema},
		{"null revision", `{"revision":null,"findings":[]}`, ErrServiceResultSchema},
		{"missing findings", `{"revision":"rev-1"}`, ErrServiceResultSchema},
		{"null findings", `{"revision":"rev-1","findings":null}`, ErrServiceResultSchema},
		{"object findings", `{"revision":"rev-1","findings":{}}`, ErrServiceResultSchema},
		{"null envelope", `null`, ErrServiceResultSchema},
		{"truncated envelope", `{"revision":"rev-1","findings":[]`, ErrServiceResultSchema},
		{"invalid reply UTF-8", `{"revision":"rev-1` + "\xff" + `","findings":[]}`, ErrServiceResultSchema},
		{"second document", resultEmpty + ` {}`, ErrServiceResultSchema},
		{"duplicate envelope member", `{"revision":"rev-1","findings":[],"findings":[]}`, ErrServiceResultSchema},
		{"unknown envelope member", `{"revision":"rev-1","findings":[],"extra":0}`, ErrServiceResultSchema},
		{"member name is case-sensitive", `{"revision":"rev-1","Findings":[]}`, ErrServiceResultSchema},
		{"null item", `{"revision":"rev-1","findings":[null]}`, ErrServiceResultSchema},
		{"omitted offset", `{"revision":"rev-1","findings":[{"field":"text","end":5,"type":"marker"}]}`, ErrServiceResultSchema},
		{"null offset", serviceReplyWithFinding(`"start":3`, `"start":null`), ErrServiceResultSchema},
		{"fractional offset", serviceReplyWithFinding(`"start":3`, `"start":3.5`), ErrServiceResultSchema},
		{"quoted offset", serviceReplyWithFinding(`"start":3`, `"start":"3"`), ErrServiceResultSchema},
		{"unrepresentable offset", serviceReplyWithFinding(`"end":5`, `"end":9223372036854775808`), ErrServiceResultSchema},
		{"duplicate finding member", serviceReplyWithFinding(`"start":3`, `"start":3,"\u0073tart":3`), ErrServiceResultSchema},
		{"unknown finding member", serviceReplyWithFinding(`"start":3`, `"start":3,"extra":0`), ErrServiceResultSchema},
		{"unapproved finding type", serviceReplyWithFinding(`"marker"`, `"other"`), ErrServiceResultSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeServiceResult([]byte(tc.body), s, d, resultRevision, resultText, []string{"marker"}, len(tc.body))
			var typed ServiceResultError
			require.ErrorAs(t, err, &typed)
			require.Equal(t, tc.want, typed)
			require.Nil(t, got)
		})
	}
}

func serviceReplyWithFinding(old, replacement string) string {
	return `{"revision":"rev-1","findings":[` + strings.Replace(resultFinding, old, replacement, 1) + `]}`
}

func TestDecodeServiceResultEmptyAndByteCap(t *testing.T) {
	s, d := serviceResultFixture(t)
	got, err := decodeServiceResult([]byte(resultEmpty), s, d, resultRevision, resultText, nil, len(resultEmpty))
	require.NoError(t, err)
	require.Equal(t, []serviceSpan{}, got)

	got, err = decodeServiceResult([]byte(resultEmpty+" "), s, d, resultRevision, resultText, nil, len(resultEmpty))
	require.ErrorIs(t, err, ErrServiceResultOverflow)
	require.Nil(t, got)

	d.ReplyByteCap = len(resultEmpty) - 1
	got, err = decodeServiceResult([]byte(resultEmpty), s, d, resultRevision, resultText, nil, len(resultEmpty))
	require.ErrorIs(t, err, ErrServiceResultOverflow)
	require.Nil(t, got)
}

func TestDecodeServiceResultFindingCount(t *testing.T) {
	s, d := serviceResultFixture(t)
	body := `{"revision":"rev-1","findings":[` + strings.Repeat(resultFinding+",", 63) + resultFinding
	full := body + `]}`
	got, err := decodeServiceResult([]byte(full), s, d, resultRevision, resultText, []string{"marker"}, len(full))
	require.NoError(t, err)
	require.Len(t, got, 64)

	over := body + `,` + resultFinding + `]}`
	got, err = decodeServiceResult([]byte(over), s, d, resultRevision, resultText, []string{"marker"}, len(over))
	require.ErrorIs(t, err, ErrServiceResultOverflow)
	require.Nil(t, got)
}

func TestDecodeServiceResultPinMismatch(t *testing.T) {
	s, d := serviceResultFixture(t)
	d.Output = d.Input
	got, err := decodeServiceResult([]byte(resultEmpty), s, d, resultRevision, resultText, nil, len(resultEmpty))
	require.ErrorIs(t, err, ErrServiceResultSchema)
	require.Nil(t, got)
}

func TestDecodeServiceResultRequiresValidCallContext(t *testing.T) {
	s, d := serviceResultFixture(t)
	for _, tc := range []struct {
		name, revision, text string
		capBytes             int
		want                 ServiceResultError
	}{
		{"unset cap", resultRevision, resultText, 0, ErrServiceResultOverflow},
		{"unset revision", "", resultText, len(resultEmpty), ErrServiceResultVersion},
		{"invalid projected UTF-8", resultRevision, "\xff X7", len(resultEmpty), ErrServiceResultSpan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeServiceResult([]byte(resultEmpty), s, d, tc.revision, tc.text, nil, tc.capBytes)
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, got)
		})
	}
}
