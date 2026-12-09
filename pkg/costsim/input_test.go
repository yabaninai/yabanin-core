package audit

import (
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"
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
	// A malformed row that still opens a JSON object.
	sniffBrokenRow = "{broken"

	// sniffQuotedPrompt is one CSV field holding a line break and a brace.
	sniffQuotedPrompt = "line one\n{brace} line two"
)

var sniffRows = []string{sniffRowAlpha, sniffRowBeta, sniffRowRepeat, sniffRowBare1, sniffRowBare2}

type dataErrorReader struct {
	data string
	err  error
}

func (r *dataErrorReader) Read(p []byte) (int, error) {
	if r.data == "" {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if r.data != "" {
		return n, nil
	}
	return n, r.err
}

func TestIngestReaderPreservesDataAndReadError(t *testing.T) {
	sentinel := errors.New("input failed after data")
	for _, tc := range []struct{ name, input, format string }{
		{"detected jsonl", sniffRowAlpha + "\n", "auto"},
		{"detected jsonl no newline", sniffRowAlpha, "auto"},
		{"declared jsonl", sniffRowAlpha + "\n", "jsonl"},
		{"detected csv", "model,prompt_tokens\ngpt-4o,10\n", "auto"},
		{"declared csv", "model,prompt_tokens\ngpt-4o,10\n", "csv"},
		{"detected malformed prefix", "garbage\n" + sniffRowAlpha + "\n", "auto"},
		{"detected multiline header", "model,\"other\ncolumn\"\ngpt-4o,x\n", "auto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &dataErrorReader{data: tc.input, err: sentinel}
			recs, stats, err := IngestReader(t.Context(), r, "", IngestOptions{Format: tc.format})
			require.ErrorIs(t, err, sentinel)
			require.Nil(t, recs)
			require.Equal(t, IngestStats{}, stats)
		})
	}
}

func TestCSVCapPreservesObservedReadError(t *testing.T) {
	sentinel := errors.New("read failed with CSV data")
	for _, format := range []string{"csv", "auto"} {
		for _, ending := range []string{"gpt-4o,20", "gpt-4o,20\n"} {
			t.Run(format+strconv.Quote(ending), func(t *testing.T) {
				// The error occurs after sniffing, in the read that supplies row two.
				input := io.MultiReader(strings.NewReader("model,prompt_tokens\ngpt-4o,10\n"),
					&dataErrorReader{data: ending, err: sentinel})
				rows, stats, err := IngestReader(t.Context(), input, "", IngestOptions{Format: format, MaxRecords: 2})
				require.ErrorIs(t, err, sentinel)
				require.Nil(t, rows)
				require.Equal(t, IngestStats{}, stats)
			})
		}
	}
}

func TestCSVCapDoesNotReadPastLimit(t *testing.T) {
	for _, format := range []string{"csv", "auto"} {
		t.Run(format, func(t *testing.T) {
			input := io.MultiReader(strings.NewReader("model,prompt_tokens\ngpt-4o,10\ngpt-4o,20\n"),
				iotest.ErrReader(errors.New("read past record cap")))
			rows, stats, err := IngestReader(t.Context(), input, "", IngestOptions{Format: format, MaxRecords: 2})
			require.NoError(t, err)
			require.Len(t, rows, 2)
			require.Equal(t, 20, rows[1].PromptTokens)
			require.True(t, stats.WasTruncated)
		})
	}
}

func TestCSVCapErrorInReadAhead(t *testing.T) {
	sentinel := errors.New("read-ahead failed")
	for _, format := range []string{"csv", "auto"} {
		t.Run(format, func(t *testing.T) {
			input := &dataErrorReader{data: "model,prompt_tokens\ngpt-4o,10\ngpt-4o,20\n", err: sentinel}
			rows, stats, err := IngestReader(t.Context(), input, "", IngestOptions{Format: format, MaxRecords: 2})
			require.ErrorIs(t, err, sentinel)
			require.Nil(t, rows)
			require.Equal(t, IngestStats{}, stats)
		})
	}
}

