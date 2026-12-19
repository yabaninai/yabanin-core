package profile

import (
	"errors"
	"regexp"

	"github.com/reireirei/yabanin/pkg/verticals"
)

var ErrLimit = errors.New("vertical profile: program resource limit exceeded")
var ErrConcurrent = errors.New("vertical profile: program inputs changed before commit")

const maxText = 1 << 20

const maxRecords = 1024

func recordFits[V any](records map[string]V, key, value string) bool {
	_, exists := records[key]
	return len(key) <= 512 && len(value) <= 512 && (exists || len(records) < maxRecords)
}

type workBudget struct{ matches, bytes int }

func newWork(in verticals.Request) (*workBudget, error) {
	remaining := maxText
	for _, s := range []string{in.Prompt, in.SystemPrompt, in.ModelRequested, in.OrgID} {
		if len(s) > remaining {
			return nil, ErrLimit
		}
		remaining -= len(s)
	}
	return &workBudget{4096, 16 << 20}, nil
}

func (w *workBudget) charge(n int) error {
	if n > w.bytes {
		return ErrLimit
	}
	w.bytes -= n
	return nil
}

func (w *workBudget) spans(re *regexp.Regexp, text string) ([][]int, error) {
	if err := w.charge(len(text)); err != nil {
		return nil, err
	}
	spans := re.FindAllStringIndex(text, w.matches+1)
	if len(spans) > w.matches {
		return nil, ErrLimit
	}
	w.matches -= len(spans)
	return spans, nil
}
