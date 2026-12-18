package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/reireirei/yabanin/internal/packcoverage"
	"github.com/reireirei/yabanin/pkg/guardhooks"
)

// guardPackSimulateBodyLimit caps the simulate JSON body: two short identity
// strings plus the sample text the operator wants scanned. 128 KiB bounds the
// regex work per request (the 4 KiB mutation cap would make the sample
// useless) while staying far below the per-detector file limits.
const guardPackSimulateBodyLimit = 128 * 1024

// maxSimulateFindings caps the findings ARRAY in the simulate response. The
// evaluator itself retains up to MaxFindingsPerDetection findings per
// detector; echoing all of them to a browser is wasted payload, so the
// response carries the total and a truncated flag instead.
const maxSimulateFindings = 100

type guardPackListRow struct {
	// Dir is the relative installation path, also present for broken entries.
	Dir string `json:"dir"`
	// PackID/PackVersion come from the decoded manifest; empty on an error row.
	PackID      string `json:"pack_id,omitempty"`
	PackVersion string `json:"pack_version,omitempty"`
	// Files is the manifest's declared file count (the supported pack shape
	// is exactly one detector.json).
	Files int `json:"files,omitempty"`
	// SignatureDeclared reports a manifest signature envelope. A declared
	// signature fails closed without a configured verifier (pack.go), so the
	// UI must distinguish "unsigned local pack (free cycle)" from "declared
	// signature" instead of hiding the field.
	SignatureDeclared bool `json:"signature_declared,omitempty"`
	// Coverage is the manifest's declared scenario
	// coverage (one row per detector rule: rule_id, ev_ids, evidence_test).
	// ABSENT — never null — when the pack declares none: absence means
	// "coverage unknown", not "full coverage". It rides the same root-only
	// permission as the whole endpoint (no separate grant), and a pack
	// whose coverage block fails decode validation is listed as an error
	// row instead of a partial claim.
	Coverage []guardhooks.CoverageEntry `json:"coverage,omitempty"`
	// Error is the reason the directory is not loadable (empty = healthy).
	Error string `json:"error,omitempty"`
}

type guardPackListResponse struct {
	Packs []guardPackListRow `json:"packs"`
	// ActiveVersion/PreviousVersion are the durable requested versions
	// ("" = the built-in chain; the gateway watches this row).
	ActiveVersion   string `json:"active_version"`
	PreviousVersion string `json:"previous_version"`
}

// handleList serves GET /api/guard-packs: the pack inventory plus the durable
// state the activation marks hang off. A policy read failure is a 500 — the
// inventory without the durable state would invite activating against a
// stale view.
func (g *GuardPackHandlers) handleList(w http.ResponseWriter, r *http.Request) {
	if g.unwired(w) {
		return
	}
	if g.packDir == "" {
		writeJSON(w, http.StatusServiceUnavailable, apiError{Error: "guard pack directory not configured"})
		return
	}
	if g.policy == nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "guard policy store failed"})
		return
	}
	state, err := g.policy.ActiveGuardPackState(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "guard policy store failed"})
		return
	}
	packs := make([]guardPackListRow, 0)
	err = guardhooks.InspectInstalledPacks(g.packDir, g.verifier, func(dir string, manifest guardhooks.PackManifest, err error) {
		packs = append(packs, inventoryPackDir(dir, manifest, err))
	})
	if err != nil {
		message := "guard pack directory is not readable"
		if errors.Is(err, guardhooks.ErrPackInventoryLimit) {
			message = guardhooks.ErrPackInventoryLimit.Error()
		}
		writeJSON(w, http.StatusInternalServerError, apiError{Error: message})
		return
	}
	sort.Slice(packs, func(i, j int) bool { return packs[i].Dir < packs[j].Dir })
	writeJSON(w, http.StatusOK, guardPackListResponse{
		Packs:           packs,
		ActiveVersion:   state.ActiveVersion,
		PreviousVersion: state.PreviousVersion,
	})
}

func inventoryPackDir(dir string, manifest guardhooks.PackManifest, err error) guardPackListRow {
	if err != nil {
		return guardPackListRow{Dir: dir, Error: err.Error()}
	}
	if !selectablePackIdentity(manifest.PackID, manifest.PackVersion) {
		return guardPackListRow{Dir: dir, Error: "pack identity cannot be activated through the admin API"}
	}
	return guardPackListRow{
		Dir:               dir,
		PackID:            manifest.PackID,
		PackVersion:       manifest.PackVersion,
		Files:             len(manifest.Files),
		SignatureDeclared: manifest.Signature != nil,
		Coverage:          manifest.Coverage,
	}
}

func selectablePackIdentity(id, version string) bool {
	return len(id) <= 256 && len(version) <= maxGuardPackVersionLen &&
		id == strings.TrimSpace(id) && version == strings.TrimSpace(version) &&
		guardhooks.ValidDurablePackID(id) && guardhooks.ValidDurablePackVersion(version)
}

