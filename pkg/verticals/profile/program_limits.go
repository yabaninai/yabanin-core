package profile

import (
	"errors"
	"unicode/utf8"

	"github.com/reireirei/yabanin/pkg/verticals"
)

// ErrLimit reports that a program operation exceeded a resource limit.
var ErrLimit = errors.New("vertical profile: program resource limit exceeded")

// ErrConcurrent reports that program state changed during a transform, preventing commit.
var ErrConcurrent = errors.New("vertical profile: program inputs changed before commit")

const maxText = 1 << 20

const maxRecords = 1024

func recordFits[V any](records map[string]V, key, value string) bool {
	_, exists := records[key]
	return len(key) <= 512 && len(value) <= 512 && (exists || len(records) < maxRecords)
}

type workBudget struct{ matches, bytes int }

func (p *Program) transformBudget(in verticals.Request) (workBudget, error) {
	if !p.pipeline.readsText {
		return workBudget{}, nil
	}
	return newWork(in)
}

func newWork(in verticals.Request) (workBudget, error) {
	remaining := maxText
	for _, s := range []string{in.Prompt, in.SystemPrompt, in.ModelRequested, in.OrgID} {
		if len(s) > remaining {
			return workBudget{}, ErrLimit
		}
		remaining -= len(s)
	}
	return workBudget{4096, 16 << 20}, nil
}

func (w *workBudget) charge(n int) error {
	if n > w.bytes {
		return ErrLimit
	}
	w.bytes -= n
	return nil
}

func (r expression) next(text string, pos int) []int {
	if pos == 0 {
		return r.re.FindStringIndex(text)
	}
	_, width := utf8.DecodeLastRuneInString(text[:pos])
	base := pos - width
	span := r.restart.FindStringIndex(text[base:])
	if span == nil {
		return nil
	}
	_, width = utf8.DecodeRuneInString(text[base+span[0]:])
	return []int{base + span[0] + width, base + span[1]}
}

func (w *workBudget) spans(r expression, text string) ([][]int, error) {
	if err := w.charge(len(text)); err != nil {
		return nil, err
	}
	var spans [][]int
	last := -1
	for pos := 0; pos <= len(text); {
		s := r.next(text, pos)
		if s == nil {
			break
		}
		if err := w.charge(len(text) - s[0]); err != nil {
			return nil, err
		}
		if s[0] != s[1] || s[0] != last {
			if w.matches == 0 {
				return nil, ErrLimit
			}
			w.matches--
			spans = append(spans, s)
		}
		last, pos = s[1], s[1]
		if s[0] == s[1] {
			_, width := utf8.DecodeRuneInString(text[pos:])
			pos += max(1, width)
		}
	}
	return spans, nil
}