func TestDeclaredJSONLStopsAtRecordCap(t *testing.T) {
	for _, tc := range []struct{ name, format string }{
		{"requests.ndjson", "auto"},
		{"requests.csv", "openai-jsonl"},
	} {
		input := io.MultiReader(strings.NewReader(sniffRowAlpha+"\n"), iotest.ErrReader(errors.New("read past record cap")))
		recs, stats, err := IngestReader(t.Context(), input, tc.name, IngestOptions{Format: tc.format, MaxRecords: 1})
		require.NoError(t, err, tc.name)
		require.Len(t, recs, 1)
		require.Equal(t, 10, recs[0].PromptTokens)
		require.True(t, stats.WasTruncated)
	}
}

func TestSniff_QuotedHeaderAtPrefixBoundary(t *testing.T) {
	const start, end = "model,\"ignored\n{", "\"\n"
	fill := strings.Repeat("x", sniffPrefixBytes-len(start)-len(end))
	header := start + fill + end
	recs, stats, err := IngestReader(t.Context(), strings.NewReader(header+"gpt-4o,x\n"), "", IngestOptions{})
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "gpt-4o", recs[0].Model)
	require.Zero(t, stats.ParseErrorCount)

	// Beyond the sniff window the header cannot protect the brace on line 2.
	long := start + fill + "xx" + end + "gpt-4o,x\n"
	recs, stats, err = IngestReader(t.Context(), strings.NewReader(long), "", IngestOptions{})
	require.NoError(t, err)
	require.Empty(t, recs)
	require.Equal(t, 3, stats.ParseErrorCount)
	recs, _, err = IngestReader(t.Context(), strings.NewReader(long), "requests.csv", IngestOptions{})
	require.NoError(t, err)
	require.Len(t, recs, 1)
}

// sniffLog places a malformed line at position badAt (0 = first, 5 = last)
// around the same five requests.
func sniffLog(badAt int, badLine string) string {
	lines := append([]string(nil), sniffRows[:badAt]...)
	lines = append(lines, badLine)
	lines = append(lines, sniffRows[badAt:]...)
	return strings.Join(lines, "\n") + "\n"
}

// sniffFixture is one input with the result counted by hand: the prompt
// tokens of its parsed records in input order, and its skipped lines. Every
// fixture repeats exactly one prompt before a later row, so exact reuse
// avoids only that row's own 12 + 7 tokens.
type sniffFixture struct {
	name    string
	ext     string // the file-name extension that declares the format
	input   string
	tokens  string
	skipped int
}

var sniffFixtures = []sniffFixture{
	{"malformed line first", ".jsonl", sniffLog(0, sniffBadLine), "10,11,12,13,14", 1},
	{"malformed line second", ".jsonl", sniffLog(1, sniffBadLine), "10,11,12,13,14", 1},
	{"malformed line last", ".jsonl", sniffLog(5, sniffBadLine), "10,11,12,13,14", 1},
	{"malformed row opening a brace first", ".jsonl", sniffLog(0, sniffBrokenRow), "10,11,12,13,14", 1},
	{"plain csv header", ".csv", "model,prompt,tokens_in,tokens_out\n" +
		"gpt-4o,alpha,10,3\ngpt-4o,beta,11,5\ngpt-4o,alpha,12,7\ngpt-4o,,13,2\ngpt-4o,,14,9\n",
		"10,11,12,13,14", 0},
	{"quoted header field spanning lines", ".csv", "model,\"ignored\ncolumn\",prompt,tokens_in,tokens_out\n" +
		"gpt-4o,x,alpha,10,3\ngpt-4o,x,beta,11,5\ngpt-4o,x,alpha,12,7\n",
		"10,11,12", 0},
	{"header column opening a brace", ".csv", "{annotation},model,prompt,tokens_in,tokens_out\n" +
		"a,gpt-4o,alpha,10,3\nb,gpt-4o,beta,11,5\na,gpt-4o,alpha,12,7\n",
		"10,11,12", 0},
	{"quoted data field spanning lines", ".csv", "model,prompt,tokens_in,tokens_out\n" +
		"gpt-4o,\"" + sniffQuotedPrompt + "\",10,3\ngpt-4o,plain,11,5\ngpt-4o,\"" + sniffQuotedPrompt + "\",12,7\n",
		"10,11,12", 0},
}