// guardPackRuntimeStatus is the loadability half of the status endpoint.
type guardPackRuntimeStatus struct {
	// ActivePackLoadable: every pack the durable active version names passes
	// the same load (manifest decode + SHA-256 verification + detector
	// compile) the runtime materialization performs. The built-in chain
	// ("core"/empty) is always loadable.
	ActivePackLoadable bool `json:"active_pack_loadable"`
	// LoadError carries the first failure reason (empty when loadable).
	LoadError string `json:"load_error,omitempty"`
	// Check names what was verified, so the UI can quote it honestly.
	Check string `json:"check"`
}

type guardPackStatusResponse struct {
	Revision               int64  `json:"revision"`
	ActiveManifestSHA256   string `json:"active_manifest_sha256,omitempty"`
	PreviousManifestSHA256 string `json:"previous_manifest_sha256,omitempty"`
	// Durable requested state (the coordination point every replica watches).
	ActiveVersion   string `json:"active_version"`
	PreviousVersion string `json:"previous_version"`
	UpdatedBy       string `json:"updated_by,omitempty"`
	UpdatedAt       string `json:"updated_at,omitempty"`
	// StagedVersion is this admin process's verified-but-not-activated
	// candidate ("" when nothing is staged). It is process-local state —
	// other replicas keep their own.
	StagedVersion string `json:"staged_version"`
	// Runtime is the honest runtime read (see the file comment: no applied
	// version and no failure counter are fabricated here).
	Runtime guardPackRuntimeStatus `json:"runtime"`
}

// handleStatus serves GET /api/guard-packs/status.
func (g *GuardPackHandlers) handleStatus(w http.ResponseWriter, r *http.Request) {
	if g.unwired(w) {
		return
	}
	if g.packDir == "" {
		writeJSON(w, http.StatusServiceUnavailable, apiError{Error: "guard pack directory not configured"})
		return
	}
	if g.policy == nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "guard policy store failed"})
		return
	}
	state, err := g.policy.ActiveGuardPackState(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "guard policy store failed"})
		return
	}
	loadable, loadErr := checkDurablePackLoadable(g.packDir, state.Selection(), g.verifier)
	resp := guardPackStatusResponse{
		Revision:               state.Revision,
		ActiveManifestSHA256:   state.ActiveManifestSHA256,
		PreviousManifestSHA256: state.PreviousManifestSHA256,
		ActiveVersion:          state.ActiveVersion,
		PreviousVersion:        state.PreviousVersion,
		StagedVersion:          g.lifecycle.Load().StagedVersion(),
		Runtime: guardPackRuntimeStatus{
			ActivePackLoadable: loadable,
			LoadError:          loadErr,
			Check:              "Local files are checked against the requested version and any saved manifest hash. Monitor replica failures with gateway_guard_pack_watch_failures_total.",
		},
	}
	if !state.UpdatedAt.IsZero() {
		resp.UpdatedAt = state.UpdatedAt.UTC().Format(time.RFC3339)
		resp.UpdatedBy = state.UpdatedBy
	}
	writeJSON(w, http.StatusOK, resp)
}

// Check the whole group without staging it on this process.
func checkDurablePackLoadable(packDir string, selected guardhooks.PackRevision, verifier guardhooks.SignatureVerifier) (bool, string) {
	identity := selected.Version
	if identity == "" || identity == guardhooks.BuiltinChainVersion {
		return true, ""
	}
	sources, err := guardhooks.DurablePackSources(packDir, identity, verifier)
	if err != nil {
		return false, err.Error()
	}
	hook, err := guardhooks.LoadPackHookWithVerifier(guardhooks.ModeLog, verifier, sources)
	if err != nil {
		return false, fmt.Sprintf("load durable pack %s: %v", identity, err)
	}
	if selected.ManifestSHA256 != "" && hook.ManifestSHA256() != selected.ManifestSHA256 {
		return false, fmt.Sprintf("manifest for %s does not match the requested revision", identity)
	}
	return true, ""
}

// guardPackSimulateBody is the simulate request: the pack identity plus the
// sample text. An empty sample is a legitimate dry run (honestly answers
// "no findings"); a missing detector pack is not (404/409 like activate).
type guardPackSimulateBody struct {
	PackID  string `json:"pack_id"`
	Version string `json:"version"`
	Sample  string `json:"sample"`
}

type guardPackFinding struct {
	Detector   string  `json:"detector"`
	Category   string  `json:"category"`
	Start      int     `json:"start"`
	End        int     `json:"end"`
	Confidence float64 `json:"confidence"`
}

type guardPackSimulateResponse struct {
	ManifestSHA256 string             `json:"manifest_sha256"`
	Status         string             `json:"status"`
	PackID         string             `json:"pack_id"`
	PackVersion    string             `json:"pack_version"`
	Digest         string             `json:"digest"`
	TotalFindings  int                `json:"total_findings"`
	Truncated      bool               `json:"truncated"`
	Findings       []guardPackFinding `json:"findings"`
	// Categories is the deduped category set at the SCAN confidence
	// threshold (Hook.Scan parity) — the categories the runtime would act
	// on, as opposed to the raw offset-level findings above which include
	// every detector match regardless of confidence.
	Categories []string `json:"categories"`
}

