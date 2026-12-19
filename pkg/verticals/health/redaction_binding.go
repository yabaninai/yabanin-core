package health

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"

	"github.com/reireirei/yabanin/internal/packfile"
	"github.com/reireirei/yabanin/pkg/verticals/profile"
)

type redactionBinding struct {
	Effect string `json:"effect"`
	Steps  []struct {
		Op      string `json:"op"`
		Matcher string `json:"matcher"`
	} `json:"steps"`
}

func verifyRedactionBinding(dir, digest string) error {
	data, err := readBindingBytes(dir, digest)
	if err != nil {
		return fmt.Errorf("vertical pack %s: %w", ID, err)
	}
	var doc struct {
		Program struct {
			Transform redactionBinding `json:"transform"`
		} `json:"program"`
	}
	if err := jsonv2.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("%w: %s cannot read redaction binding", profile.ErrInvalid, ID)
	}
	return doc.Program.Transform.validate()
}

func readBindingBytes(dir, digest string) ([]byte, error) {
	// The host does not expose compiled step bindings; recheck the same pin before inspecting them.
	root, err := packfile.OpenDirectory(dir)
	if err != nil {
		return nil, profile.ErrUnavailable
	}
	data, err := packfile.ReadPinned(root, ID+".json", digest)
	closeErr := root.Close()
	if errors.Is(err, packfile.ErrDigestMismatch) {
		return nil, profile.ErrDigestMismatch
	}
	if err != nil || closeErr != nil {
		return nil, profile.ErrUnavailable
	}
	return data, nil
}

func (b redactionBinding) validate() error {
	redactions := 0
	matcher := ""
	for _, step := range b.Steps {
		if step.Op == "redact" {
			redactions++
			matcher = step.Matcher
		}
	}
	if redactions != 1 || matcher != matcherName {
		return fmt.Errorf("%w: %s requires exactly one redact step using matcher %q", profile.ErrInvalid, ID, matcherName)
	}
	if b.Effect != "mandatory" {
		return fmt.Errorf("%w: %s transform.effect must be mandatory", profile.ErrInvalid, ID)
	}
	return nil
}
