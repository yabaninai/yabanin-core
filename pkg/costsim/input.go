// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

type ingestBatch struct {
	opts  IngestOptions
	stats IngestStats
	rows  []Record
}

// IngestReader reads a log once. The optional name supplies a format hint;
// unnamed streams need neither seeking nor a temporary copy of raw prompts.
func IngestReader(ctx context.Context, r io.Reader, name string, opts IngestOptions) ([]Record, IngestStats, error) {
	if opts.MaxRecords <= 0 {
		opts.MaxRecords = DefaultMaxRecords
	}
	b := ingestBatch{opts: opts, stats: IngestStats{Cap: opts.MaxRecords}}
	// The buffered reader keeps the leading bytes a nameless input is
	// recognized from, so the chosen reader then reads the same bytes again.
	br := bufio.NewReaderSize(r, sniffPrefixBytes)
	prefix, err := br.Peek(sniffPrefixBytes)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, IngestStats{}, fmt.Errorf("read input: %w", err)
	}
	s := bufio.NewScanner(br)
	s.Buffer(make([]byte, 64*1024), 4*1024*1024)
	if err := b.read(ctx, s, inputFormat(name, opts.Format), prefix, errors.Is(err, io.EOF)); err != nil {
		return nil, IngestStats{}, err
	}
	b.stats.Parsed = len(b.rows)
	return b.rows, b.stats, nil
}

func inputFormat(name, format string) string {
	if format != "" && format != "auto" {
		return format
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".csv":
		return "csv"
	case ".json", ".jsonl", ".ndjson":
		return "jsonl"
	default:
		return "auto"
	}
}

// read parses the stream as format. prefix is the input's leading bytes and
// atEOF reports that they are the whole input; only the sniffed formats use
// either.
func (b *ingestBatch) read(ctx context.Context, s *bufio.Scanner, format string, prefix []byte, atEOF bool) error {
	switch format {
	case "csv", "tokenrouter-csv", "yabanin-csv":
		return b.readCSV(ctx, s)
	case "openai-jsonl":
		return b.readJSONL(ctx, s, parseOpenAIJSONLLine)
	case "jsonl":
		return b.readJSONL(ctx, s, parseAuditJSON)
	case "auto":
		return b.readSniffed(ctx, s, parseAuditJSON, prefix, atEOF)
	case "tokenrouter", "yabanin":
		return b.readSniffed(ctx, s, parseTokenRouterLine, prefix, atEOF)
	default:
		return fmt.Errorf("unsupported format %q", format)
	}
}

// sniffedKind is the reader a nameless input is read with.
type sniffedKind int

const (
	sniffedNone sniffedKind = iota // blank input: no records, no error
	sniffedCSV
	sniffedJSONL
)

// sniffPrefixBytes bounds how much of a nameless input is examined before its
// format is decided.
const sniffPrefixBytes = 64 * 1024

// sniffLookahead is the number of leading nonblank lines examined for a JSON
// object when the first is neither a JSON object nor a CSV header.
const sniffLookahead = 64

func (b *ingestBatch) readSniffed(ctx context.Context, s *bufio.Scanner, parse func(string) (Record, error), prefix []byte, atEOF bool) error {
	switch sniffedFormat(prefix, atEOF) {
	case sniffedJSONL:
		return b.readJSONL(ctx, s, parse)
	case sniffedCSV:
		return b.readCSV(ctx, s)
	default:
		return nil
	}
}

// sniffedFormat decides how a nameless input is read from its leading bytes.
// A first CSV record that is a header naming a model column selects CSV, even
// with a quoted field spanning lines or a first field opening with '{'.
// Otherwise a JSON object on one of the first sniffLookahead nonblank lines
// selects JSONL; anything else is read as CSV and fails its header check.
func sniffedFormat(prefix []byte, atEOF bool) sniffedKind {
	if header, err := csv.NewReader(bytes.NewReader(prefix)).Read(); err == nil && hasModelColumn(header) {
		return sniffedCSV
	}
	lines := leadingNonBlankLines(prefix, sniffLookahead)
	for _, line := range lines {
		if line[0] == '{' {
			return sniffedJSONL
		}
	}
	if len(lines) == 0 && atEOF {
		return sniffedNone
	}
	return sniffedCSV
}

// leadingNonBlankLines returns up to max leading lines of prefix that hold
// more than whitespace, trimmed. The last may be cut by the end of the prefix.
func leadingNonBlankLines(prefix []byte, max int) [][]byte {
	var lines [][]byte
	for len(lines) < max && len(prefix) > 0 {
		line := prefix
		if i := bytes.IndexByte(prefix, '\n'); i >= 0 {
			line, prefix = prefix[:i], prefix[i+1:]
		} else {
			prefix = nil
		}
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

func parseAuditJSON(line string) (Record, error) {
	r, err := parseOpenAIJSONLLine(line)
	if err == nil && !hasAuditData(r) {
		return parseTokenRouterLine(line)
	}
	return r, err
}

func hasAuditData(r Record) bool {
	return r.Model != "" || r.Prompt != "" || r.PromptTokens != 0 || r.CompletionTokens != 0
}

func (b *ingestBatch) add(r Record, err error) {
	if err == nil && !hasAuditData(r) {
		err = errors.New("line carried no model, prompt, or token counts")
	}
	if err != nil {
		b.stats.ParseErrorCount++
		if len(b.stats.ParseErrorExamples) < maxReportedParseErrors {
			b.stats.ParseErrorExamples = append(b.stats.ParseErrorExamples, err.Error())
		}
		return
	}
	r = b.opts.prepare(r)
	if !r.TokensEstimated && (r.PromptTokens > 0 || r.CompletionTokens > 0) {
		b.stats.RealTokenCount++
	}
	if !r.Timestamp.IsZero() {
		b.stats.TimestampedCount++
	}
	b.rows = append(b.rows, r)
	b.stats.WasTruncated = len(b.rows) == b.opts.MaxRecords
}

func (o IngestOptions) prepare(r Record) Record {
	if o.Provider != "" {
		r.Provider = o.Provider
	} else if r.Provider == "" {
		r.Provider = InferProvider(r.Model)
	}
	if o.NoPrompts {
		r.PromptHash = promptHashFor(r)
		// An unavailable key is a miss, not a common identity for unknown prompts.
		r.exactCacheKey, _ = exactKey(r)
		r.Prompt = ""
	}
	return r
}
