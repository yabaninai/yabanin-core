// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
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
	if err := b.read(ctx, r, inputFormat(name, opts.Format)); err != nil {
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

func inputScanner(r io.Reader) *bufio.Scanner {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64*1024), 4*1024*1024)
	return s
}

func (b *ingestBatch) read(ctx context.Context, r io.Reader, format string) error {
	switch format {
	case "csv", "tokenrouter-csv", "yabanin-csv":
		return b.readCSV(ctx, inputScanner(r))
	case "openai-jsonl":
		return b.readJSONL(ctx, inputScanner(r), parseOpenAIJSONLLine)
	case "jsonl":
		return b.readJSONL(ctx, inputScanner(r), parseAuditJSON)
	case "auto":
		return b.readSniffed(ctx, r, parseAuditJSON)
	case "tokenrouter", "yabanin":
		return b.readSniffed(ctx, r, parseTokenRouterLine)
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

// Without a model header, look for a leading brace on at most this many nonblank lines.
const sniffLookahead = 64

func (b *ingestBatch) readSniffed(ctx context.Context, r io.Reader, parse func(string) (Record, error)) error {
	var prefix bytes.Buffer
	probe := io.TeeReader(io.LimitReader(r, sniffPrefixBytes), &prefix)
	kind, err := sniffedFormat(ctx, probe, &prefix)
	if err != nil {
		return fmt.Errorf("read input: %w", err)
	}
	s := inputScanner(io.MultiReader(&prefix, r))
	switch kind {
	case sniffedJSONL:
		return b.readJSONL(ctx, s, parse)
	case sniffedCSV:
		return b.readCSV(ctx, s)
	default:
		return nil
	}
}

func sniffedFormat(ctx context.Context, probe io.Reader, prefix *bytes.Buffer) (sniffedKind, error) {
	s := inputScanner(probe)
	first, err := nextNonBlank(ctx, s)
	if errors.Is(err, io.EOF) && prefix.Len() == sniffPrefixBytes {
		return sniffedCSV, nil
	}
	if errors.Is(err, io.EOF) {
		return sniffedNone, nil
	}
	if err != nil {
		return sniffedNone, err
	}
	header := csvReader(s, first)
	fields, err := header.Read()
	if s.Err() != nil {
		return sniffedNone, s.Err()
	}
	if err == nil && hasModelColumn(fields) {
		if header.InputOffset() > int64(len(first)+1) {
			return sniffedCSV, nil // a complete multiline header, not a stray JSONL line
		}
		return sniffAfterHeader(ctx, s, prefix)
	}
	// A failed quoted header may have consumed several lines; include them
	// and any scanner read-ahead before continuing the bounded probe.
	return sniffJSONLines(ctx, inputScanner(io.MultiReader(bytes.NewReader(prefix.Bytes()), probe)))
}

func sniffAfterHeader(ctx context.Context, s *bufio.Scanner, prefix *bytes.Buffer) (sniffedKind, error) {
	line, err := nextNonBlank(ctx, s)
	if errors.Is(err, io.EOF) {
		return sniffedCSV, nil
	}
	text := strings.TrimSpace(line)
	// An empty object is also a valid unquoted CSV field. A JSON member's
	// quoted key, in contrast, cannot occur in a brace-leading CSV field.
	if isJSONLObject(text) {
		return sniffedJSONL, nil
	}
	if strings.HasPrefix(text, "{") {
		for range sniffLookahead {
			line, err = nextNonBlank(ctx, s)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return sniffedNone, err
			}
			if isJSONLObject(strings.TrimSpace(line)) {
				return sniffedJSONL, nil
			}
		}
	}
	return sniffedCSV, nil
}

func isJSONLObject(line string) bool {
	if !strings.HasPrefix(line, "{") || !strings.Contains(line, `"`) || !json.Valid([]byte(line)) {
		return false
	}
	var object map[string]json.RawMessage
	return json.Unmarshal([]byte(line), &object) == nil && len(object) > 0
}

func sniffJSONLines(ctx context.Context, s *bufio.Scanner) (sniffedKind, error) {
	for range sniffLookahead {
		line, err := nextNonBlank(ctx, s)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return sniffedNone, err
		}
		if strings.HasPrefix(strings.TrimSpace(line), "{") {
			return sniffedJSONL, nil
		}
	}
	return sniffedCSV, nil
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
