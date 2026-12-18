package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/reireirei/yabanin/internal/packfile"
)

const (
	residencyPackDirEnv  = "YABANIN_RESIDENCY_PACK_DIR"
	residencyPackPinsEnv = "YABANIN_RESIDENCY_PACK_PINS"

	maxResidencyPackPins = 32
	maxResidencyPinsLen  = maxResidencyPackPins*(packfile.MaxIDBytes+1+packfile.DigestLen+1) - 1
)

// ResidencyPacks reads the external pack directory and SHA-256 pins from the
// environment on each call. Both must be configured together or left empty.
func (Gateway) ResidencyPacks() (string, map[string]string, error) {
	dir := os.Getenv(residencyPackDirEnv)
	rawPins := os.Getenv(residencyPackPinsEnv)
	if dir == "" && rawPins == "" {
		return "", nil, nil
	}
	if !filepath.IsAbs(dir) || strings.TrimSpace(dir) != dir || strings.ContainsFunc(dir, unicode.IsControl) {
		return "", nil, errors.New(residencyPackDirEnv + " must be an absolute path without surrounding whitespace or control characters")
	}
	pins, err := parseResidencyPackPins(rawPins)
	if err != nil {
		return "", nil, err
	}
	return dir, pins, nil
}

func parseResidencyPackPins(raw string) (map[string]string, error) {
	if raw == "" || len(raw) > maxResidencyPinsLen || strings.Count(raw, ",") >= maxResidencyPackPins {
		return nil, errors.New(residencyPackPinsEnv + " must contain 1 to 32 bounded pins")
	}
	entries := strings.Split(raw, ",")
	pins := make(map[string]string, len(entries))
	for _, entry := range entries {
		id, digest, ok := strings.Cut(entry, "=")
		if !ok || !packfile.ValidID(id) || !packfile.ValidDigest(digest) {
			return nil, errors.New(residencyPackPinsEnv + " must contain pack IDs paired with lowercase SHA-256 digests")
		}
		if _, exists := pins[id]; exists {
			return nil, errors.New(residencyPackPinsEnv + " must not contain duplicate pack IDs")
		}
		pins[id] = digest
	}
	return pins, nil
}
