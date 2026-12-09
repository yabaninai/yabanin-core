package trcli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	audit "github.com/reireirei/yabanin/pkg/costsim"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuditInputAccounting(t *testing.T) {
	const log = `{"model":"gpt-4o","messages":[{"content":"alpha"}]}
{broken}
{"model":"gpt-4o","messages":[{"content":"beta"}]}
{"model":"gpt-4o","messages":[{"content":"alpha"}],"usage":{"prompt_tokens":8,"completion_tokens":3}}
{"model_used":"gpt-4o","tokens_in":700}
{"model_used":"gpt-4o","tokens_in":900}
`
	file := filepath.Join(t.TempDir(), "requests.jsonl")
	require.NoError(t, os.WriteFile(file, []byte(log), 0o600))
	for _, input := range []string{file, "-"} {
		for _, redact := range []string{"--no-prompts=false", "--no-prompts"} {
			cmd := RootCommand()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetIn(strings.NewReader(log))
			cmd.SetArgs([]string{"audit", input, "-f", "json", redact, "--provider", "local-pricer"})
			require.NoError(t, cmd.ExecuteContext(t.Context()))
			var report audit.AuditReport
			require.NoError(t, json.Unmarshal(out.Bytes(), &report))
			require.Equal(t, 5, report.S1.Requests)
			require.Equal(t, 6, report.S5.Denominator)
			require.Equal(t, 1, report.S5.Skipped)
			require.Len(t, report.S1.TopProviders, 1)
			require.Equal(t, "local-pricer", report.S1.TopProviders[0].Name)
			require.InDelta(t, 20.0, report.S3.HitRatePct, 1e-9)
			require.Equal(t, 11, report.S3.TokensAvoided)
		}
	}
}

// writeAuditFixture writes a small deterministic OpenAI-style JSONL log to a temp
// file and returns its path. The content exercises multiple models, repeats
// (cache hits), and timestamps so every report section has data.
func writeAuditFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "traffic.jsonl")
	var b strings.Builder
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	iso := now.UTC().Format(time.RFC3339)
	// 40 repeated easy requests (cache hits) + a few hard + an error.
	for i := 0; i < 40; i++ {
		b.WriteString(`{"model":"gpt-4o","created":"` + iso + `","usage":{"prompt_tokens":1200,"completion_tokens":300},"messages":[{"role":"user","content":"Please summarize this text for me."}]}` + "\n")
	}
	for i := 0; i < 10; i++ {
		b.WriteString(`{"model":"gpt-4o","created":"` + iso + `","usage":{"prompt_tokens":4000,"completion_tokens":900},"messages":[{"role":"user","content":"Please debug this failing function and explain why."}]}` + "\n")
	}
	err := os.WriteFile(path, []byte(b.String()), 0o600)
	require.NoError(t, err)
	return path
}

func TestAuditCommand_Markdown(t *testing.T) {
	path := writeAuditFixture(t)
	out, err := runTr(t, "audit", path, "--format", "md")
	require.NoError(t, err)
	// All six section headers must be present.
	for _, hdr := range []string{"## 1. Summary", "## 2. What we found", "## 3. Cache simulation", "## 4. Routing simulation", "## 5. Data quality", "## 6. Recommendations"} {
		assert.Contains(t, out, hdr, "missing section header %q", hdr)
	}
	assert.Contains(t, out, "Combined savings")
}

func TestAuditCommand_JSON(t *testing.T) {
	path := writeAuditFixture(t)
	out, err := runTr(t, "audit", path, "--format", "json")
	require.NoError(t, err)
	var rep map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &rep), "audit --format json must emit valid JSON")
	// The report is a struct; top-level keys must include the section blocks.
	for _, k := range []string{"S1", "S2", "S3", "S4", "S5", "S6", "Savings"} {
		assert.Contains(t, rep, k, "JSON report missing key %q", k)
	}
}

func TestAuditCommand_HTML(t *testing.T) {
	path := writeAuditFixture(t)
	out, err := runTr(t, "audit", path, "--format", "html")
	require.NoError(t, err)
	assert.Contains(t, out, "<!DOCTYPE html>")
	assert.Contains(t, out, "Yabanin Spend Audit")
}

