package handlers

import (
	"net/http"
	"strings"

	"github.com/reireirei/yabanin/internal/packcoverage"
	"github.com/reireirei/yabanin/pkg/guardhooks"
)

type coverageSelection struct {
	Version        string      `json:"version"`
	ManifestSHA256 manifestPin `json:"manifest_sha256"`
	Digest         manifestPin `json:"digest"`
	KeyID          string      `json:"key_id"`
}

type compareCoverageBody struct {
	PackID   string            `json:"pack_id"`
	Current  coverageSelection `json:"current"`
	Previous coverageSelection `json:"previous"`
}

func (s coverageSelection) complete() bool {
	return s.Version == strings.TrimSpace(s.Version) && s.ManifestSHA256 != "" && s.Digest != "" &&
		len(s.KeyID) > 0 && len(s.KeyID) <= guardhooks.MaxVerifierKeyIDLen &&
		strings.IndexFunc(s.KeyID, func(r rune) bool { return r < '!' || r > '~' }) == -1
}

func (b compareCoverageBody) valid(w http.ResponseWriter) bool {
	if !validGuardPackID(w, b.PackID) || !validGuardPackVersion(w, b.Current.Version) ||
		!validGuardPackVersion(w, b.Previous.Version) {
		return false
	}
	if b.PackID != strings.TrimSpace(b.PackID) || !b.Current.complete() || !b.Previous.complete() ||
		b.Current.Version == b.Previous.Version {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "select two distinct validated guard pack versions"})
		return false
	}
	return true
}

func (g *GuardPackHandlers) handleCompareCoverage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if g.unwired(w) {
		return
	}
	var body compareCoverageBody
	if !decodeGuardPackBody(w, r, &body) || !body.valid(w) {
		return
	}
	if g.packDir == "" {
		writeJSON(w, http.StatusServiceUnavailable, apiError{Error: "guard pack directory not configured"})
		return
	}
	current := g.readSignedCoverage(w, body.PackID, body.Current)
	if current == nil {
		return
	}
	previous := g.readSignedCoverage(w, body.PackID, body.Previous)
	if previous == nil {
		return
	}
	writeJSON(w, http.StatusOK, packcoverage.Compare(*current, *previous))
}

func (g *GuardPackHandlers) readSignedCoverage(w http.ResponseWriter, id string, selection coverageSelection) *packcoverage.Report {
	source, nested, err := guardhooks.ReadInstalledPack(g.packDir, id, selection.Version)
	if err != nil {
		writeGuardPackReadError(w, err, nested)
		return nil
	}
	const conflict = "guard pack failed verification or changed since validation"
	verified, detectors, err := guardhooks.LoadDetectorPackWithVerifier(source.Root, source.Manifest, g.verifier)
	if err != nil {
		writeJSON(w, http.StatusConflict, apiError{Error: conflict})
		return nil
	}
	if !matchInstalledPack(w, verified.Manifest, id, selection.Version, nested) {
		return nil
	}
	report := packcoverage.Signed(verified)
	if report == nil || report.Digest != string(selection.Digest) || report.KeyID != selection.KeyID ||
		guardManifestHash(source.Manifest) != string(selection.ManifestSHA256) {
		writeJSON(w, http.StatusConflict, apiError{Error: conflict})
		return nil
	}
	if _, err := guardhooks.NewExtendedEvaluator(detectors...); err != nil {
		writeJSON(w, http.StatusConflict, apiError{Error: conflict})
		return nil
	}
	return report
}