// sniffDeclared reads the input from a file whose extension states its format.
func sniffDeclared(t *testing.T, ext, input string, opts IngestOptions) ([]Record, IngestStats, error) {
	t.Helper()
	return Ingest(t.Context(), writeFile(t, "requests"+ext, input), opts)
}

// sniffUndeclared are the transports that must recognize the format
// themselves: a file name that states nothing, and stdin.
var sniffUndeclared = []struct {
	name   string
	ingest func(t *testing.T, input string, opts IngestOptions) ([]Record, IngestStats, error)
}{
	{"nameless file", func(t *testing.T, input string, opts IngestOptions) ([]Record, IngestStats, error) {
		t.Helper()
		return Ingest(t.Context(), writeFile(t, "requests", input), opts)
	}},
	{"stdin", func(t *testing.T, input string, opts IngestOptions) ([]Record, IngestStats, error) {
		t.Helper()
		return IngestReader(t.Context(), strings.NewReader(input), "", opts)
	}},
}

func TestSniff_EveryTransportReadsTheSameBytes(t *testing.T) {
	opts := IngestOptions{NoPrompts: true, Provider: "operator-test-provider"}
	for _, fx := range sniffFixtures {
		t.Run(fx.name, func(t *testing.T) {
			requests := len(strings.Split(fx.tokens, ","))
			want, wantStats, err := sniffDeclared(t, fx.ext, fx.input, opts)
			require.NoError(t, err)
			assertSniffedAccounting(t, "declared file", want, wantStats, fx)
			assertOneExactHit(t, "declared file", want, requests)

			for _, tr := range sniffUndeclared {
				recs, stats, err := tr.ingest(t, fx.input, opts)
				require.NoError(t, err, tr.name)
				require.Equal(t, want, recs, tr.name)
				require.Equal(t, wantStats, stats, tr.name)
				assertSniffedAccounting(t, tr.name, recs, stats, fx)
				assertOneExactHit(t, tr.name, recs, requests)
			}
		})
	}
}

func TestSniff_MalformedBraceLineBeforeJSONL(t *testing.T) {
	const jsonl = "{annotation},model,notes\n{\"bad\":\n{\"model\":\"gpt-4o\"}\n"
	for _, tr := range sniffUndeclared {
		recs, stats, err := tr.ingest(t, jsonl, IngestOptions{})
		require.NoError(t, err, tr.name)
		require.Len(t, recs, 1, tr.name)
		require.Equal(t, "gpt-4o", recs[0].Model, tr.name)
		require.Equal(t, 2, stats.ParseErrorCount, tr.name)
		require.Equal(t, 1, stats.Parsed, tr.name)
	}

	// A malformed brace-leading CSV data field without a later JSON object is
	// still parsed as CSV, not reclassified by its first character.
	const csvInput = "{annotation},model,prompt,tokens_in\n{literal},gpt-4o,brace,10\n"
	for _, tr := range sniffUndeclared {
		recs, stats, err := tr.ingest(t, csvInput, IngestOptions{})
		require.NoError(t, err, tr.name)
		require.Len(t, recs, 1, tr.name)
		require.Equal(t, "gpt-4o", recs[0].Model, tr.name)
		require.Equal(t, 10, recs[0].PromptTokens, tr.name)
		require.Zero(t, stats.ParseErrorCount, tr.name)
	}
}

func TestSniff_ErrorImmediatelyAfterHeader(t *testing.T) {
	want := errors.New("post-header read failed")
	r := iotest.OneByteReader(io.MultiReader(strings.NewReader("model,notes\n"), iotest.ErrReader(want)))
	_, _, err := IngestReader(t.Context(), r, "", IngestOptions{})
	require.ErrorIs(t, err, want)
}