func TestAuditCommand_InvalidCacheMode(t *testing.T) {
	path := writeAuditFixture(t)
	_, err := runTr(t, "audit", path, "--cache-mode", "bogus")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --cache-mode")
}

func TestAuditCommand_InvalidFormat(t *testing.T) {
	path := writeAuditFixture(t)
	_, err := runTr(t, "audit", path, "--format", "bogus")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --format")
}

func TestAuditCommand_NoRecords(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "empty.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(""), 0o600))
	_, err := runTr(t, "audit", path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no records ingested")
}

func TestAuditCommand_WritesOutputFile(t *testing.T) {
	path := writeAuditFixture(t)
	outDir := t.TempDir()
	outPath := filepath.Join(outDir, "report.md")
	_, err := runTr(t, "audit", path, "--format", "md", "--output", outPath)
	require.NoError(t, err)
	data, err := os.ReadFile(outPath) //nolint:gosec // G304: test output path from t.TempDir()
	require.NoError(t, err)
	assert.Contains(t, string(data), "## 1. Summary")
}

func TestAuditCommand_NoNetworkRequired(t *testing.T) {
	// audit must work with no --base-url/--admin-url/--api-key/--org at all.
	path := writeAuditFixture(t)
	out, err := runTr(t, "audit", path, "--format", "md")
	require.NoError(t, err, "audit must not require gateway credentials")
	assert.Contains(t, out, "## 1. Summary")
}

// auditRows are five requests with declared token counts: a prompt sent
// once, a distinct prompt, the first prompt repeated, and two without
// prompts. Exact reuse can only hit the third row, avoiding its own 12 + 7.
const auditRows = `{"model":"gpt-4o","messages":[{"content":"alpha-canary"}],"usage":{"prompt_tokens":10,"completion_tokens":3}}` + "\n" +
	`{"model":"gpt-4o","messages":[{"content":"beta-canary"}],"usage":{"prompt_tokens":11,"completion_tokens":5}}` + "\n" +
	`{"model":"gpt-4o","messages":[{"content":"alpha-canary"}],"usage":{"prompt_tokens":12,"completion_tokens":7}}` + "\n" +
	`{"model":"gpt-4o","usage":{"prompt_tokens":13,"completion_tokens":2}}` + "\n" +
	`{"model":"gpt-4o","usage":{"prompt_tokens":14,"completion_tokens":9}}` + "\n"

// auditRowsCSV carries the same five requests as CSV.
const auditRowsCSV = "model,prompt,tokens_in,tokens_out\n" +
	"gpt-4o,alpha-canary,10,3\n" +
	"gpt-4o,beta-canary,11,5\n" +
	"gpt-4o,alpha-canary,12,7\n" +
	"gpt-4o,,13,2\n" +
	"gpt-4o,,14,9\n"

// auditTieRows are four requests of an unpriced model, so every prompt
// cluster spends $0 and spend alone cannot order them. Prompt "a" repeats.
const auditTieRows = `{"model":"unpriced-model","messages":[{"content":"c"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}` + "\n" +
	`{"model":"unpriced-model","messages":[{"content":"a"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}` + "\n" +
	`{"model":"unpriced-model","messages":[{"content":"b"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}` + "\n" +
	`{"model":"unpriced-model","messages":[{"content":"a"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}` + "\n"

// auditFixture is an input read three ways: a file name that declares its
// format, a nameless file, and stdin. parsed and skipped are counted by hand,
// and every fixture repeats exactly one prompt, so exact reuse avoids only
// that row's own 12 + 7 tokens.
type auditFixture struct {
	name    string
	ext     string // the extension that declares the format
	input   string
	parsed  int
	skipped int
}

var auditSniffFixtures = []auditFixture{
	{"malformed line first", ".jsonl", "this line is not a request\n" + auditRows, 5, 1},
	{"header-like malformed line", ".jsonl", "status,model,notes\n" + auditRows, 5, 1},
	{"malformed row opening a brace first", ".jsonl", "{broken\n" + auditRows, 5, 1},
	{"plain csv header", ".csv", auditRowsCSV, 5, 0},
	{"leading whitespace-only lines", ".csv", " \t\r\n\n  \n" + auditRowsCSV, 5, 0},
	{"brace-leading csv data", ".csv", "status,model,prompt,tokens_in,tokens_out\n" +
		"{},gpt-4o,alpha-canary,10,3\n{other},gpt-4o,beta-canary,11,5\n{},gpt-4o,alpha-canary,12,7\n", 3, 0},
	{"quoted header field spanning lines", ".csv", "model,\"ignored\ncolumn\",prompt,tokens_in,tokens_out\n" +
		"gpt-4o,x,alpha-canary,10,3\ngpt-4o,x,beta-canary,11,5\ngpt-4o,x,alpha-canary,12,7\n", 3, 0},
	{"header column opening a brace", ".csv", "{annotation},model,prompt,tokens_in,tokens_out\n" +
		"a,gpt-4o,alpha-canary,10,3\nb,gpt-4o,beta-canary,11,5\na,gpt-4o,alpha-canary,12,7\n", 3, 0},
}

// auditInvalidInputs are rejected by the CLI. Each names the message it must
// fail with; none may render a report.
var auditInvalidInputs = map[string]struct{ stdin, want string }{
	"plain text only":           {"not a request log\n", "no recognized model column"},
	"csv header without model":  {"a,b\n1,2\n", "no recognized model column"},
	"header quote never closed": {"model,\"never closes\n1,2\n", `extraneous or missing " in quoted-field`},
	"json past the window":      {strings.Repeat("not a request\n", 64) + `{"model":"gpt-4o"}` + "\n", "no recognized model column"},
	"json without audit data":   {`{"foo":1}` + "\n", "no records ingested from - (parsed=0, parse-errors=1)"},
}

// runAuditJSON runs the in-process audit command over input (a path or "-")
// with the given stdin and returns its JSON report.
func runAuditJSON(t *testing.T, stdin, input string, extra ...string) string {
	t.Helper()
	args := append([]string{"audit", input, "-f", "json", "--provider", "local-pricer", "--no-prompts"}, extra...)
	out, err := runTrIn(t, stdin, args...)
	require.NoError(t, err, "audit %s: %s", input, out)
	return out
}

// runAuditStdio runs the in-process audit command with stdout and stderr
// captured apart, so a rejected input can be shown to render no report.
func runAuditStdio(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()
	root := RootCommand()
	root.SilenceErrors = true
	root.SilenceUsage = true
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), errOut.String(), err
}

