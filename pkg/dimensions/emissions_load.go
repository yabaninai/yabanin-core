package dimensions

// The emission-factor pack is an Apache asset shipped beside the vertical and
// residency packs in both gateway images and every standalone distribution,
// and is read the same way: the exact bytes are checked against a SHA-256
// pin before anything in them is admitted.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/reireirei/yabanin/internal/packfile"
)

const (
	// ShippedEmissionPackID is the pack Core ships under packs/emissions.
	// Its factors are synthetic: a placeholder for tests and demos, not a
	// source of real emission factors.
	ShippedEmissionPackID = "emission_factors_synthetic"
	// ShippedEmissionPackDigest is the SHA-256 of the shipped pack's exact bytes.
	ShippedEmissionPackDigest = "098f9675668cb40fff179dad5670a234af453c1725170ef57af9ce866ca7fb99"
	// emissionAssetsEnv relocates the shipped directory; the shipped pin
	// still applies.
	emissionAssetsEnv = "YABANIN_EMISSION_ASSETS"
)

var (
	// ErrEmissionPackScope reports an operator replacement that would let
	// unpinned bytes, or another pack, answer for the shipped one.
	ErrEmissionPackScope = errors.New("dimensions: emission pack replacement widens the selection scope")
	// ErrEmissionPackDigest reports bytes that do not match their pin, or a pin that is not a SHA-256.
	ErrEmissionPackDigest = errors.New("dimensions: emission pack digest mismatch")
	// ErrEmissionPackUnavailable reports a pack directory or file that cannot be read.
	ErrEmissionPackUnavailable = errors.New("dimensions: emission pack unavailable")
)

// LoadShippedEmissionPack returns the shipped emission-factor pack, or an
// operator's replacement from dir pinned by digest. Pass neither to read
// the shipped file against the shipped pin: from the absolute
// YABANIN_EMISSION_ASSETS directory when set, else packs/emissions beside
// the executable.
//
// A replacement never widens the selection scope: dir and digest must be
// supplied together, so unpinned bytes are never read, and the file must
// declare the shipped pack id, so one pack cannot answer for another. Its
// values may differ; a result cites the factor and version it applied.
func LoadShippedEmissionPack(dir, digest string) (EmissionPack, error) {
	if (dir == "") != (digest == "") {
		return EmissionPack{}, fmt.Errorf("%w: directory and digest must be supplied together", ErrEmissionPackScope)
	}
	if dir == "" {
		dir = shippedEmissionDirectory(os.LookupEnv, os.Executable)
		digest = ShippedEmissionPackDigest
	}
	p, err := readEmissionPack(dir, digest)
	if err != nil {
		return EmissionPack{}, err
	}
	if p.Pin().PackID != ShippedEmissionPackID {
		return EmissionPack{}, fmt.Errorf("%w: %q does not answer for the shipped pack %q", ErrEmissionPackScope, p.Pin().PackID, ShippedEmissionPackID)
	}
	return p, nil
}

// readEmissionPack reads dir/<shipped id>.json, verifies the bytes against
// digest and admits them.
func readEmissionPack(dir, digest string) (EmissionPack, error) {
	if !packfile.ValidDigest(digest) {
		return EmissionPack{}, fmt.Errorf("%w: %q is not a SHA-256 pin", ErrEmissionPackDigest, digest)
	}
	root, err := packfile.OpenDirectory(dir)
	if err != nil {
		return EmissionPack{}, ErrEmissionPackUnavailable
	}
	raw, readErr := packfile.ReadPinned(root, ShippedEmissionPackID+".json", digest)
	closeErr := root.Close()
	if errors.Is(readErr, packfile.ErrDigestMismatch) {
		return EmissionPack{}, ErrEmissionPackDigest
	}
	if readErr != nil || closeErr != nil {
		return EmissionPack{}, ErrEmissionPackUnavailable
	}
	return ParseEmissionPack(raw)
}

// shippedEmissionDirectory is where the shipped pack is read from: the
// configured directory when set, else packs/emissions beside the executable.
func shippedEmissionDirectory(lookup func(string) (string, bool), executable func() (string, error)) string {
	if dir, ok := lookup(emissionAssetsEnv); ok {
		return dir
	}
	path, err := executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(path), "packs", "emissions")
}
