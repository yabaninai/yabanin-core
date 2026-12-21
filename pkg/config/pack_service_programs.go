package config

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/reireirei/yabanin/internal/packfile"
)

const (
	packProgramsEnv   = "YABANIN_PACK_SERVICE_PROGRAMS_FILE"
	packProgramsLabel = "pack service programs"
)

var programRegion = regexp.MustCompile(`^([A-Z]{2}|GLOBAL)$`)

// PackServiceProgram pins one program file for one organization: the file's
// absolute path, the region of its documented identity and its lowercase SHA-256.
type PackServiceProgram struct {
	OrgID  string `json:"org_id"`
	Path   string `json:"path"`
	Region string `json:"region"`
	SHA256 string `json:"sha256"`
}

// PackServicePrograms loads the startup pins in file order. An unset path pins
// nothing. The same file may be pinned for several organizations.
func (Gateway) PackServicePrograms() ([]PackServiceProgram, error) {
	raw, err := startupFile(packProgramsEnv, packProgramsLabel)
	if err != nil || raw == nil {
		return nil, err
	}
	return decodePackServicePrograms(raw)
}

func decodePackServicePrograms(raw []byte) ([]PackServiceProgram, error) {
	if len(raw) > maxServicesFile {
		return nil, errors.New(packProgramsLabel + ": file size limit")
	}
	var doc struct {
		Programs []jsontext.Value `json:"programs"`
	}
	if err := decodeStartupJSON(packProgramsLabel, raw, &doc); err != nil {
		return nil, err
	}
	if doc.Programs == nil || len(doc.Programs) > maxBindings {
		return nil, errors.New(packProgramsLabel + ": expected bounded programs array")
	}
	seen := make(map[[2]string]bool, len(doc.Programs))
	rows := make([]PackServiceProgram, 0, len(doc.Programs))
	for i, row := range doc.Programs {
		p, err := decodeProgram(i, row)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", packProgramsLabel, err)
		}
		key := [2]string{p.OrgID, p.Path}
		if seen[key] {
			return nil, fmt.Errorf("%s: program %d: duplicate program pin", packProgramsLabel, i)
		}
		seen[key] = true
		rows = append(rows, p)
	}
	return rows, nil
}

func decodeProgram(i int, row jsontext.Value) (PackServiceProgram, error) {
	place := fmt.Sprintf("program %d", i)
	var p PackServiceProgram
	if err := decodeStartupJSON(place, row, &p); err != nil {
		return PackServiceProgram{}, err
	}
	if err := p.validate(); err != nil {
		return PackServiceProgram{}, fmt.Errorf("%s: %w", place, err)
	}
	return p, nil
}

// validate reports whether the pin names one exact file for one organization.
func (p PackServiceProgram) validate() error {
	switch {
	case !canonicalOrg(p.OrgID):
		return errors.New("expected canonical org UUID")
	case !programFilePath(p.Path):
		return errors.New("expected absolute clean path to <pack_id>.json")
	case !programRegion.MatchString(p.Region):
		return errors.New("expected profile region")
	case !packfile.ValidDigest(p.SHA256):
		return errors.New("expected lowercase SHA-256 digest")
	}
	return nil
}

// programFilePath reports whether path names <pack_id>.json below an absolute,
// clean directory, which is the only shape the profile loader reads.
func programFilePath(path string) bool {
	dir, base := filepath.Split(path)
	id, isJSON := strings.CutSuffix(base, ".json")
	return isJSON && packfile.ValidDirectory(dir) && packfile.ValidID(id) && path == filepath.Clean(path)
}