// handleSimulate serves POST /api/guard-packs/simulate: load the requested
// pack (full verification, no staging) and evaluate the sample through the
// combined built-in + pack evaluator — the detect-only half of the shadow
// semantics. Findings carry offsets and detector identity only.
func (g *GuardPackHandlers) handleSimulate(w http.ResponseWriter, r *http.Request) {
	if g.unwired(w) {
		return
	}
	var body guardPackSimulateBody
	if !decodeBodyWithLimit(w, r, guardPackSimulateBodyLimit, &body) {
		return
	}
	packID := strings.TrimSpace(body.PackID)
	version := strings.TrimSpace(body.Version)
	manifest, root, ok := g.loadPackManifest(w, packID, version)
	if !ok {
		return
	}
	verified, detectors, err := guardhooks.LoadDetectorPackWithVerifier(root, manifest, g.verifier)
	if err != nil {
		writeJSON(w, http.StatusConflict, apiError{Error: "guard pack failed verification: " + err.Error()})
		return
	}
	evaluator, err := guardhooks.NewExtendedEvaluator(detectors...)
	if err != nil {
		writeJSON(w, http.StatusConflict, apiError{Error: "guard pack failed simulation: " + err.Error()})
		return
	}
	evaluation, err := evaluator.Evaluate(guardhooks.Invocation{
		Context: r.Context(),
		Version: guardhooks.RuntimeVersion,
		Phase:   guardhooks.PhaseBefore,
		Kind:    guardhooks.ContentText,
		Text:    body.Sample,
	})
	if err != nil {
		writeJSON(w, http.StatusConflict, apiError{Error: "guard pack simulation failed: " + err.Error()})
		return
	}
	total := len(evaluation.Findings)
	truncated := total > maxSimulateFindings
	findings := make([]guardPackFinding, 0, min(total, maxSimulateFindings))
	for _, f := range evaluation.Findings {
		if len(findings) == maxSimulateFindings {
			break
		}
		findings = append(findings, guardPackFinding{
			Detector:   f.Detector,
			Category:   string(f.Category),
			Start:      f.Start,
			End:        f.End,
			Confidence: f.Confidence,
		})
	}
	// Scan-parity categories: the audit-only hook applies the same
	// confidence threshold and checksum validations as the enforcing chain,
	// so the preview names exactly the categories the runtime would act on.
	var categories []string
	for _, hit := range guardhooks.NewWithEvaluator(guardhooks.ModeLog, evaluator).Scan(body.Sample) {
		categories = append(categories, string(hit.Category))
	}
	writeJSON(w, http.StatusOK, guardPackSimulateResponse{
		ManifestSHA256: guardManifestHash(manifest),
		Status:         "simulated",
		PackID:         verified.Manifest.PackID,
		PackVersion:    verified.Manifest.PackVersion,
		Digest:         verified.Digest,
		TotalFindings:  total,
		Truncated:      truncated,
		Findings:       findings,
		Categories:     categories,
	})
}

type guardPackValidateResponse struct {
	ManifestSHA256 string               `json:"manifest_sha256"`
	Status         string               `json:"status"`
	PackID         string               `json:"pack_id"`
	PackVersion    string               `json:"pack_version"`
	Digest         string               `json:"digest"`
	Detectors      int                  `json:"detectors"`
	SignedCoverage *packcoverage.Report `json:"signed_coverage,omitempty"`
}

// handleValidate serves POST /api/guard-packs/validate: the activate path's
// verification step as a dry run — manifest decode, SHA-256 file checks and
// detector compile, with NO staging and NO durable write. Same 404/409
// semantics as activate (unknown identity is 404, a present-but-broken pack
// is 409), so the UI preview cannot pass where activation would fail.
func (g *GuardPackHandlers) handleValidate(w http.ResponseWriter, r *http.Request) {
	if g.unwired(w) {
		return
	}
	var body guardPackValidateBody
	if !decodeGuardPackBody(w, r, &body) {
		return
	}
	packID := strings.TrimSpace(body.PackID)
	version := strings.TrimSpace(body.Version)
	manifest, root, ok := g.loadPackManifest(w, packID, version)
	if !ok {
		return
	}
	verified, detectors, err := guardhooks.LoadDetectorPackWithVerifier(root, manifest, g.verifier)
	if err != nil {
		writeJSON(w, http.StatusConflict, apiError{Error: "guard pack failed verification: " + err.Error()})
		return
	}
	if _, err := guardhooks.NewExtendedEvaluator(detectors...); err != nil {
		writeJSON(w, http.StatusConflict, apiError{Error: "guard pack failed verification: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, guardPackValidateResponse{
		ManifestSHA256: guardManifestHash(manifest),
		Status:         "valid",
		PackID:         verified.Manifest.PackID,
		PackVersion:    verified.Manifest.PackVersion,
		Digest:         verified.Digest,
		Detectors:      len(detectors),
		SignedCoverage: packcoverage.Signed(verified),
	})
}

// decodeBodyWithLimit is decodeGuardPackBody with an explicit cap (the
// simulate sample needs more than the 4 KiB mutation bound).
func decodeBodyWithLimit(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid request body"})
		return false
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid request body"})
		return false
	}
	return true
}
