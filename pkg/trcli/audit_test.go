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

// sniffedRows are five requests with declared token counts: a prompt sent
// once, a distinct prompt, the first prompt repeated, and two without
// prompts. Exact reuse can only hit the third row, avoiding its own 12 + 7.
const sniffedRows = `{"model":"gpt-4o","messages":[{"content":"alpha-canary"}],"usage":{"prompt_tokens":10,"completion_tokens":3}}` + "\n" +
	`{"model":"gpt-4o","messages":[{"content":"beta-canary"}],"usage":{"prompt_tokens":11,"completion_tokens":5}}` + "\n" +
	`{"model":"gpt-4o","messages":[{"content":"alpha-canary"}],"usage":{"prompt_tokens":12,"completion_tokens":7}}` + "\n" +
	`{"model":"gpt-4o","usage":{"prompt_tokens":13,"completion_tokens":2}}` + "\n" +
	`{"model":"gpt-4o","usage":{"prompt_tokens":14,"completion_tokens":9}}` + "\n"

// sniffedCSV carries the same five requests as CSV.
const sniffedCSV = "model,prompt,tokens_in,tokens_out\n" +
	"gpt-4o,alpha-canary,10,3\n" +
	"gpt-4o,beta-canary,11,5\n" +
	"gpt-4o,alpha-canary,12,7\n" +
	"gpt-4o,,13,2\n" +
	"gpt-4o,,14,9\n"

// sniffedLog puts a malformed line first: the input a nameless source used
// to commit to CSV before any line could be counted as skipped.
const sniffedLog = "this line is not a request\n" + sniffedRows

// runAuditJSON runs the in-process audit command over input (a path or "-")
// with the given stdin and returns its JSON report.
func runAuditJSON(t *testing.T, stdin, input string, extra ...string) string {
	t.Helper()
	args := append([]string{"audit", input, "-f", "json", "--provider", "local-pricer", "--no-prompts"}, extra...)
	out, err := runTrIn(t, stdin, args...)
	require.NoError(t, err, "audit %s: %s", input, out)
	return out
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

func TestAuditSniff_MalformedFirstLineSameBytesEveryTransport(t *testing.T) {
	named := filepath.Join(t.TempDir(), "requests.jsonl")
	plain := filepath.Join(t.TempDir(), "requests")
	require.NoError(t, os.WriteFile(named, []byte(sniffedLog), 0o600))
	require.NoError(t, os.WriteFile(plain, []byte(sniffedLog), 0o600))

	var want map[string]any
	for _, input := range []string{named, plain, "-"} {
		out := runAuditJSON(t, sniffedLog, input)
		assert.NotContains(t, out, "alpha-canary")
		assert.NotContains(t, out, "beta-canary")
		got := auditJSONSections(t, out)
		if want == nil {
			want = got
		}
		require.Equal(t, want, got, "%s: the same bytes must render the same report", input)

		// Independently counted: five requests parse, the leading line is the
		// one skipped, and only the repeated row's own tokens are avoided.
		var rep audit.AuditReport
		require.NoError(t, json.Unmarshal([]byte(out), &rep))
		require.Equal(t, 5, rep.S1.Requests, "%s: requests", input)
		require.Equal(t, 5, rep.S5.Parsed, "%s: parsed", input)
		require.Equal(t, 1, rep.S5.Skipped, "%s: skipped", input)
		require.Equal(t, 6, rep.S5.Denominator, "%s: denominator", input)
		require.InDelta(t, 20.0, rep.S3.HitRatePct, 1e-9, "%s: one hit over five requests", input)
		require.Equal(t, 19, rep.S3.TokensAvoided, "%s: tokens avoided", input)
		require.Len(t, rep.S1.TopProviders, 1, "%s: one overridden provider", input)
		require.Equal(t, "local-pricer", rep.S1.TopProviders[0].Name, "%s: --provider must override inference", input)
		require.Equal(t, 5, rep.S1.TopProviders[0].Requests, "%s: override applies to every record", input)
	}

	// The cache-off control removes the hit and leaves the ingestion account.
	var off audit.AuditReport
	require.NoError(t, json.Unmarshal([]byte(runAuditJSON(t, sniffedLog, "-", "--cache-mode", "off")), &off))
	require.Zero(t, off.S3.HitRatePct)
	require.Zero(t, off.S3.TokensAvoided)
	require.Equal(t, 1, off.S5.Skipped)
}

func TestAuditSniff_CleanCSVOnStdin(t *testing.T) {
	var rep audit.AuditReport
	require.NoError(t, json.Unmarshal([]byte(runAuditJSON(t, sniffedCSV, "-")), &rep))
	assert.Equal(t, 5, rep.S5.Parsed, "parsed")
	assert.Equal(t, 0, rep.S5.Skipped, "skipped")
	assert.Equal(t, 5, rep.S5.Denominator, "denominator")
	assert.Equal(t, 19, rep.S3.TokensAvoided, "the repeated CSV row still hits once")
}

func TestAuditSniff_InvalidStdinStillFails(t *testing.T) {
	cases := map[string]struct{ stdin, want string }{
		"plain text only":    {"not a request log\n", "no recognized model column"},
		"json without audit": {`{"foo":1}` + "\n", "no records ingested from - (parsed=0, parse-errors=1)"},
	}
	for name, tc := range cases {
		_, err := runTrIn(t, tc.stdin, "audit", "-")
		require.Error(t, err, "%s: must fail, not render a report", name)
		assert.Contains(t, err.Error(), tc.want, name)
	}
}