// auditJSONSections parses a JSON report without Source and GeneratedAt, the
// only fields that may differ between runs over the same bytes.
func auditJSONSections(t *testing.T, out string) map[string]any {
	t.Helper()
	var rep map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &rep), "report: %s", out)
	delete(rep, "Source")
	delete(rep, "GeneratedAt")
	return rep
}

// assertAuditAccounting checks a report against the hand count: the parsed
// and skipped lines, one exact hit on the repeated row avoiding only its own
// 12 + 7 tokens, and the provider override on every request.
func assertAuditAccounting(t *testing.T, label string, rep audit.AuditReport, fx auditFixture) {
	t.Helper()
	assert.Equal(t, fx.parsed, rep.S1.Requests, "%s: requests", label)
	assert.Equal(t, fx.parsed, rep.S5.Parsed, "%s: parsed", label)
	assert.Equal(t, fx.skipped, rep.S5.Skipped, "%s: skipped", label)
	assert.Equal(t, fx.parsed+fx.skipped, rep.S5.Denominator, "%s: denominator", label)
	assert.Equal(t, audit.ModeExact, rep.S3.Mode, "%s: mode", label)
	assert.InDelta(t, 100/float64(fx.parsed), rep.S3.HitRatePct, 1e-9, "%s: one hit over the parsed requests", label)
	assert.Equal(t, 19, rep.S3.TokensAvoided, "%s: tokens avoided", label)
	if assert.Len(t, rep.S1.TopProviders, 1, "%s: one overridden provider", label) {
		assert.Equal(t, "local-pricer", rep.S1.TopProviders[0].Name, "%s: --provider must override inference", label)
		assert.Equal(t, fx.parsed, rep.S1.TopProviders[0].Requests, "%s: override applies to every record", label)
	}
}

