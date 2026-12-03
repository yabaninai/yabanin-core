package audit

import (
	"strconv"
	"strings"
	"testing"
)

// Five requests with declared token counts: a prompt sent once, a distinct
// prompt, the first prompt repeated, and two without prompts. Exact reuse
// can only hit the third row, so the avoided tokens are its own 12 + 7.
const (
	sniffRowAlpha  = `{"model":"gpt-4o","messages":[{"content":"alpha"}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`
	sniffRowBeta   = `{"model":"gpt-4o","messages":[{"content":"beta"}],"usage":{"prompt_tokens":11,"completion_tokens":5}}`
	sniffRowRepeat = `{"model":"gpt-4o","messages":[{"content":"alpha"}],"usage":{"prompt_tokens":12,"completion_tokens":7}}`
	sniffRowBare1  = `{"model":"gpt-4o","usage":{"prompt_tokens":13,"completion_tokens":2}}`
	sniffRowBare2  = `{"model":"gpt-4o","usage":{"prompt_tokens":14,"completion_tokens":9}}`
	sniffBadLine   = "this line is not a request"
)

var sniffRows = []string{sniffRowAlpha, sniffRowBeta, sniffRowRepeat, sniffRowBare1, sniffRowBare2}

// sniffLog places the malformed line at position badAt (0 = first, 5 = last)
// around the same five requests.
func sniffLog(badAt int) string {
	lines := append([]string(nil), sniffRows[:badAt]...)
	lines = append(lines, sniffBadLine)
	lines = append(lines, sniffRows[badAt:]...)
	return strings.Join(lines, "\n") + "\n"
}

// sniffTransports are the ingest routes a log can take: the extension selects
// JSONL outright, while a nameless file and stdin must recognize the format.
var sniffTransports = map[string]func(t *testing.T, log string, opts IngestOptions) ([]Record, IngestStats, error){
	"jsonl-file": func(t *testing.T, log string, opts IngestOptions) ([]Record, IngestStats, error) {
		t.Helper()
		return Ingest(t.Context(), writeFile(t, "requests.jsonl", log), opts)
	},
	"plain-file": func(t *testing.T, log string, opts IngestOptions) ([]Record, IngestStats, error) {
		t.Helper()
		return Ingest(t.Context(), writeFile(t, "requests", log), opts)
	},
	"stdin": func(t *testing.T, log string, opts IngestOptions) ([]Record, IngestStats, error) {
		t.Helper()
		return IngestReader(t.Context(), strings.NewReader(log), "", opts)
	},
}

func TestSniff_MalformedLinePositionAndTransportAgree(t *testing.T) {
	opts := IngestOptions{NoPrompts: true, Provider: "operator-test-provider"}
	for _, badAt := range []int{0, 1, 5} {
		for transport, ingest := range sniffTransports {
			label := "bad line at " + strconv.Itoa(badAt) + " via " + transport
			recs, stats, err := ingest(t, sniffLog(badAt), opts)
			if err != nil {
				t.Fatalf("%s: %v", label, err)
			}
			assertSniffedAccounting(t, label, recs, stats)
			assertOneExactHit(t, label, recs)
		}
	}
}

// assertSniffedAccounting checks the independently counted ingestion result:
// five requests in input order, the malformed line as the single skip, no raw
// prompt text and the whole-file provider on every record.
func assertSniffedAccounting(t *testing.T, label string, recs []Record, stats IngestStats) {
	t.Helper()
	if stats.ParseErrorCount != 1 {
		t.Errorf("%s: skipped=%d, want the malformed line alone", label, stats.ParseErrorCount)
	}
	if got := stats.Parsed + stats.ParseErrorCount; got != 6 {
		t.Errorf("%s: denominator=%d, want 6", label, got)
	}
	if stats.Parsed != 5 || len(stats.ParseErrorExamples) != 1 {
		t.Errorf("%s: parsed=%d examples=%d, want 5 and 1", label, stats.Parsed, len(stats.ParseErrorExamples))
	}
	var tokens []string
	for _, r := range recs {
		tokens = append(tokens, strconv.Itoa(r.PromptTokens))
		if r.Prompt != "" {
			t.Errorf("%s: raw prompt %q survived --no-prompts", label, r.Prompt)
		}
		if r.Provider != "operator-test-provider" {
			t.Errorf("%s: provider = %q, want the whole-file override", label, r.Provider)
		}
	}
	// Request order survives: 10, 11, 12, 13, 14 prompt tokens.
	if got, want := strings.Join(tokens, ","), "10,11,12,13,14"; got != want {
		t.Errorf("%s: prompt tokens %s, want %s", label, got, want)
	}
}

// assertOneExactHit checks the simulated reuse over five parsed records: one
// hit on the repeated row avoids its own 19 tokens, and the cache-off control
// avoids nothing.
func assertOneExactHit(t *testing.T, label string, recs []Record) {
	t.Helper()
	res, err := SimulateCache(recs, SimCacheOptions{Mode: ModeExact})
	if err != nil {
		t.Fatalf("%s: simulate: %v", label, err)
	}
	if res.Requests != 5 || res.Hits != 1 || res.TokensAvoided != 19 {
		t.Errorf("%s: requests=%d hits=%d avoided=%d, want 5/1/19",
			label, res.Requests, res.Hits, res.TokensAvoided)
	}
	off, err := SimulateCache(recs, SimCacheOptions{Mode: ModeOff})
	if err != nil {
		t.Fatalf("%s: simulate off: %v", label, err)
	}
	if off.Hits != 0 || off.TokensAvoided != 0 {
		t.Errorf("%s: cache off avoided %d tokens over %d hits, want 0/0", label, off.TokensAvoided, off.Hits)
	}
}