// assertSniffedAccounting checks the ingestion result against the hand count:
// the prompt tokens in input order, the skipped lines, no raw prompt text and
// the whole-file provider on every record.
func assertSniffedAccounting(t *testing.T, label string, recs []Record, stats IngestStats, want sniffFixture) {
	t.Helper()
	tokens := make([]string, 0, len(recs))
	for _, r := range recs {
		tokens = append(tokens, strconv.Itoa(r.PromptTokens))
		if r.Prompt != "" {
			t.Errorf("%s: raw prompt %q survived --no-prompts", label, r.Prompt)
		}
		if r.Provider != "operator-test-provider" {
			t.Errorf("%s: provider = %q, want the whole-file override", label, r.Provider)
		}
	}
	if got := strings.Join(tokens, ","); got != want.tokens {
		t.Errorf("%s: prompt tokens %s, want %s", label, got, want.tokens)
	}
	if stats.ParseErrorCount != want.skipped || len(stats.ParseErrorExamples) != want.skipped {
		t.Errorf("%s: skipped=%d examples=%d, want %d", label, stats.ParseErrorCount, len(stats.ParseErrorExamples), want.skipped)
	}
	if stats.Parsed+stats.ParseErrorCount != len(tokens)+want.skipped {
		t.Errorf("%s: denominator=%d, want %d", label, stats.Parsed+stats.ParseErrorCount, len(tokens)+want.skipped)
	}
}

// assertOneExactHit checks the simulated reuse over requests records: one hit
// on the repeated row avoids its own 19 tokens, and the cache-off control
// avoids nothing.
func assertOneExactHit(t *testing.T, label string, recs []Record, requests int) {
	t.Helper()
	res, err := SimulateCache(recs, SimCacheOptions{Mode: ModeExact})
	if err != nil {
		t.Fatalf("%s: simulate: %v", label, err)
	}
	if res.Requests != requests || res.Hits != 1 || res.TokensAvoided != 19 {
		t.Errorf("%s: requests=%d hits=%d avoided=%d, want %d/1/19",
			label, res.Requests, res.Hits, res.TokensAvoided, requests)
	}
	off, err := SimulateCache(recs, SimCacheOptions{Mode: ModeOff})
	if err != nil {
		t.Fatalf("%s: simulate off: %v", label, err)
	}
	if off.Requests != 0 || off.Hits != 0 || off.TokensAvoided != 0 {
		t.Errorf("%s: cache off requests=%d hits=%d avoided=%d, want 0/0/0", label, off.Requests, off.Hits, off.TokensAvoided)
	}
}