// assertAuditCacheOff checks the cache-off control: no hit, nothing avoided,
// and the ingestion account unchanged.
func assertAuditCacheOff(t *testing.T, label string, rep audit.AuditReport, skipped int) {
	t.Helper()
	assert.Equal(t, audit.ModeOff, rep.S3.Mode, "%s: mode", label)
	assert.Zero(t, rep.S3.HitRatePct, "%s: hit rate", label)
	assert.Zero(t, rep.S3.TokensAvoided, "%s: tokens avoided", label)
	assert.Equal(t, skipped, rep.S5.Skipped, "%s: skipped", label)
}

// assertLargestClusterFinding requires the one cluster finding and its text:
// among equal-spend clusters the two-request cluster is the largest.
func assertLargestClusterFinding(t *testing.T, rep audit.AuditReport) {
	t.Helper()
	var found []audit.Finding
	for _, f := range rep.S2 {
		if f.Name == "Top prompt clusters" {
			found = append(found, f)
		}
	}
	require.Len(t, found, 1, "the cluster finding must be reported exactly once")
	assert.Equal(t, "top 3 repeated prompts hold $0.00 of spend (largest $0.00 across 2 requests).", found[0].Detail)
}

func TestAuditSniff_SameBytesEveryTransport(t *testing.T) {
	for _, fx := range auditSniffFixtures {
		t.Run(fx.name, func(t *testing.T) {
			dir := t.TempDir()
			declared := filepath.Join(dir, "requests"+fx.ext)
			plain := filepath.Join(dir, "requests")
			require.NoError(t, os.WriteFile(declared, []byte(fx.input), 0o600))
			require.NoError(t, os.WriteFile(plain, []byte(fx.input), 0o600))

			var want map[string]any
			for _, tc := range []struct{ input, source string }{{declared, declared}, {plain, plain}, {"-", "-"}} {
				out := runAuditJSON(t, fx.input, tc.input)
				assert.NotContains(t, out, "alpha-canary", "%s: raw prompt text", tc.input)
				assert.NotContains(t, out, "beta-canary", "%s: raw prompt text", tc.input)

				// The typed Source names the input exactly as typed, checked
				// before Source is dropped for the comparison below.
				var rep audit.AuditReport
				require.NoError(t, json.Unmarshal([]byte(out), &rep))
				require.Equal(t, tc.source, rep.Source, "%s: Source", tc.input)
				assertAuditAccounting(t, tc.input, rep, fx)

				got := auditJSONSections(t, out)
				if want == nil {
					want = got
				}
				require.Equal(t, want, got, "%s: the same bytes must render the same report", tc.input)
			}

			var off audit.AuditReport
			require.NoError(t, json.Unmarshal([]byte(runAuditJSON(t, fx.input, "-", "--cache-mode", "off")), &off))
			assertAuditCacheOff(t, "stdin cache off", off, fx.skipped)
		})
	}
}

func TestAuditSniff_InvalidInputRendersNoReport(t *testing.T) {
	for name, tc := range auditInvalidInputs {
		stdout, _, err := runAuditStdio(t, tc.stdin, "audit", "-")
		require.Error(t, err, "%s: must fail, not render a report", name)
		assert.Contains(t, err.Error(), tc.want, name)
		assert.Empty(t, stdout, "%s: a rejected input must render nothing on stdout", name)
	}
}

func TestAudit_LargestClusterFindingIsPresentAndStable(t *testing.T) {
	// Map iteration order changes per run; the reported finding must not.
	var want map[string]any
	for run := 0; run < 12; run++ {
		out := runAuditJSON(t, auditTieRows, "-")
		var rep audit.AuditReport
		require.NoError(t, json.Unmarshal([]byte(out), &rep))
		assert.Equal(t, 4, rep.S1.Requests, "run %d: requests", run)
		assert.Equal(t, 4, rep.S1.UnpricedRequests, "run %d: every request unpriced", run)
		assertLargestClusterFinding(t, rep)
		assert.Equal(t, 6, rep.S3.TokensAvoided, "run %d: exact reuse avoids the repeated row's own 5 + 1", run)

		got := auditJSONSections(t, out)
		if want == nil {
			want = got
		}
		require.Equal(t, want, got, "run %d: equal-spend clusters must not follow map order", run)
	}

	var off audit.AuditReport
	require.NoError(t, json.Unmarshal([]byte(runAuditJSON(t, auditTieRows, "-", "--cache-mode", "off")), &off))
	assertAuditCacheOff(t, "cache off", off, 0)
	assertLargestClusterFinding(t, off)
}
