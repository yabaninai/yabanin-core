package installed

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

// Binding identifies an instruction operand shared with an adapter's helpers.
type Binding struct {
	Op      string `json:"op"`
	State   string `json:"state"`
	Field   string `json:"field"`
	Matcher string `json:"matcher"`
}

// VerifyBindings checks active instructions against the helper contract of the adapter.
func (r *Revision) VerifyBindings(dir string, evaluate, transform []Binding) error {
	data, err := r.bindingBytes(dir)
	if err != nil {
		return err
	}
	var doc struct {
		Program struct {
			Evaluate struct {
				Checks []Binding `json:"checks"`
			} `json:"evaluate"`
			Transform struct {
				Steps []Binding `json:"steps"`
			} `json:"transform"`
		} `json:"program"`
	}
	if err := jsonv2.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("%w: %s helper bindings", profile.ErrInvalid, r.asset.ID)
	}
	if err := verifyInstructions(doc.Program.Evaluate.Checks, evaluate); err != nil {
		return fmt.Errorf("vertical pack %s evaluate: %w", r.asset.ID, err)
	}
	if err := verifyInstructions(doc.Program.Transform.Steps, transform); err != nil {
		return fmt.Errorf("vertical pack %s transform: %w", r.asset.ID, err)
	}
	return nil
}

func (r *Revision) bindingBytes(dir string) ([]byte, error) {
	if dir == "" {
		dir = shippedDirectory()
	}
	// Recheck the pin because compiled actions do not expose their operands.
	root, err := packfile.OpenDirectory(dir)
	if err != nil {
		return nil, profile.ErrUnavailable
	}
	data, err := packfile.ReadPinned(root, r.asset.ID+".json", r.Digest())
	closeErr := root.Close()
	if errors.Is(err, packfile.ErrDigestMismatch) {
		return nil, profile.ErrDigestMismatch
	}
	if err != nil || closeErr != nil {
		return nil, profile.ErrUnavailable
	}
	return data, nil
}

func verifyInstructions(steps, required []Binding) error {
	for _, want := range required {
		found := false
		for i, step := range steps {
			if step.Op != want.Op {
				continue
			}
			if step != want || (step.Op == "require_member" && i != 0) {
				return fmt.Errorf("%w: helper binding for %s", profile.ErrInvalid, want.Op)
			}
			found = true
		}
		if !found {
			return fmt.Errorf("%w: missing helper binding for %s", profile.ErrInvalid, want.Op)
		}
	}
	return nil
}
