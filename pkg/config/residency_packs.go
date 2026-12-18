package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

const (
	residencyPackDirEnv  = "YABANIN_RESIDENCY_PACK_DIR"
	residencyPackPinsEnv = "YABANIN_RESIDENCY_PACK_PINS"

	maxResidencyPackPins = 32
	maxResidencyPackID   = 123
	residencyDigestLen   = 64
	maxResidencyPinsLen  = maxResidencyPackPins*(maxResidencyPackID+1+residencyDigestLen+1) - 1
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
		if !ok || !validResidencyPackID(id) || !validResidencyDigest(digest) {
			return nil, errors.New(residencyPackPinsEnv + " must contain pack IDs paired with lowercase SHA-256 digests")
		}
		if _, exists := pins[id]; exists {
			return nil, errors.New(residencyPackPinsEnv + " must not contain duplicate pack IDs")
		}
		pins[id] = digest
	}
	return pins, nil
}

func validResidencyPackID(id string) bool {
	if len(id) == 0 || len(id) > maxResidencyPackID || !residencyASCIIAlnum(id[0]) ||
		strings.Contains(id, "..") || strings.HasSuffix(id, ".") {
		return false
	}
	for i := 1; i < len(id); i++ {
		if !residencyASCIIAlnum(id[i]) && strings.IndexByte("._-", id[i]) < 0 {
			return false
		}
	}
	return true
}

func validResidencyDigest(digest string) bool {
	if len(digest) != residencyDigestLen {
		return false
	}
	for i := 0; i < len(digest); i++ {
		b := digest[i]
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}

func residencyASCIIAlnum(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}