func TestSniff_CleanCSVHeaderStillSelectsCSV(t *testing.T) {
	// The same five requests as CSV: the header names a model column, so the
	// stream is CSV and nothing is skipped.
	const csv = "model,prompt,tokens_in,tokens_out\n" +
		"gpt-4o,alpha,10,3\n" +
		"gpt-4o,beta,11,5\n" +
		"gpt-4o,alpha,12,7\n" +
		"gpt-4o,,13,2\n" +
		"gpt-4o,,14,9\n"
	recs, stats, err := IngestReader(t.Context(), strings.NewReader(csv), "", IngestOptions{})
	if err != nil {
		t.Fatalf("csv via stdin: %v", err)
	}
	if len(recs) != 5 || stats.ParseErrorCount != 0 {
		t.Fatalf("csv via stdin: parsed=%d skipped=%d, want 5/0", len(recs), stats.ParseErrorCount)
	}
	assertOneExactHit(t, "csv via stdin", recs)

	// A quoted prompt may span lines and its continuation may begin with '{';
	// the recognized header still decides the format.
	const multiline = "model,prompt,tokens_in,tokens_out\n" +
		"gpt-4o,\"line one\n" +
		"{brace} line two\",10,3\n" +
		"gpt-4o,plain,11,5\n"
	recs, stats, err = IngestReader(t.Context(), strings.NewReader(multiline), "", IngestOptions{})
	if err != nil {
		t.Fatalf("multiline csv via stdin: %v", err)
	}
	if len(recs) != 2 || stats.ParseErrorCount != 0 {
		t.Fatalf("multiline csv via stdin: parsed=%d skipped=%d, want 2/0", len(recs), stats.ParseErrorCount)
	}
	if recs[0].Prompt != "line one\n{brace} line two" || recs[0].PromptTokens != 10 {
		t.Errorf("multiline prompt = %q tokens=%d", recs[0].Prompt, recs[0].PromptTokens)
	}
}

func TestSniff_LookaheadIsBounded(t *testing.T) {
	// Unrecognized leading lines are skipped while a JSON object is looked
	// for, but only within the first sniffLookahead lines.
	inside := strings.Repeat(sniffBadLine+"\n", sniffLookahead-1) + sniffRowAlpha + "\n"
	recs, stats, err := IngestReader(t.Context(), strings.NewReader(inside), "", IngestOptions{})
	if err != nil {
		t.Fatalf("%d leading bad lines then a request: %v", sniffLookahead-1, err)
	}
	if len(recs) != 1 || stats.ParseErrorCount != sniffLookahead-1 {
		t.Errorf("parsed=%d skipped=%d, want 1 and %d", len(recs), stats.ParseErrorCount, sniffLookahead-1)
	}

	// Skipped lines never reach the record cap.
	capped := strings.Repeat(sniffBadLine+"\n", 3) + sniffRowAlpha + "\n" + sniffRowBeta + "\n"
	recs, stats, err = IngestReader(t.Context(), strings.NewReader(capped), "", IngestOptions{MaxRecords: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || !stats.WasTruncated || stats.ParseErrorCount != 3 {
		t.Errorf("cap: parsed=%d truncated=%v skipped=%d, want 1/true/3",
			len(recs), stats.WasTruncated, stats.ParseErrorCount)
	}
}

func TestSniff_UnrecognizedInputIsRejected(t *testing.T) {
	beyond := strings.Repeat(sniffBadLine+"\n", sniffLookahead) + sniffRowAlpha + "\n"
	rejected := map[string]string{
		"plain text only":      "hello\nworld\n",
		"csv header no model":  "a,b\n1,2\n",
		"json past the window": beyond,
	}
	for name, input := range rejected {
		_, _, err := IngestReader(t.Context(), strings.NewReader(input), "", IngestOptions{})
		if err == nil || !strings.Contains(err.Error(), "no recognized model column") {
			t.Errorf("%s: err = %v, want the CSV header error", name, err)
		}
	}

	// Counted input is not an ingest error: no records and every line skipped,
	// so the CLI rejects it as an empty result instead of rendering a report.
	counted := map[string]struct {
		input   string
		skipped int
	}{
		"blank lines only":        {"\n\n  \n", 0},
		"json without audit data": {"{\"foo\":1}\n{\"bar\":2}\n", 2},
	}
	for name, tc := range counted {
		recs, stats, err := IngestReader(t.Context(), strings.NewReader(tc.input), "", IngestOptions{})
		if err != nil || len(recs) != 0 || stats.ParseErrorCount != tc.skipped {
			t.Errorf("%s: records=%d skipped=%d err=%v, want 0/%d/no error",
				name, len(recs), stats.ParseErrorCount, err, tc.skipped)
		}
	}
}