func TestSniff_QuotedFieldKeepsItsBytes(t *testing.T) {
	// With prompts kept, a field holding a line break and a brace reaches the
	// record whole from stdin, exactly as from a .csv file.
	const input = "model,prompt,tokens_in,tokens_out\n" +
		"gpt-4o,\"" + sniffQuotedPrompt + "\",10,3\n" +
		"gpt-4o,plain,11,5\n"
	want, _, err := Ingest(t.Context(), writeFile(t, "requests.csv", input), IngestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fromStdin, stats, err := IngestReader(t.Context(), strings.NewReader(input), "", IngestOptions{})
	if err != nil {
		t.Fatalf("csv via stdin: %v", err)
	}
	if !reflect.DeepEqual(fromStdin, want) {
		t.Errorf("stdin records %+v, want the .csv file's %+v", fromStdin, want)
	}
	if len(fromStdin) != 2 || stats.ParseErrorCount != 0 {
		t.Fatalf("csv via stdin: parsed=%d skipped=%d, want 2/0", len(fromStdin), stats.ParseErrorCount)
	}
	if fromStdin[0].Prompt != sniffQuotedPrompt || fromStdin[0].PromptTokens != 10 {
		t.Errorf("quoted prompt = %q tokens=%d, want %q and 10", fromStdin[0].Prompt, fromStdin[0].PromptTokens, sniffQuotedPrompt)
	}
}

func TestSniff_QuotedHeaderWithoutPromptColumn(t *testing.T) {
	// A header whose quoted field spans lines, with no prompt column: the
	// second value is an unrecognized column, so the row keeps only its model
	// and token count, from stdin as from a .csv file.
	const input = "model,\"ignored\ncolumn\",tokens_in\ngpt-4o,x,10\n"
	want, _, err := Ingest(t.Context(), writeFile(t, "requests.csv", input), IngestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	recs, stats, err := IngestReader(t.Context(), strings.NewReader(input), "", IngestOptions{})
	if err != nil {
		t.Fatalf("csv via stdin: %v", err)
	}
	if !reflect.DeepEqual(recs, want) {
		t.Fatalf("stdin records %+v, want the .csv file's %+v", recs, want)
	}
	if len(recs) != 1 || stats.ParseErrorCount != 0 {
		t.Fatalf("csv via stdin: parsed=%d skipped=%d, want 1/0", len(recs), stats.ParseErrorCount)
	}
	require.Equal(t, "gpt-4o", recs[0].Model)
	require.Empty(t, recs[0].Prompt)
	require.Equal(t, 10, recs[0].PromptTokens)
	require.Zero(t, recs[0].CompletionTokens)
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

func TestSniff_RecognitionReadsABoundedPrefix(t *testing.T) {
	// A malformed leading line is skipped, however long, when the JSON object
	// after it lies within the recognized prefix...
	long := strings.Repeat("x", sniffPrefixBytes-4096)
	recs, stats, err := IngestReader(t.Context(), strings.NewReader(long+"\n"+sniffRowAlpha+"\n"), "", IngestOptions{})
	if err != nil {
		t.Fatalf("long leading line then a request: %v", err)
	}
	if len(recs) != 1 || stats.ParseErrorCount != 1 {
		t.Errorf("parsed=%d skipped=%d, want 1 and 1", len(recs), stats.ParseErrorCount)
	}

	// ...and one that fills the whole prefix hides the request behind it, so
	// the input is read as CSV and fails on that line as its header.
	beyond := strings.Repeat("x", sniffPrefixBytes+1)
	_, _, err = IngestReader(t.Context(), strings.NewReader(beyond+"\n"+sniffRowAlpha+"\n"), "", IngestOptions{})
	if err == nil || !strings.Contains(err.Error(), "no recognized model column") {
		t.Errorf("leading line past the prefix: err = %v, want the CSV header error", err)
	}
}

func TestSniff_UnrecognizedInputIsRejected(t *testing.T) {
	beyond := strings.Repeat(sniffBadLine+"\n", sniffLookahead) + sniffRowAlpha + "\n"
	const noModel = "no recognized model column"
	rejected := map[string]struct{ input, want string }{
		"plain text only":           {"hello\nworld\n", noModel},
		"csv header no model":       {"a,b\n1,2\n", noModel},
		"header quote never closed": {"model,\"never closes\n1,2\n", `extraneous or missing " in quoted-field`},
		"json past the window":      {beyond, noModel},
	}
	for name, tc := range rejected {
		_, _, err := IngestReader(t.Context(), strings.NewReader(tc.input), "", IngestOptions{})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to contain %q", name, err, tc.want)
		}
	}

	// Counted input is not an ingest error: no records and every line skipped,
	// so the CLI rejects it as an empty result instead of rendering a report.
	// A line opening a brace is a malformed JSON row unless it is a CSV header
	// naming a model column, so such a header without one is counted too.
	counted := map[string]struct {
		input   string
		skipped int
	}{
		"blank lines only":        {"\n\n  \n", 0},
		"json without audit data": {"{\"foo\":1}\n{\"bar\":2}\n", 2},
		"brace header no model":   {"{annotation},tokens_in\n1,2\n", 2},
	}
	for name, tc := range counted {
		recs, stats, err := IngestReader(t.Context(), strings.NewReader(tc.input), "", IngestOptions{})
		if err != nil || len(recs) != 0 || stats.ParseErrorCount != tc.skipped {
			t.Errorf("%s: records=%d skipped=%d err=%v, want 0/%d/no error",
				name, len(recs), stats.ParseErrorCount, err, tc.skipped)
		}
	}
}
